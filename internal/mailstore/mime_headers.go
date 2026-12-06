package mailstore

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	stdmail "net/mail"
	"strings"
	"time"
	"unsafe"

	"github.com/emersion/go-message"
	messageMail "github.com/emersion/go-message/mail"
	"mailcli/internal/mail"
)

// sourceHeaders carries the header-block values reply/forward derivation and
// mutation targeting need, without parsing the MIME body.
type sourceHeaders struct {
	MessageID    string
	References   string
	InReplyTo    string
	Date         string
	Subject      string
	SubjectError error
	From         string
	FromDisplay  string
	FromAuthor   mail.Recipient
	FromError    error
	ReplyToText  string
	ReplyTo      []mail.Recipient
	ReplyToError error
	To           []mail.Recipient
	ToError      error
	CC           []mail.Recipient
	CCError      error
	BCC          []mail.Recipient
	BCCError     error
	Raw          string
}

// sourceHeadersFromReader reads only the header block of a raw RFC 5322
// message. Full MIME parsing would stream and drain every attachment body to
// read these headers, so derivation and mutation targeting use this instead.
func sourceHeadersFromReader(reader io.Reader) (sourceHeaders, error) {
	headers, err := readRawHeaders(reader)
	if err != nil {
		return sourceHeaders{}, err
	}
	entity, readErr := message.Read(strings.NewReader(headers))
	if entity == nil || (readErr != nil && !message.IsUnknownCharset(readErr) && !message.IsUnknownEncoding(readErr)) {
		return sourceHeaders{}, operationError("invalid_message_source", fmt.Sprintf("parse RFC headers: %v", readErr))
	}
	header := messageMail.Header{Header: entity.Header}
	var out sourceHeaders
	out.Raw = headers
	if id, err := header.MessageID(); err == nil {
		out.MessageID = id
	}
	subject, subjectErr := header.Subject()
	out.SubjectError = subjectErr
	if subjectErr == nil {
		out.Subject = subject
	}
	if parsedDate, err := header.Date(); err == nil && !parsedDate.IsZero() {
		out.Date = parsedDate.UTC().Format(time.RFC1123Z)
	} else if rawDate := strings.TrimSpace(header.Get("Date")); rawDate != "" {
		out.Date = rawDate
	}
	out.From, _ = firstFormattedAddress(&header, "From")
	out.FromDisplay = firstQuoteAddress(&header, "From")
	fields, complete := mail.ParseHeaderFields(headers)
	var authorComplete bool
	out.FromAuthor, authorComplete = mail.ParseHeaderAuthor(fields)
	if !complete || !authorComplete {
		out.FromError = fmt.Errorf("source From header is malformed or identifies incompatible authors")
	}
	out.ReplyToText, _ = firstDisplayAddress(&header, "Reply-To")
	out.ReplyTo, _, out.ReplyToError = headerRecipients(&header, "Reply-To")
	replyToFields := 0
	for _, field := range fields {
		if strings.EqualFold(field.Name, "Reply-To") {
			replyToFields++
		}
	}
	if out.ReplyToError == nil && header.Has("Reply-To") && (len(out.ReplyTo) == 0 || replyToFields != 1) {
		out.ReplyToError = fmt.Errorf("Reply-To must contain one complete, nonempty address list")
	}
	out.To, _, out.ToError = headerRecipients(&header, "To")
	out.CC, _, out.CCError = headerRecipients(&header, "Cc")
	out.BCC, _, out.BCCError = headerRecipients(&header, "Bcc")
	out.References = strings.TrimSpace(header.Get("References"))
	out.InReplyTo = strings.TrimSpace(header.Get("In-Reply-To"))
	return out, nil
}

// messageIDFromSource resolves the Message-ID header from the header block
// only. A missing Message-ID header yields "" (same semantics as the previous
// full-parse path).
func messageIDFromSource(reader io.Reader) (string, error) {
	headers, err := sourceHeadersFromReader(reader)
	if err != nil {
		return "", err
	}
	return headers.MessageID, nil
}

func readRawHeaders(reader io.Reader) (string, error) {
	buffered := bufio.NewReaderSize(io.LimitReader(reader, int64(maximumHeaderBytes)+1), mimeHeaderReaderBuffer)
	return readRawHeaderBlock(buffered)
}

