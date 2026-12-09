package imapclient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"

	"mailcli/internal/transport"
)

const mirrorSourceChunkBytes = int64(8 << 20)

type mirrorSourceRead func([]byte) (int, error)

func (read mirrorSourceRead) Read(buffer []byte) (int, error) { return read(buffer) }

// SourceReader streams a UID's RFC bytes in BODY.PEEK chunks. Read to EOF
// inside the observation callback. length, the advertised size, only sizes
// the first request at one octet more; every later request asks for
// mirrorSourceChunkBytes. A partial fetch that reaches the end of the message
// is truncated there (RFC 3501 and RFC 9051, section 6.4.5), so the message
// ends with a chunk shorter than requested, an empty one, or a NIL section
// after the first chunk, whatever size was advertised. An empty or NIL chunk
// after the first one ends the message only when the UID still exists after
// NOOP; otherwise the read fails with CodeIMAPMessageNotFound. An empty first
// chunk of a message that advertises bytes is never the whole message and
// fails with CodeIMAPMessageNotFound without a further command.
func (mailbox *MirrorMailbox) SourceReader(ctx context.Context, uid uint32, length int64) (io.Reader, error) {
	if mailbox.session == nil || uid == 0 || uid >= mailbox.selection.UIDNext || length < 0 {
		return nil, &transport.TransportError{Code: transport.CodeIMAPInvalidValue, Message: "invalid IMAP mirrored source request"}
	}
	var offset int64
	var chunk []byte
	var payloadBuffer []byte
	complete := false
	return mirrorSourceRead(func(buffer []byte) (int, error) {
		if len(buffer) == 0 {
			return 0, nil
		}
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if len(chunk) == 0 {
			if complete {
				return 0, io.EOF
			}
			count := mirrorSourceChunkBytes
			if offset == 0 && length < mirrorSourceChunkBytes {
				count = length + 1
			}
			data, err := mailbox.fetchSourceChunk(ctx, uid, offset, count, &payloadBuffer)
			if offset > 0 && (errors.Is(err, errFetchBodyNil) || err == nil && len(data) == 0) {
				// A server answers a message expunged meanwhile the same way
				// (RFC 2180, section 4.1.3), so the UID must still exist.
				if err := mailbox.confirmSourceUID(ctx, uid); err != nil {
					return 0, err
				}
				complete = true
				return 0, io.EOF
			}
			if offset == 0 && length > 0 && err == nil && len(data) == 0 {
				return 0, &transport.TransportError{Code: transport.CodeIMAPMessageNotFound,
					Message: "IMAP FETCH returned an empty source for a message that advertises bytes"}
			}
			if err != nil {
				return 0, err
			}
			offset += int64(len(data))
			chunk, complete = data, int64(len(data)) < count
			if complete && len(chunk) == 0 {
				return 0, io.EOF
			}
		}
		count := copy(buffer, chunk)
		chunk = chunk[count:]
		return count, nil
	}), nil
}

const (
	// MirrorSourceBatchBytes bounds the advertised octets of one SourceBatch.
	MirrorSourceBatchBytes = mirrorSourceChunkBytes
	// MirrorSourceBatchMessages bounds the UIDs of one SourceBatch.
	MirrorSourceBatchMessages = 32
	// MirrorSourceBatchBufferBytes bounds the octets a SourceBatch may read:
	// its UID count times its cut, the largest advertised size plus one.
	MirrorSourceBatchBufferBytes = 2 * MirrorSourceBatchBytes
)

// MirrorSourceBatch is the result of one SourceBatch. Sources holds the
// complete bodies by UID. Cut lists the UIDs whose body reached the requested
// cut and may continue; read them with SourceReader.
type MirrorSourceBatch struct {
	Sources map[uint32][]byte
	Cut     []uint32
}

