package cli

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"unicode/utf8"

	"mailcli/internal/mail"
)

const (
	// rawSpoolMemoryCeiling bounds the raw source a spool keeps in memory. A
	// spool keeps at most min(--max-bytes, this ceiling); a larger source that
	// still fits the output limit spills to an unlinked temporary file and
	// streams into the response, and a source past the limit is only counted.
	rawSpoolMemoryCeiling = 1 << 20
	// rawBufferedSourceBytes is the largest source answered through the
	// buffered projection path; a larger one streams from memory or the file.
	rawBufferedSourceBytes = 64 << 10
	// rawStreamChunkBytes is the spool read and write unit and bounds each
	// escaping step, so the escaped buffer stays below six times this size.
	rawStreamChunkBytes = 32 << 10
)

// JSONOutput buffers one invocation's JSON output for FinalizeJSON. A command
// whose response is too large to buffer may claim the destination once while
// nothing is buffered and stream its envelope there instead.
type JSONOutput struct {
	buffer      bytes.Buffer
	destination io.Writer
	streamed    bool
}

// NewJSONOutput returns a buffer whose finalized envelope goes to destination.
func NewJSONOutput(destination io.Writer) *JSONOutput {
	return &JSONOutput{destination: destination}
}

func (output *JSONOutput) Write(payload []byte) (int, error) {
	return output.buffer.Write(payload)
}

// Finalize writes the buffered envelope through FinalizeJSON. A streamed
// envelope is already complete on the destination and cannot be rewritten:
// a teardown failure after it is reported on stderr with exit code 1.
func (output *JSONOutput) Finalize(args []string, code int, cleanupErr error, stderr io.Writer) int {
	if !output.streamed {
		return FinalizeJSON(output.destination, args, output.buffer.Bytes(), code, cleanupErr)
	}
	if cleanupErr != nil {
		writeLine(stderr, "close Mail resources:", cleanupErr)
		if code == 0 {
			return 1
		}
	}
	return code
}

// streamToDestination points Run's tracked stdout at the invocation's final
// destination when it writes into an empty JSONOutput, so a streamed response
// bypasses the buffer while Run still counts its bytes and records write
// errors. Other writers are left unchanged.
func streamToDestination(stdout io.Writer) {
	writer := stdout
	if counter, ok := writer.(*countingWriter); ok {
		writer = counter.writer
	}
	tracked, ok := writer.(*errorTrackingWriter)
	if !ok {
		return
	}
	output, ok := tracked.writer.(*JSONOutput)
	if !ok || output.streamed || output.buffer.Len() > 0 {
		return
	}
	output.streamed = true
	tracked.writer = output.destination
}

// rawSourceSpool holds one raw source, read exactly once. While the source is
// written it checks UTF-8 and counts the escaped JSON string content, so every
// refusal is decided before the first response byte. Once the escaped content
// alone exceeds the output limit the response cannot carry the source, so the
// spool drops what it holds and only keeps counting and validating.
type rawSourceSpool struct {
	memory        bytes.Buffer
	file          *os.File
	limit         int64
	memoryBound   int64
	counting      bool
	size          int64
	escapedBytes  int64
	invalidUTF8   bool
	writeErr      error
	contentStream jsonStringStream
	chunk         []byte
}

// createRawSpoolFile creates the spool's temporary file; tests count calls.
var createRawSpoolFile = func() (*os.File, error) {
	return os.CreateTemp("", "mailcli-raw-*")
}

func spoolRawSource(ctx context.Context, service *mail.Service, ref string, limit int64) (*rawSourceSpool, error) {
	spool := &rawSourceSpool{limit: limit, memoryBound: min(limit, rawSpoolMemoryCeiling)}
	err := service.WriteRawSource(ctx, ref, spool)
	if err == nil && spool.writeErr != nil {
		err = spool.writeErr
	}
	if err != nil {
		return nil, errors.Join(err, spool.Close())
	}
	if !spool.contentStream.complete() {
		spool.invalidUTF8 = true
	}
	return spool, nil
}

