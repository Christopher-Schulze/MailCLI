package mailref

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// BinaryFormatVersion is the version of the binary account, mailbox and message refs.
const BinaryFormatVersion = 3

const binaryPayloadMarker byte = 0xd8

const (
	subjectHashBytes = 4
	wideVarintBytes  = 8
	uuidRawBytes     = 16
	uuidTextLength   = 36
)

const (
	flagAccountUUID uint64 = 1 << iota
	flagStoreIdentity
	flagLibraryNumeric
	flagIMAPUID
	flagIMAPMailbox
	flagSubjectHash
	flagWideStoreMessageID
	flagMessageID
	flagIMAPUIDValidity
	flagStoreUUIDText
)

const (
	accountFlagMask = flagAccountUUID
	mailboxFlagMask = flagAccountUUID
	messageFlagMask = flagAccountUUID | flagStoreIdentity | flagLibraryNumeric | flagIMAPUID | flagIMAPMailbox |
		flagSubjectHash | flagWideStoreMessageID | flagMessageID | flagIMAPUIDValidity | flagStoreUUIDText
)

// SubjectHash is the 4-byte subject fingerprint carried by message refs; 0 means no subject check.
func SubjectHash(subject string) uint32 {
	// Copy into stack storage when it fits: the conversion of a subject longer
	// than 32 bytes would allocate for every list row.
	var scratch [256]byte
	data := scratch[:0]
	if len(subject) > len(scratch) {
		data = make([]byte, 0, len(subject))
	}
	sum := sha256.Sum256(append(data, subject...))
	hash := binary.BigEndian.Uint32(sum[:subjectHashBytes])
	if hash == 0 {
		return 1
	}
	return hash
}

// HasSubjectCheck reports whether the ref can verify the subject of the message it names.
func (m Message) HasSubjectCheck() bool {
	return m.ExpectedSubject != "" || m.ExpectedSubjectHash != 0
}

// SubjectMatches compares a store subject with the subject identity recorded in the ref.
func (m Message) SubjectMatches(subject string) bool {
	if m.ExpectedSubject != "" {
		return subject == m.ExpectedSubject
	}
	return m.ExpectedSubjectHash == 0 || SubjectHash(subject) == m.ExpectedSubjectHash
}

func isBinaryPayload(payload []byte) bool {
	return len(payload) >= 2 && payload[0] == binaryPayloadMarker
}

type binaryWriter struct {
	buffer []byte
}

func newBinaryWriter(flags uint64) *binaryWriter {
	return &binaryWriter{buffer: appendBinaryHeader(nil, flags)}
}

// The append functions below are the encoding primitives. The writer methods
// delegate to them; appendBinaryMessage calls them directly so its buffer can
// stay in the caller's stack storage.

func appendBinaryHeader(buffer []byte, flags uint64) []byte {
	return binary.AppendUvarint(append(buffer, binaryPayloadMarker), flags)
}

func appendBinaryText(buffer []byte, value string) []byte {
	return append(binary.AppendUvarint(buffer, uint64(len(value))), value...)
}

func appendBinaryIdentifier(buffer []byte, value string, raw [uuidRawBytes]byte, isUUID bool) []byte {
	if isUUID {
		return append(buffer, raw[:]...)
	}
	return appendBinaryText(buffer, value)
}

func appendBinaryPath(buffer []byte, path []string) []byte {
	buffer = binary.AppendUvarint(buffer, uint64(len(path)))
	for _, component := range path {
		buffer = appendBinaryText(buffer, component)
	}
	return buffer
}

func (w *binaryWriter) uvarint(value uint64) {
	w.buffer = binary.AppendUvarint(w.buffer, value)
}

func (w *binaryWriter) text(value string) {
	w.buffer = appendBinaryText(w.buffer, value)
}

func (w *binaryWriter) identifier(value string, raw [uuidRawBytes]byte, isUUID bool) {
	w.buffer = appendBinaryIdentifier(w.buffer, value, raw, isUUID)
}

