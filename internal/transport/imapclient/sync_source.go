package imapclient

import (
	"context"
	"errors"
	"fmt"
	"io"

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