func (spool *rawSourceSpool) Write(payload []byte) (int, error) {
	if spool.writeErr != nil {
		return 0, spool.writeErr
	}
	for chunk := payload; len(chunk) > 0; {
		step := chunk[:min(len(chunk), rawStreamChunkBytes)]
		escaped, valid := spool.contentStream.write(step)
		spool.escapedBytes += int64(len(escaped))
		spool.invalidUTF8 = spool.invalidUTF8 || !valid
		chunk = chunk[len(step):]
	}
	spool.size += int64(len(payload))
	if !spool.counting && spool.escapedBytes > spool.limit {
		spool.startCounting()
	}
	if spool.counting {
		return len(payload), spool.writeErr
	}
	if spool.file == nil && int64(spool.memory.Len()+len(payload)) > spool.memoryBound {
		if err := spool.spill(); err != nil {
			spool.writeErr = err
			return 0, err
		}
	}
	if spool.file == nil {
		spool.memory.Write(payload)
		return len(payload), nil
	}
	written, err := spool.file.Write(payload)
	if err != nil {
		spool.writeErr = fmt.Errorf("write raw source spool: %w", err)
	}
	return written, spool.writeErr
}

// startCounting drops the stored source once the response can no longer
// carry it; the frame adds bytes, so escaped content above the limit already
// proves the refusal.
func (spool *rawSourceSpool) startCounting() {
	spool.counting = true
	spool.memory = bytes.Buffer{}
	if spool.file != nil {
		if err := spool.file.Close(); err != nil {
			spool.writeErr = fmt.Errorf("close raw source spool: %w", err)
		}
		spool.file = nil
	}
}

// WriteString spools a source that a gateway holds as one string through a
// reused chunk instead of a converted copy of the whole source.
func (spool *rawSourceSpool) WriteString(value string) (int, error) {
	if spool.chunk == nil {
		spool.chunk = make([]byte, min(len(value), rawStreamChunkBytes))
	}
	written := 0
	for written < len(value) {
		count := copy(spool.chunk, value[written:])
		accepted, err := spool.Write(spool.chunk[:count])
		written += accepted
		if err != nil {
			return written, err
		}
	}
	return written, nil
}

// spill moves the buffered prefix into a private temporary file that is
// unlinked before any message byte is written, so only its descriptor can
// reach the source and no exit path leaves mail behind.
func (spool *rawSourceSpool) spill() error {
	file, err := createRawSpoolFile()
	if err != nil {
		return fmt.Errorf("create raw source spool: %w", err)
	}
	if err := os.Remove(file.Name()); err != nil {
		return errors.Join(fmt.Errorf("unlink raw source spool: %w", err), file.Close())
	}
	if _, err := file.Write(spool.memory.Bytes()); err != nil {
		return errors.Join(fmt.Errorf("write raw source spool: %w", err), file.Close())
	}
	spool.file, spool.memory = file, bytes.Buffer{}
	return nil
}

func (spool *rawSourceSpool) Close() error {
	if spool.file == nil {
		return nil
	}
	return spool.file.Close()
}

// writeSpooledRawSource answers messages raw --json from a complete spool:
// invalid UTF-8 is refused, a small source takes the buffered projection
// path, and every other source takes the streamed path, which refuses a
// counted source for its exact size.
func writeSpooledRawSource(ctx context.Context, stdout, stderr io.Writer, spool *rawSourceSpool, options outputOptions) int {
	if spool.invalidUTF8 {
		return failProjectedEmpty("messages.raw", true, options, &commandError{
			code: "raw_source_invalid_utf8", message: "raw source is not valid UTF-8; stream with messages raw --ref REF --human or use --export /absolute/new/path --json to preserve its exact bytes",
		}, stdout, stderr)
	}
	if spool.file == nil && !spool.counting && spool.size <= rawBufferedSourceBytes {
		raw := spool.memory.String()
		return writeProjectedSuccess(stdout, "messages.raw", responseData{RawSource: &raw}, options)
	}
	return writeStreamedRawSuccess(ctx, stdout, stderr, "messages.raw", spool, options)
}

