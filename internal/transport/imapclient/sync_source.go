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

// SourceReader streams a UID's exact RFC bytes in verified BODY.PEEK chunks.
// Read to EOF inside the observation callback. The reader checks the advertised
// size by requesting an extra octet at the boundary.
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
			remaining := length - offset
			count := min(remaining, mirrorSourceChunkBytes)
			if count < mirrorSourceChunkBytes {
				count++
			}
			data, err := mailbox.fetchSourceChunk(ctx, uid, offset, count, &payloadBuffer)
			if err != nil {
				return 0, err
			}
			if int64(len(data)) != min(remaining, count) {
				return 0, mirrorResponseMalformed(mailbox.session, errors.New("IMAP source chunk differs from its advertised size"))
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
)

// SourceBatch reads the exact RFC bytes of several UIDs with one UID FETCH.
// lengths maps each UID to its advertised size. Every body is requested with
// one octet more than the largest size, so a body that differs from its
// advertised size is malformed: it is left out, and the other bodies are
// returned together with the malformed error. A UID without a returned
// literal body is absent from the result.
func (mailbox *MirrorMailbox) SourceBatch(ctx context.Context, lengths map[uint32]int64) (map[uint32][]byte, error) {
	mailbox.previousFirstUID = 0
	sess, client := mailbox.session, mailbox.client
	if sess == nil {
		return nil, &transport.TransportError{Code: transport.CodeIMAPInvalidValue, Message: "IMAP mirror observation is closed"}
	}
	uids := slices.Sorted(maps.Keys(lengths))
	var total, largest int64
	for _, uid := range uids {
		length := lengths[uid]
		if uid == 0 || uid >= mailbox.selection.UIDNext || length < 0 || length > MirrorSourceBatchBytes {
			return nil, &transport.TransportError{Code: transport.CodeIMAPInvalidValue, Message: "invalid IMAP mirrored source batch"}
		}
		total += length
		largest = max(largest, length)
	}
	if len(uids) == 0 || len(uids) > MirrorSourceBatchMessages || total > MirrorSourceBatchBytes {
		return nil, &transport.TransportError{Code: transport.CodeIMAPInvalidValue, Message: "invalid IMAP mirrored source batch"}
	}
	count := largest + 1
	payloadLimit := total + int64(len(uids))
	tag := sess.nextTag()
	if err := client.setTransferDeadline(ctx, sess, payloadLimit); err != nil {
		return nil, wrapIOError(ctx, err, transport.CodeIMAPTimeout, "IMAP source batch deadline")
	}
	set := make([]string, len(uids))
	for index, uid := range uids {
		set[index] = strconv.FormatUint(uint64(uid), 10)
	}
	command := fmt.Sprintf("%s UID FETCH %s (BODY.PEEK[]<0.%d>)", tag, strings.Join(set, ","), count)
	if err := client.writeLine(sess, command); err != nil {
		return nil, wrapIOError(ctx, err, transport.CodeIMAPFetchFailed, "IMAP source batch write")
	}
	return client.readSourceBatch(ctx, sess, tag, mailbox.selection.UIDValidity, lengths, count, payloadLimit)
}

func (c *Client) readSourceBatch(ctx context.Context, sess *session, tag string, validity uint32, lengths map[uint32]int64,
	count, payloadLimit int64) (map[uint32][]byte, error) {
	sources := make(map[uint32][]byte, len(lengths))
	// A body that differs from its advertised size is left out; the response
	// stays framed, so the other bodies are still read and returned with the
	// malformed error once the command completes.
	var mismatch error
	budget := responseBudget{payloadLimit: payloadLimit}
	for range maxFlagResponseCount {
		if err := ctx.Err(); err != nil {
			return nil, wrapIOError(ctx, err, transport.CodeIMAPFetchFailed, "IMAP FETCH read")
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
			return nil, fetchReadError(ctx, err, count)
		}
		if err := validateFetchResponseValidity(line, tag, validity); err != nil {
			sess.dirty = true
			return nil, err
		}
		if line == tag || strings.HasPrefix(line, tag+" ") {
			status, statusErr := parseTaggedCompletionStatus(line, tag)
			if statusErr != nil {
				return nil, malformedTaggedCommandResponse(sess, "FETCH", statusErr)
			}
			if status != "OK" {
				return nil, &transport.TransportError{Code: transport.CodeIMAPFetchFailed, Message: "IMAP FETCH failed: " + status,
					Err: rejectedTaggedCompletion(line, tag, "FETCH", status)}
			}
			if err := ctx.Err(); err != nil {
				return nil, wrapIOError(ctx, err, transport.CodeIMAPFetchFailed, "IMAP FETCH completion")
			}
			if mismatch != nil {
				return sources, mirrorResponseMalformed(sess, mismatch)
			}
			return sources, nil
		}
		if !isFetchResponseCandidate(line) {
			continue
		}
		parsed, err := parseFetchResponse(line, literals)
		if err != nil {
			return nil, mirrorResponseMalformed(sess, err)
		}
		length, requested := lengths[parsed.uid]
		if !parsed.bodyPresent || !parsed.uidPresent || !requested {
			continue
		}
		if _, duplicate := sources[parsed.uid]; duplicate {
			return nil, mirrorResponseMalformed(sess, errors.New("IMAP FETCH returned duplicate BODY values for one UID"))
		}
		if len(parsed.sections) != 1 || parsed.sections[0].name != "BODY[]<0>" {
			return nil, mirrorResponseMalformed(sess, errors.New("IMAP FETCH did not return the exact requested BODY section"))
		}
		if !parsed.bodyLiteral {
			continue
		}
		if int64(len(parsed.body)) != length {
			if mismatch == nil {
				mismatch = fmt.Errorf("IMAP source of UID %d differs from its advertised size", parsed.uid)
			}
			continue
		}
		sources[parsed.uid] = parsed.body
	}
	return nil, completionResponseLimitExceeded(sess, "command response lines", maxFlagResponseCount)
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
