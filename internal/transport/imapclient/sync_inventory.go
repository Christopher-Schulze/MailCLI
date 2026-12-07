package imapclient

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"mailcli/internal/transport"
)

const (
	MirrorInventoryLimit = 256
	MirrorHeaderLimit    = 64 << 10
)

type MirrorInventoryMode uint8

const (
	MirrorUIDsOnly MirrorInventoryMode = iota
	MirrorHeaders
	MirrorFlags
)

type MirrorInventoryEntry struct {
	UID           uint32
	Flags         []string
	InternalDate  int64
	Size          int64
	Header        []byte
	HeaderPartial bool
	ObjectID      string
}

type MirrorInventoryBatch struct {
	Entries     []MirrorInventoryEntry
	ReachedBase bool
}

type mirrorFetchMetadata struct {
	internalDate string
	size         int64
	sizePresent  bool
	modSeq       uint64
	objectID     string
}

func (metadata *mirrorFetchMetadata) observe(key string, value fetchValue, raw string) error {
	switch key {
	case "INTERNALDATE":
		if value.kind != fetchValueQuoted || value.text == "" || metadata.internalDate != "" {
			return errors.New("invalid or duplicate FETCH INTERNALDATE")
		}
		metadata.internalDate = value.text
	case "RFC822.SIZE":
		size, err := strconv.ParseUint(value.text, 10, 32) // rev1 RFC822.SIZE is a 32-bit number
		if value.kind != fetchValueAtom || metadata.sizePresent || err != nil {
			return errors.New("invalid or duplicate FETCH RFC822.SIZE")
		}
		metadata.size, metadata.sizePresent = int64(size), true
	case "MODSEQ":
		sequence := strings.TrimSpace(raw)
		if value.kind != fetchValueList || metadata.modSeq != 0 || !strings.HasPrefix(sequence, "(") ||
			!strings.HasSuffix(sequence, ")") {
			return errors.New("invalid or duplicate FETCH MODSEQ")
		}
		number, err := strconv.ParseUint(sequence[1:len(sequence)-1], 10, 64)
		if err != nil || number == 0 {
			return errors.New("invalid FETCH MODSEQ value")
		}
		metadata.modSeq = number
	case "EMAILID":
		id, err := mirrorObjectID(raw)
		if value.kind != fetchValueList || metadata.objectID != "" || err != nil {
			return errors.New("invalid or duplicate FETCH EMAILID")
		}
		metadata.objectID = id
	}
	return nil
}

// Inventory returns a bounded block in ascending UID order. Before and after
// are exclusive UID bounds. Zero selects the corresponding mailbox edge.
// Sequence positions only locate the window based on the UID returned by FETCH.
func (mailbox *MirrorMailbox) Inventory(ctx context.Context, before, after uint32, count int,
	mode MirrorInventoryMode) (MirrorInventoryBatch, error) {
	if mailbox.session == nil || count < 1 || count > MirrorInventoryLimit || mode > MirrorFlags ||
		(before != 0 && after != 0 && before <= after) {
		return MirrorInventoryBatch{}, &transport.TransportError{Code: transport.CodeIMAPInvalidValue, Message: "invalid IMAP mirror inventory range"}
	}
	high, low := mailbox.selection.Exists, uint32(1)
	previousUID, previousSequence := mailbox.previousFirstUID, mailbox.previousSequence
	mailbox.previousFirstUID = 0
	if before != 0 && before == previousUID {
		high = previousSequence - 1
	} else if before != 0 {
		sequence, err := mailbox.lastSequenceBefore(ctx, uint64(before), high)
		if err != nil {
			return MirrorInventoryBatch{}, err
		}
		high = sequence
	}
	if after != 0 {
		sequence, err := mailbox.lastSequenceBefore(ctx, uint64(after)+1, high)
		if err != nil {
			return MirrorInventoryBatch{}, err
		}
		if sequence == high {
			return MirrorInventoryBatch{ReachedBase: true}, nil
		}
		low = sequence + 1
	}
	if high < low {
		return MirrorInventoryBatch{ReachedBase: true}, nil
	}
	first := high - min(high-low, uint32(count-1))
	entries, err := mailbox.fetchWindow(ctx, first, high, mode)
	if err != nil {
		return MirrorInventoryBatch{}, err
	}
	if (after != 0 && entries[0].UID <= after) || (before != 0 && entries[len(entries)-1].UID >= before) {
		return MirrorInventoryBatch{}, mirrorResponseMalformed(mailbox.session, errors.New("IMAP UID window changed during inventory"))
	}
	mailbox.previousFirstUID, mailbox.previousSequence = entries[0].UID, first
	return MirrorInventoryBatch{Entries: entries, ReachedBase: first == low}, nil
}