// writeStreamedRawSuccess writes the messages raw success envelope of a
// spooled source, from memory or its spilled file, straight to the
// invocation's destination. The frame, the
// --max-bytes check and its refusal are those of the buffered path; the
// source is escaped chunk by chunk between the frame halves. A failure after
// the first byte cannot become an envelope: it is reported on stderr, exits
// 1 and leaves output that is not a valid JSON document.
func writeStreamedRawSuccess(
	ctx context.Context,
	stdout io.Writer,
	stderr io.Writer,
	command string,
	spool *rawSourceSpool,
	options outputOptions,
) int {
	empty := ""
	data := dataForProjection(responseData{RawSource: &empty}, options, false)
	if data.serialization.hideRaw {
		return writeProjectedSuccess(stdout, command, responseData{RawSource: &empty}, options)
	}
	frame, err := marshalEnvelope(envelope{SchemaVersion: schemaVersion, OK: true, Command: command, Data: data})
	if err != nil {
		return 1
	}
	const marker = `"raw_source":""`
	start := bytes.Index(frame, []byte(marker))
	if start < 0 {
		return 1
	}
	closingQuote := start + len(marker) - 1
	required := int64(len(frame)) + spool.escapedBytes
	if required > options.maxBytes {
		limitErr := newOutputTooLargeError(required, options.maxBytes, outputSizeExact, string(options.target))
		limitErr.actual = int(required)
		limitErr.allowExport, limitErr.recoveryRoute = options.allowExport, options.recoveryRoute
		return writeProjectedFailure(stdout, command, data, options, limitErr, false)
	}
	if spool.counting {
		return failProjectedEmpty(command, true, options, errors.New("raw source spool holds no content"), stdout, stderr)
	}
	var source io.Reader = bytes.NewReader(spool.memory.Bytes())
	if spool.file != nil {
		if _, err := spool.file.Seek(0, io.SeekStart); err != nil {
			return failProjectedEmpty(command, true, options, fmt.Errorf("rewind raw source spool: %w", err), stdout, stderr)
		}
		source = spool.file
	}
	streamToDestination(stdout)
	destination := &countingWriter{writer: stdout}
	if err := streamRawEnvelope(ctx, destination, frame[:closingQuote], frame[closingQuote:], source); err != nil {
		writeFormat(stderr, "%s: JSON output stopped after %d of %d bytes: %v\n", command, destination.written, required, err)
		return 1
	}
	if destination.written != required {
		writeFormat(stderr, "%s: JSON output wrote %d bytes, expected %d\n", command, destination.written, required)
		return 1
	}
	return 0
}

func streamRawEnvelope(ctx context.Context, destination io.Writer, prefix, suffix []byte, source io.Reader) error {
	output := bufio.NewWriterSize(destination, 2*rawStreamChunkBytes)
	if _, err := output.Write(prefix); err != nil {
		return err
	}
	var content jsonStringStream
	chunk := make([]byte, rawStreamChunkBytes)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		count, readErr := source.Read(chunk)
		escaped, valid := content.write(chunk[:count])
		if !valid {
			return errors.New("raw source spool changed after validation")
		}
		if _, err := output.Write(escaped); err != nil {
			return err
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return fmt.Errorf("read raw source spool: %w", readErr)
		}
	}
	if !content.complete() {
		return errors.New("raw source spool ended inside a UTF-8 sequence")
	}
	if _, err := output.Write(suffix); err != nil {
		return err
	}
	return output.Flush()
}