func readRawHeaderBlock(buffered *bufio.Reader) (string, error) {
	output := make([]byte, 0, mimeHeaderInitialBytes)
	lineLength := 0
	var first byte
	for len(output) <= maximumHeaderBytes {
		fragment, err := buffered.ReadSlice('\n')
		if len(fragment) > maximumHeaderBytes-len(output) {
			return "", operationError("invalid_message_source", "RFC message headers exceed the safety limit")
		}
		if lineLength == 0 && len(fragment) > 0 {
			first = fragment[0]
		}
		lineLength += len(fragment)
		// Copy the borrowed fragment before any refill.
		output = appendHeaderFragment(output, fragment)
		if lineLength == 1 && first == '\n' ||
			lineLength == 2 && first == '\r' && len(fragment) > 0 && fragment[len(fragment)-1] == '\n' {
			return ownedHeaderString(output), nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return "", operationError("invalid_message_source", "RFC message has no header boundary")
			}
			return "", fmt.Errorf("read RFC message headers: %w", err)
		}
		lineLength = 0
	}
	return "", operationError("invalid_message_source", "RFC message headers exceed the safety limit")
}

// appendHeaderFragment doubles the header buffer up to mimeHeaderLargeBytes,
// the size of ordinary header blocks, and grows it by mimeHeaderGrowthFactor
// beyond, up to the header limit. A maximum header block then costs a few
// allocations totalling little more than its size instead of a chain of
// doubling copies. The caller has already checked that the fragment fits the
// limit.
func appendHeaderFragment(output []byte, fragment []byte) []byte {
	if needed := len(output) + len(fragment); needed > cap(output) {
		factor := 2
		if cap(output) >= mimeHeaderLargeBytes {
			factor = mimeHeaderGrowthFactor
		}
		capacity := min(max(cap(output)*factor, needed), maximumHeaderBytes)
		grown := make([]byte, len(output), capacity)
		copy(grown, output)
		output = grown
	}
	return append(output, fragment...)
}

// ownedHeaderString returns the header block as a string without copying it
// again: the buffer is private to readRawHeaderBlock and never written after
// this call. A buffer that grew far past its content is copied to its exact
// size so a retained header does not pin the spare capacity.
func ownedHeaderString(output []byte) string {
	if len(output) == 0 {
		return ""
	}
	if cap(output) > mimeHeaderInitialBytes && cap(output) > 2*len(output) {
		return string(output)
	}
	return unsafe.String(unsafe.SliceData(output), len(output))
}

func documentRecipients(document *mimeDocument, header *messageMail.Header, key string) []mail.Recipient {
	recipients, complete, _ := headerRecipients(header, key)
	if !complete {
		markMissingPart(document, "header:"+strings.ToLower(key))
	}
	retained := make([]mail.Recipient, 0, len(recipients))
	for _, recipient := range recipients {
		if !document.retainMetadata(mimeStringBytes(recipient.Name, recipient.Address)) {
			break
		}
		retained = append(retained, recipient)
	}
	return retained
}

func headerRecipients(header *messageMail.Header, key string) ([]mail.Recipient, bool, error) {
	if strings.TrimSpace(header.Get(key)) == "" {
		return []mail.Recipient{}, true, nil
	}
	addresses, err := header.AddressList(key)
	if err != nil {
		return []mail.Recipient{}, false, err
	}
	recipients := make([]mail.Recipient, 0, len(addresses))
	for _, address := range addresses {
		recipients = append(recipients, mail.Recipient{Name: address.Name, Address: mail.MailboxAddrSpec(address.Address)})
	}
	return recipients, true, nil
}

// firstDisplayAddress formats the first address of key as read-output text
// with the decoded name; firstFormattedAddress keeps the header-safe form
// that reply derivation parses again.
func firstDisplayAddress(header *messageMail.Header, key string) (string, bool) {
	if strings.TrimSpace(header.Get(key)) == "" {
		return "", true
	}
	addresses, err := header.AddressList(key)
	if err != nil || len(addresses) == 0 {
		return "", false
	}
	return formatSender(addresses[0].Name, addresses[0].Address), true
}

func firstFormattedAddress(header *messageMail.Header, key string) (string, bool) {
	if strings.TrimSpace(header.Get(key)) == "" {
		return "", true
	}
	addresses, err := header.AddressList(key)
	if err != nil || len(addresses) == 0 {
		return "", false
	}
	return (&stdmail.Address{Name: addresses[0].Name, Address: addresses[0].Address}).String(), true
}

func firstQuoteAddress(header *messageMail.Header, key string) string {
	if strings.TrimSpace(header.Get(key)) == "" {
		return ""
	}
	addresses, err := header.AddressList(key)
	if err != nil || len(addresses) == 0 {
		return ""
	}
	address := mail.MailboxAddrSpec(addresses[0].Address)
	name := strings.TrimSpace(addresses[0].Name)
	if name == "" {
		return address
	}
	return name + " <" + address + ">"
}