// SourceBatch reads the RFC bytes of several UIDs with one UID FETCH. lengths
// maps each UID to its advertised size, which only plans the request: every
// body is requested up to a cut of one octet more than the largest size, and
// a partial fetch that reaches the end of the message is truncated there
// (RFC 3501 and RFC 9051, section 6.4.5). A body shorter than the cut is
// therefore complete whatever size was advertised; a body at the cut is
// reported in Cut. The UID count times the cut stays within
// MirrorSourceBatchBufferBytes, the response budget, so a response within the
// request always completes. A failed response read returns the bodies read
// before it with its error. A UID without a returned body, or with an empty
// body although it advertises bytes, is absent from the result.
func (mailbox *MirrorMailbox) SourceBatch(ctx context.Context, lengths map[uint32]int64) (MirrorSourceBatch, error) {
	mailbox.previousFirstUID = 0
	sess, client := mailbox.session, mailbox.client
	if sess == nil {
		return MirrorSourceBatch{}, &transport.TransportError{Code: transport.CodeIMAPInvalidValue, Message: "IMAP mirror observation is closed"}
	}
	uids := slices.Sorted(maps.Keys(lengths))
	var total, largest int64
	for _, uid := range uids {
		length := lengths[uid]
		if uid == 0 || uid >= mailbox.selection.UIDNext || length < 0 || length > MirrorSourceBatchBytes {
			return MirrorSourceBatch{}, &transport.TransportError{Code: transport.CodeIMAPInvalidValue, Message: "invalid IMAP mirrored source batch"}
		}
		total += length
		largest = max(largest, length)
	}
	count := largest + 1
	payloadLimit := int64(len(uids)) * count
	if len(uids) == 0 || len(uids) > MirrorSourceBatchMessages || total > MirrorSourceBatchBytes || payloadLimit > MirrorSourceBatchBufferBytes {
		return MirrorSourceBatch{}, &transport.TransportError{Code: transport.CodeIMAPInvalidValue, Message: "invalid IMAP mirrored source batch"}
	}
	tag := sess.nextTag()
	if err := client.setTransferDeadline(ctx, sess, payloadLimit); err != nil {
		return MirrorSourceBatch{}, wrapIOError(ctx, err, transport.CodeIMAPTimeout, "IMAP source batch deadline")
	}
	set := make([]string, len(uids))
	for index, uid := range uids {
		set[index] = strconv.FormatUint(uint64(uid), 10)
	}
	command := fmt.Sprintf("%s UID FETCH %s (BODY.PEEK[]<0.%d>)", tag, strings.Join(set, ","), count)
	if err := client.writeLine(sess, command); err != nil {
		return MirrorSourceBatch{}, wrapIOError(ctx, err, transport.CodeIMAPFetchFailed, "IMAP source batch write")
	}
	return client.readSourceBatch(ctx, sess, tag, mailbox.selection.UIDValidity, lengths, count, payloadLimit)
}

func (c *Client) readSourceBatch(ctx context.Context, sess *session, tag string, validity uint32, lengths map[uint32]int64,
	count, payloadLimit int64) (MirrorSourceBatch, error) {
	batch := MirrorSourceBatch{Sources: make(map[uint32][]byte, len(lengths))}
	seen := make(map[uint32]bool, len(lengths))
	budget := responseBudget{payloadLimit: payloadLimit}
	for range maxFlagResponseCount {
		if err := ctx.Err(); err != nil {
			return MirrorSourceBatch{}, wrapIOError(ctx, err, transport.CodeIMAPFetchFailed, "IMAP FETCH read")
		}
		line, literals, _, err := c.readLogicalLineWithLiteralReaderCounted(sess, count, fetchResponseLimit(payloadLimit),
			maxFetchLiteralCount, func(size int) ([]byte, error) {
				source, _, err := readFetchSourceLiteralInto(ctx, sess.br, size, false, nil)
				if err != nil {
					return nil, err
				}
				return source.data, nil
			}, &budget)
		if err != nil {
			return batch, fetchReadError(ctx, err, count)
		}
		if err := validateFetchResponseValidity(line, tag, validity); err != nil {
			sess.dirty = true
			return MirrorSourceBatch{}, err
		}
		if line == tag || strings.HasPrefix(line, tag+" ") {
			status, statusErr := parseTaggedCompletionStatus(line, tag)
			if statusErr != nil {
				return MirrorSourceBatch{}, malformedTaggedCommandResponse(sess, "FETCH", statusErr)
			}
			if status != "OK" {
				return MirrorSourceBatch{}, &transport.TransportError{Code: transport.CodeIMAPFetchFailed, Message: "IMAP FETCH failed: " + status,
					Err: rejectedTaggedCompletion(line, tag, "FETCH", status)}
			}
			if err := ctx.Err(); err != nil {
				return MirrorSourceBatch{}, wrapIOError(ctx, err, transport.CodeIMAPFetchFailed, "IMAP FETCH completion")
			}
			slices.Sort(batch.Cut)
			return batch, nil
		}
		if !isFetchResponseCandidate(line) {
			continue
		}
		parsed, err := parseFetchResponse(line, literals)
		if err != nil {
			return MirrorSourceBatch{}, mirrorResponseMalformed(sess, err)
		}
		if _, requested := lengths[parsed.uid]; !parsed.bodyPresent || !parsed.uidPresent || !requested {
			continue
		}
		if seen[parsed.uid] {
			return MirrorSourceBatch{}, mirrorResponseMalformed(sess, errors.New("IMAP FETCH returned duplicate BODY values for one UID"))
		}
		seen[parsed.uid] = true
		if len(parsed.sections) != 1 || parsed.sections[0].name != "BODY[]<0>" {
			return MirrorSourceBatch{}, mirrorResponseMalformed(sess, errors.New("IMAP FETCH did not return the exact requested BODY section"))
		}
		// An empty body is never the whole of a message that advertises bytes.
		if !parsed.bodyLiteral || len(parsed.body) == 0 && lengths[parsed.uid] > 0 {
			continue
		}
		// The literal limit is the cut, so a body is never longer.
		if int64(len(parsed.body)) == count {
			batch.Cut = append(batch.Cut, parsed.uid)
			continue
		}
		batch.Sources[parsed.uid] = parsed.body
	}
	return MirrorSourceBatch{}, completionResponseLimitExceeded(sess, "command response lines", maxFlagResponseCount)
}