func (w *binaryWriter) path(path []string) {
	w.buffer = appendBinaryPath(w.buffer, path)
}

type binaryReader struct {
	data []byte
	err  error
}

func newBinaryReader(payload []byte) (*binaryReader, uint64) {
	reader := &binaryReader{data: payload[1:]}
	return reader, reader.uvarint()
}

func (r *binaryReader) fail(format string, args ...any) {
	if r.err == nil {
		r.err = fmt.Errorf(format, args...)
	}
}

func (r *binaryReader) uvarint() uint64 {
	if r.err != nil {
		return 0
	}
	value, length := binary.Uvarint(r.data)
	if length <= 0 {
		r.fail("binary ref has a truncated or oversized integer")
		return 0
	}
	r.data = r.data[length:]
	return value
}

func (r *binaryReader) varint() int64 {
	if r.err != nil {
		return 0
	}
	value, length := binary.Varint(r.data)
	if length <= 0 {
		r.fail("binary ref has a truncated or oversized integer")
		return 0
	}
	r.data = r.data[length:]
	return value
}

func (r *binaryReader) take(length uint64) []byte {
	if r.err != nil {
		return nil
	}
	if length > uint64(len(r.data)) {
		r.fail("binary ref is truncated")
		return nil
	}
	chunk := r.data[:length]
	r.data = r.data[length:]
	return chunk
}

func (r *binaryReader) text() string {
	length := r.uvarint()
	if length > MaxCompactStringBytes {
		r.fail("compact string exceeds %d bytes", MaxCompactStringBytes)
		return ""
	}
	chunk := r.take(length)
	if r.err == nil && !utf8.Valid(chunk) {
		r.fail("binary ref carries a string that is not valid UTF-8")
	}
	return string(chunk)
}

func (r *binaryReader) identifier(isUUID bool) string {
	if !isUUID {
		return r.text()
	}
	chunk := r.take(uuidRawBytes)
	if r.err != nil {
		return ""
	}
	return formatUUID(chunk)
}

func (r *binaryReader) path() []string {
	count := r.uvarint()
	if count > MaxCompactListLength {
		r.fail("compact collection length %d exceeds bound %d", count, MaxCompactListLength)
		return nil
	}
	path := make([]string, 0, count)
	for range count {
		path = append(path, r.text())
		if r.err != nil {
			return nil
		}
	}
	return path
}

func (r *binaryReader) finish() error {
	if r.err == nil && len(r.data) != 0 {
		r.fail("binary ref has %d trailing bytes", len(r.data))
	}
	return r.err
}

// NewUUID builds a version 4 UUID in the canonical reference encoding.
func NewUUID() (string, error) {
	var raw [uuidRawBytes]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate mail identity: %w", err)
	}
	raw[6] = (raw[6] & 0x0f) | 0x40
	raw[8] = (raw[8] & 0x3f) | 0x80
	return formatUUID(raw[:]), nil
}

// ValidUUID reports whether value uses the canonical UUID encoding.
func ValidUUID(value string) bool {
	_, valid := parseCanonicalUUID(value)
	return valid
}

// parseCanonicalUUID accepts only the canonical uppercase 8-4-4-4-12 form and
// decodes it without allocating.
func parseCanonicalUUID(value string) ([uuidRawBytes]byte, bool) {
	var raw [uuidRawBytes]byte
	if len(value) != uuidTextLength || value[8] != '-' || value[13] != '-' || value[18] != '-' || value[23] != '-' {
		return raw, false
	}
	nibble := 0
	for index := range len(value) {
		if index == 8 || index == 13 || index == 18 || index == 23 {
			continue
		}
		digit, valid := upperHexDigit(value[index])
		if !valid {
			return [uuidRawBytes]byte{}, false
		}
		raw[nibble/2] |= digit << (4 * (1 - nibble%2))
		nibble++
	}
	return raw, true
}