// jsonStringStream escapes UTF-8 text that arrives in arbitrary chunks exactly
// as marshalCLIJSON escapes the whole string. A rune split across chunks waits
// in pending until its remaining bytes arrive.
type jsonStringStream struct {
	pending       [utf8.UTFMax]byte
	pendingLength int
	escaped       []byte
}

// write returns the escaped complete runes of chunk, reusing one buffer, and
// whether they were valid UTF-8.
func (stream *jsonStringStream) write(chunk []byte) ([]byte, bool) {
	stream.escaped = stream.escaped[:0]
	valid := true
	if stream.pendingLength > 0 {
		need := utf8SequenceLength(stream.pending[0])
		taken := copy(stream.pending[stream.pendingLength:need], chunk)
		stream.pendingLength += taken
		chunk = chunk[taken:]
		if stream.pendingLength < need {
			return stream.escaped, true
		}
		valid = utf8.Valid(stream.pending[:need])
		stream.escaped = appendJSONStringContent(stream.escaped, stream.pending[:need])
		stream.pendingLength = 0
	}
	complete := completeRunesLength(chunk)
	valid = valid && utf8.Valid(chunk[:complete])
	stream.escaped = appendJSONStringContent(stream.escaped, chunk[:complete])
	stream.pendingLength = copy(stream.pending[:], chunk[complete:])
	return stream.escaped, valid
}

// complete reports whether the stream ended on a rune boundary.
func (stream *jsonStringStream) complete() bool {
	return stream.pendingLength == 0
}

// completeRunesLength returns the length of chunk without a trailing,
// still incomplete UTF-8 sequence.
func completeRunesLength(chunk []byte) int {
	for index := len(chunk) - 1; index >= 0 && index >= len(chunk)-(utf8.UTFMax-1); index-- {
		if utf8.RuneStart(chunk[index]) {
			if !utf8.FullRune(chunk[index:]) {
				return index
			}
			break
		}
	}
	return len(chunk)
}

// utf8SequenceLength returns the encoded length a valid leading byte announces.
func utf8SequenceLength(leading byte) int {
	switch {
	case leading >= 0xf0:
		return 4
	case leading >= 0xe0:
		return 3
	default:
		return 2
	}
}

// appendJSONStringContent appends content escaped as marshalCLIJSON escapes a
// string, without the quotes: HTML characters stay literal, \b \f \n \r \t
// use short forms, other controls and U+2028 and U+2029 use \u escapes, and
// an invalid byte becomes �.
func appendJSONStringContent(destination, content []byte) []byte {
	const hex = "0123456789abcdef"
	for index := 0; index < len(content); {
		// Copy the run of bytes that need no escape at once.
		run := index
		for run < len(content) && content[run] >= 0x20 && content[run] < utf8.RuneSelf && content[run] != '"' && content[run] != '\\' {
			run++
		}
		destination = append(destination, content[index:run]...)
		if index = run; index == len(content) {
			break
		}
		current := content[index]
		if current < utf8.RuneSelf {
			switch current {
			case '"', '\\':
				destination = append(destination, '\\', current)
			case '\b':
				destination = append(destination, '\\', 'b')
			case '\f':
				destination = append(destination, '\\', 'f')
			case '\n':
				destination = append(destination, '\\', 'n')
			case '\r':
				destination = append(destination, '\\', 'r')
			case '\t':
				destination = append(destination, '\\', 't')
			default:
				if current < 0x20 {
					destination = append(destination, '\\', 'u', '0', '0', hex[current>>4], hex[current&0xf])
				} else {
					destination = append(destination, current)
				}
			}
			index++
			continue
		}
		decoded, width := utf8.DecodeRune(content[index:])
		switch {
		case decoded == utf8.RuneError && width == 1:
			destination = append(destination, `�`...)
		case decoded == ' ' || decoded == ' ':
			destination = append(destination, '\\', 'u', '2', '0', '2', hex[decoded&0xf])
		default:
			destination = append(destination, content[index:index+width]...)
		}
		index += width
	}
	return destination
}