// lastSequenceBefore returns the highest sequence number up to maximum whose
// UID is below boundary. UIDs ascend with sequence numbers, so with ESEARCH
// the count of UIDs below boundary is that sequence in one round trip;
// without it a binary search issues one single-message FETCH per step.
func (mailbox *MirrorMailbox) lastSequenceBefore(ctx context.Context, boundary uint64, maximum uint32) (uint32, error) {
	if mailbox.session.esearch {
		sequence, err := mailbox.countUIDsBefore(ctx, boundary, maximum)
		if !errors.Is(err, errESearchRejected) {
			return sequence, err
		}
		// A server that advertises ESEARCH but refuses this form keeps the
		// binary search for the rest of the session.
		mailbox.session.esearch = false
	}
	left, right := uint64(0), uint64(maximum)+1
	for right-left > 1 {
		probe := left + (right-left)/2
		entries, err := mailbox.fetchWindow(ctx, uint32(probe), uint32(probe), MirrorUIDsOnly)
		if err != nil {
			return 0, err
		}
		if uint64(entries[0].UID) < boundary {
			left = probe
		} else {
			right = probe
		}
	}
	return uint32(left), nil
}

// errESearchRejected marks a tagged NO or BAD to the ESEARCH form.
var errESearchRejected = errors.New("IMAP server rejected UID SEARCH RETURN (COUNT)")

func (mailbox *MirrorMailbox) countUIDsBefore(ctx context.Context, boundary uint64, maximum uint32) (uint32, error) {
	if boundary <= 1 || maximum == 0 {
		return 0, nil
	}
	sess := mailbox.session
	c := mailbox.client
	tag := sess.nextTag()
	if err := c.setDeadline(ctx, sess); err != nil {
		return 0, wrapIOError(ctx, err, transport.CodeIMAPTimeout, "IMAP inventory SEARCH deadline")
	}
	if err := c.writeLine(sess, fmt.Sprintf("%s UID SEARCH RETURN (COUNT) UID 1:%d", tag, boundary-1)); err != nil {
		return 0, wrapIOError(ctx, err, transport.CodeIMAPFetchFailed, "IMAP inventory SEARCH write")
	}
	var count uint32
	found := false
	budget := responseBudget{}
	for range maxRecentUnsolicitedResponses + 1 {
		line, wireBytes, err := c.readLineWithWireByteCount(sess)
		if err != nil {
			return 0, wrapIOError(ctx, err, transport.CodeIMAPFetchFailed, "IMAP inventory SEARCH read")
		}
		if err := budget.consume(sess, wireBytes, false); err != nil {
			return 0, err
		}
		if line == tag || strings.HasPrefix(line, tag+" ") {
			status, err := parseTaggedCompletionStatus(line, tag)
			if err != nil {
				return 0, malformedTaggedCommandResponse(sess, "SEARCH", err)
			}
			if status != "OK" {
				return 0, errESearchRejected
			}
			if !found || count > mailbox.selection.Exists {
				return 0, mirrorResponseMalformed(sess, errors.New("IMAP inventory SEARCH returned no usable COUNT"))
			}
			return min(count, maximum), nil
		}
		if err := mailbox.verifyWindowUpdate(line); err != nil {
			return 0, err
		}
		parsed, matched, err := parseESearchCount(line, tag)
		if err != nil {
			return 0, mirrorResponseMalformed(sess, err)
		}
		if matched {
			if found {
				return 0, mirrorResponseMalformed(sess, errors.New("IMAP inventory SEARCH returned two ESEARCH responses"))
			}
			count, found = parsed, true
		}
	}
	return 0, completionResponseLimitExceeded(sess, "IMAP inventory SEARCH lines", int64(maxRecentUnsolicitedResponses+1))
}

func (mailbox *MirrorMailbox) fetchWindow(ctx context.Context, first, last uint32, mode MirrorInventoryMode) ([]MirrorInventoryEntry, error) {
	sess := mailbox.session
	c := mailbox.client
	tag := sess.nextTag()
	attributes := "UID"
	var maximumLiteral int64
	switch mode {
	case MirrorFlags:
		attributes = "UID FLAGS"
	case MirrorHeaders:
		maximumLiteral = MirrorHeaderLimit
		attributes = fmt.Sprintf("UID FLAGS RFC822.SIZE INTERNALDATE BODY.PEEK[HEADER]<0.%d>", MirrorHeaderLimit)
		if sess.objectID {
			attributes += " EMAILID"
		}
	}
	count := int(last-first) + 1
	if err := c.setTransferDeadline(ctx, sess, maximumLiteral*int64(count)); err != nil {
		return nil, wrapIOError(ctx, err, transport.CodeIMAPTimeout, "IMAP inventory FETCH deadline")
	}
	command := fmt.Sprintf("%s FETCH %d:%d (%s)", tag, first, last, attributes)
	if err := c.writeLine(sess, command); err != nil {
		return nil, wrapIOError(ctx, err, transport.CodeIMAPFetchFailed, "IMAP inventory FETCH write")
	}
	return mailbox.readWindow(ctx, tag, first, last, mode, maximumLiteral)
}