func upperHexDigit(character byte) (byte, bool) {
	switch {
	case character >= '0' && character <= '9':
		return character - '0', true
	case character >= 'A' && character <= 'F':
		return character - 'A' + 10, true
	}
	return 0, false
}

func formatUUID(raw []byte) string {
	text := strings.ToUpper(hex.EncodeToString(raw))
	return text[:8] + "-" + text[8:12] + "-" + text[12:16] + "-" + text[16:20] + "-" + text[20:]
}

func sanitizeUTF8(value string) string {
	if utf8.ValidString(value) {
		return value
	}
	return string([]rune(value))
}

// sanitizePath returns path itself when every component is valid UTF-8 and a
// repaired copy otherwise; callers only read the result.
func sanitizePath(path []string) []string {
	for index, component := range path {
		if utf8.ValidString(component) {
			continue
		}
		clean := slices.Clone(path)
		for repair := index; repair < len(clean); repair++ {
			clean[repair] = sanitizeUTF8(clean[repair])
		}
		return clean
	}
	return path
}

func validateBinaryBounds(path []string, texts ...string) error {
	if err := validateCompactPath(path); err != nil {
		return err
	}
	for _, value := range texts {
		if len(value) > MaxCompactStringBytes {
			return fmt.Errorf("compact string exceeds %d bytes", MaxCompactStringBytes)
		}
	}
	return nil
}

func encodeBinaryAccount(accountID string) ([]byte, error) {
	accountID = sanitizeUTF8(accountID)
	if err := validateBinaryBounds(nil, accountID); err != nil {
		return nil, err
	}
	raw, isUUID := parseCanonicalUUID(accountID)
	var flags uint64
	if isUUID {
		flags |= flagAccountUUID
	}
	writer := newBinaryWriter(flags)
	writer.identifier(accountID, raw, isUUID)
	return writer.buffer, nil
}

func decodeBinaryAccount(payload []byte) (*Account, error) {
	reader, flags := newBinaryReader(payload)
	if flags&^accountFlagMask != 0 {
		return nil, fmt.Errorf("binary account ref has unknown flags 0x%x", flags)
	}
	account := &Account{Version: BinaryFormatVersion, AccountID: reader.identifier(flags&flagAccountUUID != 0)}
	if err := reader.finish(); err != nil {
		return nil, err
	}
	canonical, err := encodeBinaryAccount(account.AccountID)
	if err != nil || !bytes.Equal(canonical, payload) {
		return nil, errNoncanonicalBinary
	}
	return account, nil
}

func encodeBinaryMailbox(accountID string, path []string) ([]byte, error) {
	accountID, path = sanitizeUTF8(accountID), sanitizePath(path)
	if err := validateBinaryBounds(path, accountID); err != nil {
		return nil, err
	}
	raw, isUUID := parseCanonicalUUID(accountID)
	var flags uint64
	if isUUID {
		flags |= flagAccountUUID
	}
	writer := newBinaryWriter(flags)
	writer.identifier(accountID, raw, isUUID)
	writer.path(path)
	return writer.buffer, nil
}

func decodeBinaryMailbox(payload []byte) (*Mailbox, error) {
	reader, flags := newBinaryReader(payload)
	if flags&^mailboxFlagMask != 0 {
		return nil, fmt.Errorf("binary mailbox ref has unknown flags 0x%x", flags)
	}
	mailbox := &Mailbox{Version: BinaryFormatVersion, AccountID: reader.identifier(flags&flagAccountUUID != 0)}
	mailbox.Path = reader.path()
	if err := reader.finish(); err != nil {
		return nil, err
	}
	canonical, err := encodeBinaryMailbox(mailbox.AccountID, mailbox.Path)
	if err != nil || !bytes.Equal(canonical, payload) {
		return nil, errNoncanonicalBinary
	}
	return mailbox, nil
}

var errNoncanonicalBinary = errors.New("binary ref is not in canonical form")