// confirmSourceUID sends NOOP, so a server that keeps an expunged message
// visible until it may report the expunge does so (RFC 2180, section 4.1.3),
// then fails with CodeIMAPMessageNotFound unless UID SEARCH still finds uid.
func (mailbox *MirrorMailbox) confirmSourceUID(ctx context.Context, uid uint32) error {
	mailbox.previousFirstUID = 0
	sess, client := mailbox.session, mailbox.client
	if sess == nil {
		return &transport.TransportError{Code: transport.CodeIMAPInvalidValue, Message: "IMAP mirror observation is closed"}
	}
	tag := sess.nextTag()
	if err := client.setDeadline(ctx, sess); err != nil {
		return wrapIOError(ctx, err, transport.CodeIMAPTimeout, "IMAP NOOP deadline")
	}
	if err := client.writeLine(sess, tag+" NOOP"); err != nil {
		return wrapIOError(ctx, err, transport.CodeIMAPFetchFailed, "IMAP NOOP write")
	}
	status, text, err := client.readFinal(ctx, sess, tag, "NOOP", transport.CodeIMAPFetchFailed)
	if err != nil {
		return err
	}
	if status != "OK" {
		return taggedCommandRejection("NOOP", status, text)
	}
	uids, err := client.doUIDSearchCriteria(ctx, sess, sess.nextTag(), "UID "+strconv.FormatUint(uint64(uid), 10))
	if err != nil {
		return err
	}
	if !slices.Contains(uids, uid) {
		return &transport.TransportError{Code: transport.CodeIMAPMessageNotFound, Message: "message expunged while its source was read"}
	}
	return nil
}

func (mailbox *MirrorMailbox) fetchSourceChunk(ctx context.Context, uid uint32, offset, count int64, reuse *[]byte) ([]byte, error) {
	mailbox.previousFirstUID = 0
	sess, client := mailbox.session, mailbox.client
	if sess == nil {
		return nil, &transport.TransportError{Code: transport.CodeIMAPInvalidValue, Message: "IMAP mirror observation is closed"}
	}
	tag := sess.nextTag()
	if err := client.setTransferDeadline(ctx, sess, count); err != nil {
		return nil, wrapIOError(ctx, err, transport.CodeIMAPTimeout, "IMAP source chunk deadline")
	}
	command := fmt.Sprintf("%s UID FETCH %d (BODY.PEEK[]<%d.%d>)", tag, uid, offset, count)
	if err := client.writeLine(sess, command); err != nil {
		return nil, wrapIOError(ctx, err, transport.CodeIMAPFetchFailed, "IMAP source chunk write")
	}
	section := fmt.Sprintf("BODY[]<%d>", offset)
	source, err := client.readFetchSourceWithBuffer(ctx, sess, tag, uid, mailbox.selection.UIDValidity, count, false, section, reuse, nil)
	if err != nil {
		return nil, err
	}
	return source.data, nil
}