func (mailbox *MirrorMailbox) readWindow(ctx context.Context, tag string, first, last uint32,
	mode MirrorInventoryMode, maximumLiteral int64) ([]MirrorInventoryEntry, error) {
	const mirrorWindowOverhead = 1 << 20
	count := int(last-first) + 1
	remaining := maximumLiteral*int64(count) + mirrorWindowOverhead
	entries := make([]MirrorInventoryEntry, count)
	expectedValidity := mailbox.selection.UIDValidity
	sess := mailbox.session
	for range count + maxRecentUnsolicitedResponses {
		line, literals, wireBytes, err := mailbox.client.readLogicalLineWithLiteralReaderCounted(
			sess, maximumLiteral, min(remaining, maximumLiteral+maxIMAPResponseLineBytes), maxFetchLiteralCount, nil, nil)
		if err != nil {
			return nil, fetchReadError(ctx, err, maximumLiteral)
		}
		remaining -= wireBytes
		if remaining < 0 {
			return nil, mirrorResponseMalformed(sess, errors.New("IMAP inventory exceeds its wire byte budget"))
		}
		if err := validateFetchResponseValidity(line, tag, expectedValidity); err != nil {
			sess.dirty = true
			return nil, err
		}
		if line == tag || strings.HasPrefix(line, tag+" ") {
			status, err := parseTaggedCompletionStatus(line, tag)
			if err != nil {
				return nil, malformedTaggedCommandResponse(sess, "FETCH", err)
			}
			if status != "OK" {
				return nil, rejectedTaggedCompletion(line, tag, "FETCH", status)
			}
			var previous uint32
			for _, entry := range entries {
				if entry.UID <= previous || entry.UID >= mailbox.selection.UIDNext {
					return nil, mirrorResponseMalformed(sess, errors.New("IMAP inventory has a missing or out-of-order UID"))
				}
				previous = entry.UID
			}
			return entries, nil
		}
		if err := mailbox.verifyWindowUpdate(line); err != nil {
			return nil, err
		}
		if !isFetchResponseCandidate(line) {
			continue
		}
		fetched, err := parseFetchResponseFields(line, literals, mode == MirrorHeaders)
		if err != nil {
			return nil, mirrorResponseMalformed(sess, err)
		}
		if !fetched.uidPresent || (mode == MirrorHeaders && !fetched.bodyPresent) ||
			(mode == MirrorUIDsOnly && fetched.flagsPresent) ||
			(mode == MirrorFlags && (!fetched.flagsPresent || fetched.bodyPresent)) {
			continue
		}
		if fetched.sequence < first || fetched.sequence > last || entries[fetched.sequence-first].UID != 0 {
			return nil, mirrorResponseMalformed(sess, errors.New("IMAP inventory returned an unexpected or duplicate sequence"))
		}
		entry := MirrorInventoryEntry{UID: fetched.uid}
		switch mode {
		case MirrorFlags:
			entry.Flags = fetched.flags
		case MirrorHeaders:
			if err := entry.setHeader(fetched, sess.objectID); err != nil {
				return nil, mirrorResponseMalformed(sess, err)
			}
		}
		entries[fetched.sequence-first] = entry
	}
	return nil, completionResponseLimitExceeded(sess, "IMAP inventory lines", int64(count+maxRecentUnsolicitedResponses))
}

func (mailbox *MirrorMailbox) verifyWindowUpdate(line string) error {
	count, found, err := mirrorExists(line)
	if err != nil {
		return mirrorResponseMalformed(mailbox.session, err)
	}
	fields := strings.Fields(line)
	if found && count != mailbox.selection.Exists ||
		len(fields) >= 2 && fields[0] == "*" && strings.EqualFold(fields[1], "VANISHED") ||
		len(fields) == 3 && fields[0] == "*" && strings.EqualFold(fields[2], "EXPUNGE") {
		return mirrorResponseMalformed(mailbox.session, errors.New("IMAP mailbox changed during the selected inventory window"))
	}
	return nil
}

func (entry *MirrorInventoryEntry) setHeader(fetched fetchResponse, objectID bool) error {
	if len(fetched.sections) != 1 || fetched.sections[0].name != "BODY[HEADER]<0>" || fetched.sections[0].data == nil ||
		!fetched.flagsPresent || !fetched.metadata.sizePresent || fetched.metadata.internalDate == "" ||
		(objectID && fetched.metadata.objectID == "") {
		return errors.New("IMAP header inventory lacks requested mailbox evidence")
	}
	date, err := time.Parse("_2-Jan-2006 15:04:05 -0700", fetched.metadata.internalDate)
	if err != nil {
		return errors.New("IMAP header inventory has an invalid INTERNALDATE")
	}
	entry.Flags = fetched.flags
	entry.InternalDate, entry.Size = date.Unix(), fetched.metadata.size
	entry.Header = fetched.sections[0].data
	entry.HeaderPartial = len(entry.Header) == MirrorHeaderLimit && !bytes.HasSuffix(entry.Header, []byte("\r\n\r\n"))
	if objectID {
		entry.ObjectID = fetched.metadata.objectID
	}
	return nil
}