func encodeBinaryMessage(ref Message) ([]byte, error) {
	return appendBinaryMessage(nil, ref)
}

// appendBinaryMessage writes the binary message payload into buffer's storage.
func appendBinaryMessage(buffer []byte, ref Message) ([]byte, error) {
	ref.AccountID, ref.MailboxPath = sanitizeUTF8(ref.AccountID), sanitizePath(ref.MailboxPath)
	ref.LibraryID, ref.ExpectedMessageID = sanitizeUTF8(ref.LibraryID), sanitizeUTF8(ref.ExpectedMessageID)
	ref.ExpectedStoreUUID = sanitizeUTF8(ref.ExpectedStoreUUID)
	if err := validateBinaryBounds(ref.MailboxPath, ref.AccountID, ref.LibraryID, ref.ExpectedMessageID, ref.ExpectedStoreUUID); err != nil {
		return nil, err
	}
	accountRaw, accountIsUUID := parseCanonicalUUID(ref.AccountID)
	storeRaw, storeIsUUID := parseCanonicalUUID(ref.ExpectedStoreUUID)
	libraryNumber, libraryIsNumber := canonicalDecimal(ref.LibraryID)
	subjectHash := ref.ExpectedSubjectHash
	if ref.ExpectedSubject != "" {
		subjectHash = SubjectHash(ref.ExpectedSubject)
	}
	flags := messageFlags(ref, accountIsUUID, storeIsUUID, libraryIsNumber, subjectHash)
	buffer = appendBinaryHeader(buffer[:0], flags)
	buffer = appendBinaryIdentifier(buffer, ref.AccountID, accountRaw, accountIsUUID)
	buffer = appendBinaryPath(buffer, ref.MailboxPath)
	if libraryIsNumber {
		buffer = binary.AppendUvarint(buffer, libraryNumber)
	} else {
		buffer = appendBinaryText(buffer, ref.LibraryID)
	}
	if flags&flagMessageID != 0 {
		buffer = appendBinaryText(buffer, ref.ExpectedMessageID)
	}
	if flags&flagIMAPUID != 0 {
		buffer = binary.AppendUvarint(buffer, uint64(ref.ExpectedIMAPUID))
	}
	if flags&flagIMAPUIDValidity != 0 {
		buffer = binary.AppendUvarint(buffer, uint64(ref.ExpectedIMAPUIDValidity))
	}
	if flags&flagIMAPMailbox != 0 {
		buffer = binary.AppendUvarint(buffer, uint64(ref.ExpectedIMAPMailboxID))
	}
	if flags&flagSubjectHash != 0 {
		buffer = binary.BigEndian.AppendUint32(buffer, subjectHash)
	}
	if flags&flagStoreIdentity != 0 {
		buffer = appendBinaryIdentifier(buffer, ref.ExpectedStoreUUID, storeRaw, storeIsUUID)
		buffer = binary.AppendVarint(buffer, ref.ExpectedStoreMailboxID)
		if flags&flagWideStoreMessageID != 0 {
			buffer = binary.BigEndian.AppendUint64(buffer, uint64(ref.ExpectedStoreMessageID))
		} else {
			buffer = binary.AppendVarint(buffer, ref.ExpectedStoreMessageID)
		}
		buffer = binary.AppendVarint(buffer, ref.ExpectedStoreGlobalID)
	}
	return buffer, nil
}

func messageFlags(ref Message, accountIsUUID bool, storeIsUUID bool, libraryIsNumber bool, subjectHash uint32) uint64 {
	var flags uint64
	set := func(condition bool, flag uint64) {
		if condition {
			flags |= flag
		}
	}
	set(accountIsUUID, flagAccountUUID)
	set(ref.ExpectedStoreUUID != "", flagStoreIdentity)
	set(ref.ExpectedStoreUUID != "" && !storeIsUUID, flagStoreUUIDText)
	set(libraryIsNumber, flagLibraryNumeric)
	set(ref.ExpectedMessageID != "", flagMessageID)
	set(ref.ExpectedIMAPUID != 0, flagIMAPUID)
	set(ref.ExpectedIMAPUIDValidity != 0, flagIMAPUIDValidity)
	set(ref.ExpectedIMAPMailboxID != 0, flagIMAPMailbox)
	set(subjectHash != 0, flagSubjectHash)
	set(ref.ExpectedStoreUUID != "" && varintLength(ref.ExpectedStoreMessageID) > wideVarintBytes, flagWideStoreMessageID)
	return flags
}

func varintLength(value int64) int {
	var scratch [binary.MaxVarintLen64]byte
	return binary.PutVarint(scratch[:], value)
}

// canonicalDecimal accepts the decimal form strconv.FormatUint would produce:
// digits only, no leading zero, within uint64.
func canonicalDecimal(value string) (uint64, bool) {
	if value == "" || len(value) > 1 && value[0] == '0' {
		return 0, false
	}
	for index := range len(value) {
		if value[index] < '0' || value[index] > '9' {
			return 0, false
		}
	}
	number, err := strconv.ParseUint(value, 10, 64)
	return number, err == nil
}

func decodeBinaryMessage(payload []byte) (*Message, error) {
	reader, flags := newBinaryReader(payload)
	if flags&^messageFlagMask != 0 {
		return nil, fmt.Errorf("binary message ref has unknown flags 0x%x", flags)
	}
	message := &Message{Version: BinaryFormatVersion}
	message.AccountID = reader.identifier(flags&flagAccountUUID != 0)
	message.MailboxPath = reader.path()
	if flags&flagLibraryNumeric != 0 {
		message.LibraryID = strconv.FormatUint(reader.uvarint(), 10)
	} else {
		message.LibraryID = reader.text()
	}
	if flags&flagMessageID != 0 {
		message.ExpectedMessageID = reader.text()
	}
	if flags&flagIMAPUID != 0 {
		message.ExpectedIMAPUID = reader.uint32Value()
	}
	if flags&flagIMAPUIDValidity != 0 {
		message.ExpectedIMAPUIDValidity = reader.uint32Value()
	}
	if flags&flagIMAPMailbox != 0 {
		message.ExpectedIMAPMailboxID = reader.nonNegativeInt64()
	}
	if flags&flagSubjectHash != 0 {
		message.ExpectedSubjectHash = binary.BigEndian.Uint32(padded(reader.take(subjectHashBytes), subjectHashBytes))
	}
	if flags&flagStoreIdentity != 0 {
		message.ExpectedStoreUUID = reader.identifier(flags&flagStoreUUIDText == 0)
		message.ExpectedStoreMailboxID = reader.varint()
		if flags&flagWideStoreMessageID != 0 {
			message.ExpectedStoreMessageID = int64(binary.BigEndian.Uint64(padded(reader.take(wideVarintBytes), wideVarintBytes)))
		} else {
			message.ExpectedStoreMessageID = reader.varint()
		}
		message.ExpectedStoreGlobalID = reader.varint()
	}
	if err := reader.finish(); err != nil {
		return nil, err
	}
	canonical, err := encodeBinaryMessage(*message)
	if err != nil || !bytes.Equal(canonical, payload) {
		return nil, errNoncanonicalBinary
	}
	return message, nil
}

func padded(chunk []byte, length int) []byte {
	if len(chunk) == length {
		return chunk
	}
	return make([]byte, length)
}

func (r *binaryReader) uint32Value() uint32 {
	value := r.uvarint()
	if value > math.MaxUint32 {
		r.fail("binary ref integer exceeds 32 bits")
		return 0
	}
	return uint32(value)
}

func (r *binaryReader) nonNegativeInt64() int64 {
	value := r.uvarint()
	if value > math.MaxInt64 {
		r.fail("binary ref integer exceeds 63 bits")
		return 0
	}
	return int64(value)
}
