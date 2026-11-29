package imapclient

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"mailcli/internal/transport"
)

type MirrorObservationMode uint8

const (
	MirrorObserveOnly MirrorObservationMode = iota
	MirrorObserveForPublication
)

type MirrorProtocol string

const (
	MirrorBaseline  MirrorProtocol = "baseline"
	MirrorCondstore MirrorProtocol = "condstore"
	MirrorQresync   MirrorProtocol = "qresync"
)

type MirrorCheckpoint struct {
	UIDValidity   uint32
	HighestModSeq uint64
}

type MirrorUIDRange struct {
	First uint32
	Last  uint32
}

type MirrorFlagUpdate struct {
	UID    uint32
	Flags  []string
	ModSeq uint64
}

type MirrorSelection struct {
	Protocol      MirrorProtocol
	UIDValidity   uint32
	UIDNext       uint32
	Exists        uint32
	HighestModSeq uint64
	MailboxID     string
	Changed       []MirrorFlagUpdate
	Vanished      []MirrorUIDRange
	DeltaComplete bool
}

// MirrorMailbox is the read-only selected state for one bounded observation, on
// a connection owned by WithMirrorMailbox for the lifetime of its callback.
type MirrorMailbox struct {
	client           *Client
	session          *session
	quoted           string
	selection        MirrorSelection
	previousFirstUID uint32
	previousSequence uint32
}

func (mailbox *MirrorMailbox) Selection() MirrorSelection { return mailbox.selection }

// WithMirrorMailbox selects a mailbox via EXAMINE, with negotiated extensions.
// Publication mode holds the same account gate as provider mutations through
// the callback so one observation can be published before that gate is released.
func (c *Client) WithMirrorMailbox(ctx context.Context, cfg transport.ImapConfig, name string, mode MirrorObservationMode,
	checkpoint MirrorCheckpoint, observe func(*MirrorMailbox) error) error {
	if mode > MirrorObserveForPublication || observe == nil ||
		(checkpoint.UIDValidity == 0 && checkpoint.HighestModSeq != 0) {
		return &transport.TransportError{Code: transport.CodeIMAPInvalidValue, Message: "invalid IMAP mirror observation"}
	}
	retry, err := c.observeMirrorMailbox(ctx, cfg, name, mode, checkpoint, true, observe)
	if !retry || ctx.Err() != nil {
		return err
	}
	_, err = c.observeMirrorMailbox(ctx, cfg, name, mode, MirrorCheckpoint{}, false, observe)
	return err
}

func (c *Client) observeMirrorMailbox(ctx context.Context, cfg transport.ImapConfig, name string, mode MirrorObservationMode,
	checkpoint MirrorCheckpoint, extensions bool, observe func(*MirrorMailbox) error) (bool, error) {
	class := selectedStateRead
	if mode == MirrorObserveForPublication {
		class = mutation
	}
	pooled, release, err := c.acquirePooled(ctx, cfg, class, !extensions)
	if err != nil {
		return false, err
	}
	defer release()
	quoted, err := safeQuoteIMAP(name)
	if err != nil {
		return false, err
	}
	pooled.selected, pooled.uidvalidity = "", 0
	sess := pooled.sess
	if extensions && sess.qresync && !sess.qresyncAttempted {
		if err := c.enableQResync(ctx, sess); err != nil {
			return false, err
		}
	}
	protocol := MirrorBaseline
	modifier := ""
	if extensions && sess.condstore {
		protocol, modifier = MirrorCondstore, " (CONDSTORE)"
	}
	if extensions && sess.qresyncEnabled && checkpoint.HighestModSeq != 0 {
		protocol = MirrorQresync
		modifier = fmt.Sprintf(" (QRESYNC (%d %d))", checkpoint.UIDValidity, checkpoint.HighestModSeq)
	}
	selection, err := c.examineMirror(ctx, sess, quoted, modifier, protocol, checkpoint)
	if err == nil && protocol == MirrorQresync && !selection.DeltaComplete {
		protocol = MirrorCondstore
		selection, err = c.examineMirror(ctx, sess, quoted, " (CONDSTORE)", protocol, MirrorCheckpoint{})
	}
	if err != nil {
		var rejection *transport.TransportError
		retry := extensions && (errors.Is(err, errIMAPMirrorSwitchBoundary) ||
			protocol != MirrorBaseline && (transport.ErrorCode(err) == transport.CodeIMAPResourceLimitExceeded ||
				protocol == MirrorQresync && transport.ErrorCode(err) == transport.CodeIMAPResponseMalformed ||
				errors.As(err, &rejection) && rejection.IMAPRejection != nil && rejection.IMAPRejection.Status == "BAD"))
		if retry {
			sess.dirty = true
		}
		return retry, err
	}
	mailbox := &MirrorMailbox{client: c, session: sess, quoted: quoted, selection: selection}
	defer func() { mailbox.session = nil }()
	return false, observe(mailbox)
}

// VerifyInventory reconfirms the mailbox identity and population at the end of
// a completed inventory before the caller publishes deletion or completeness.
func (mailbox *MirrorMailbox) VerifyInventory(ctx context.Context) error {
	mailbox.previousFirstUID = 0
	if mailbox.session == nil {
		return &transport.TransportError{Code: transport.CodeIMAPInvalidValue, Message: "IMAP mirror observation is closed"}
	}
	protocol, modifier := MirrorBaseline, ""
	if mailbox.selection.Protocol != MirrorBaseline {
		protocol, modifier = MirrorCondstore, " (CONDSTORE)"
	}
	confirmed, err := mailbox.client.examineMirror(ctx, mailbox.session, mailbox.quoted, modifier, protocol, MirrorCheckpoint{})
	if err != nil {
		return err
	}
	previous := mailbox.selection
	if confirmed.UIDValidity != previous.UIDValidity || confirmed.UIDNext != previous.UIDNext ||
		confirmed.Exists != previous.Exists || (previous.HighestModSeq != 0 && confirmed.HighestModSeq != previous.HighestModSeq) ||
		confirmed.MailboxID != previous.MailboxID {
		return mirrorResponseMalformed(mailbox.session, errors.New("IMAP mailbox changed before inventory could be confirmed"))
	}
	return nil
}

func (c *Client) enableQResync(ctx context.Context, sess *session) error {
	tag := sess.nextTag()
	if err := c.setDeadline(ctx, sess); err != nil {
		return wrapCommandIOError(ctx, err, "IMAP ENABLE QRESYNC deadline")
	}
	if err := c.writeLine(sess, tag+" ENABLE QRESYNC"); err != nil {
		return wrapCommandIOError(ctx, err, "IMAP ENABLE QRESYNC write")
	}
	enabled := false
	budget := responseBudget{}
	for range maxFlagResponseCount {
		line, wireBytes, err := c.readLineWithWireByteCount(sess)
		if err != nil {
			return wrapCommandIOError(ctx, err, "IMAP ENABLE QRESYNC read")
		}
		if err := budget.consume(sess, wireBytes, false); err != nil {
			return err
		}
		if names, found := strings.CutPrefix(strings.ToUpper(line), "* ENABLED "); found {
			for _, name := range strings.Fields(names) {
				enabled = enabled || name == "QRESYNC"
			}
		}
		if line != tag && !strings.HasPrefix(line, tag+" ") {
			continue
		}
		status, err := parseTaggedCompletionStatus(line, tag)
		if err != nil {
			return malformedTaggedCommandResponse(sess, "ENABLE", err)
		}
		sess.qresyncEnabled = status == "OK" && enabled
		sess.qresyncAttempted = true
		return nil
	}
	return completionResponseLimitExceeded(sess, "command response lines", maxFlagResponseCount)
}

var errIMAPMirrorSwitchBoundary = errors.New("IMAP mailbox switch lacks its CLOSED boundary")

func (c *Client) examineMirror(ctx context.Context, sess *session, mailbox, modifier string, protocol MirrorProtocol,
	checkpoint MirrorCheckpoint) (MirrorSelection, error) {
	tag := sess.nextTag()
	if err := c.setDeadline(ctx, sess); err != nil {
		return MirrorSelection{}, wrapCommandIOError(ctx, err, "IMAP EXAMINE deadline")
	}
	if err := c.writeLine(sess, tag+" EXAMINE "+mailbox+modifier); err != nil {
		return MirrorSelection{}, wrapCommandIOError(ctx, err, "IMAP EXAMINE write")
	}
	sameMailbox := sess.selectedMailbox == mailbox ||
		strings.EqualFold(sess.selectedMailbox, `"INBOX"`) && strings.EqualFold(mailbox, `"INBOX"`)
	waitForClose := (sess.condstore || sess.qresyncEnabled) && sess.selectedMailbox != "" && !sameMailbox
	state := mirrorSelectionReader{MirrorSelection: MirrorSelection{Protocol: protocol, DeltaComplete: protocol == MirrorQresync},
		waitForClose: waitForClose}
	remaining := int64(maxFlagResponseBytes)
	for range maxFlagResponseCount {
		line, literals, wireBytes, err := c.readLogicalLineWithLiteralReaderCounted(
			sess, maxIMAPResponseLineBytes, remaining, maxFetchLiteralCount, nil, nil)
		if err != nil {
			return MirrorSelection{}, wrapCommandIOError(ctx, err, "IMAP EXAMINE read")
		}
		remaining -= wireBytes
		if remaining < 0 {
			break
		}
		tagged := line == tag || strings.HasPrefix(line, tag+" ")
		if tagged {
			status, err := parseTaggedCompletionStatus(line, tag)
			if err != nil {
				return MirrorSelection{}, malformedTaggedCommandResponse(sess, "EXAMINE", err)
			}
			if status != "OK" {
				return MirrorSelection{}, rejectedTaggedCompletion(line, tag, "EXAMINE", status)
			}
		}
		if err := state.observe(line, tag, literals, sess.objectID); err != nil {
			return MirrorSelection{}, mirrorResponseMalformed(sess, err)
		}
		if tagged {
			selection, err := state.finish(sess, checkpoint)
			if err == nil {
				sess.selectedMailbox = mailbox
			}
			return selection, err
		}
	}
	return MirrorSelection{}, completionResponseLimitExceeded(sess, "IMAP EXAMINE response", maxFlagResponseCount)
}

type mirrorSelectionReader struct {
	MirrorSelection
	selectInfo   selectInfo
	waitForClose bool
	existsSeen   bool
	noModSeq     bool
}

func (state *mirrorSelectionReader) observe(line, tag string, literals [][]byte, objectID bool) error {
	code, err := flagResponseCode(line, tag)
	if err != nil {
		return err
	}
	if state.waitForClose {
		state.waitForClose = !strings.HasPrefix(line, "* ") || !strings.EqualFold(code, "CLOSED")
		return nil
	}
	if err := state.selectInfo.observeFlagCode(code); err != nil {
		return err
	}
	if key, argument, found := strings.Cut(code, " "); found {
		switch strings.ToUpper(key) {
		case "UIDNEXT":
			next, err := parsePositiveUIDValue(argument)
			if err != nil || (state.UIDNext != 0 && next != state.UIDNext) {
				return errors.New("invalid or contradictory EXAMINE UIDNEXT")
			}
			state.UIDNext = next
		case "HIGHESTMODSEQ":
			sequence, err := strconv.ParseUint(argument, 10, 64)
			if err != nil || sequence == 0 || (state.HighestModSeq != 0 && sequence != state.HighestModSeq) {
				return errors.New("invalid or contradictory EXAMINE HIGHESTMODSEQ")
			}
			state.HighestModSeq = sequence
		case "MAILBOXID":
			if objectID {
				id, err := mirrorObjectID(argument)
				if err != nil || (state.MailboxID != "" && id != state.MailboxID) {
					return errors.New("invalid or contradictory EXAMINE MAILBOXID")
				}
				state.MailboxID = id
			}
		}
	} else if strings.EqualFold(code, "NOMODSEQ") {
		state.noModSeq = true
	}
	if count, found, err := mirrorExists(line); found || err != nil {
		if err != nil {
			return err
		}
		state.Exists, state.existsSeen = count, true
	}
	if state.Protocol != MirrorQresync || !state.DeltaComplete {
		return nil
	}
	if value, found := strings.CutPrefix(strings.ToUpper(line), "* VANISHED "); found {
		const earlier = "(EARLIER) "
		value, isEarlier := strings.CutPrefix(value, earlier)
		if !isEarlier {
			state.DeltaComplete = false
			return nil
		}
		for token := range strings.SplitSeq(value, ",") {
			bounds, err := mirrorVanishedRange(token)
			if err != nil {
				return err
			}
			state.Vanished = append(state.Vanished, bounds)
			if len(state.Vanished)+len(state.Changed) > MirrorInventoryLimit {
				state.DeltaComplete = false
				break
			}
		}
	}
	if isFetchResponseCandidate(line) {
		fetched, err := parseFetchResponseFields(line, literals, true)
		if err != nil {
			return err
		}
		if !fetched.uidPresent || !fetched.flagsPresent || fetched.metadata.modSeq == 0 || fetched.bodyPresent {
			state.DeltaComplete = false
			return nil
		}
		state.Changed = append(state.Changed, MirrorFlagUpdate{
			UID: fetched.uid, Flags: fetched.flags, ModSeq: fetched.metadata.modSeq,
		})
		state.DeltaComplete = len(state.Vanished)+len(state.Changed) <= MirrorInventoryLimit
	}
	return nil
}

func (state mirrorSelectionReader) finish(sess *session, checkpoint MirrorCheckpoint) (MirrorSelection, error) {
	if state.waitForClose {
		return MirrorSelection{}, mirrorResponseMalformed(sess, errIMAPMirrorSwitchBoundary)
	}
	state.UIDValidity = state.selectInfo.uidvalidity
	if !state.existsSeen || state.UIDValidity == 0 || state.UIDNext == 0 || (state.noModSeq && state.HighestModSeq != 0) {
		return MirrorSelection{}, mirrorResponseMalformed(sess, errors.New("EXAMINE lacks consistent mailbox identity or count evidence"))
	}
	if state.HighestModSeq == 0 {
		state.Protocol = MirrorBaseline
	}
	if state.Protocol == MirrorBaseline {
		state.HighestModSeq = 0
	}
	if state.Protocol != MirrorQresync || !state.DeltaComplete || state.UIDValidity != checkpoint.UIDValidity ||
		state.HighestModSeq < checkpoint.HighestModSeq {
		state.DeltaComplete, state.Vanished, state.Changed = false, nil, nil
	}
	return state.MirrorSelection, nil
}

func mirrorExists(line string) (uint32, bool, error) {
	fields := strings.Fields(line)
	if len(fields) < 3 || fields[0] != "*" || fields[1][0] < '0' || fields[1][0] > '9' || !strings.EqualFold(fields[2], "EXISTS") {
		return 0, false, nil
	}
	count, err := strconv.ParseUint(fields[1], 10, 32)
	if err != nil || len(fields) != 3 {
		return 0, true, errors.New("invalid IMAP EXISTS response")
	}
	return uint32(count), true, nil
}

func mirrorVanishedRange(token string) (MirrorUIDRange, error) {
	first, last, interval := strings.Cut(token, ":")
	lower, err := parsePositiveUIDValue(first)
	if err != nil {
		return MirrorUIDRange{}, errors.New("invalid IMAP VANISHED UID")
	}
	upper := lower
	if interval {
		upper, err = parsePositiveUIDValue(last)
		if err != nil {
			return MirrorUIDRange{}, errors.New("invalid IMAP VANISHED range")
		}
	}
	return MirrorUIDRange{First: min(lower, upper), Last: max(lower, upper)}, nil
}

func mirrorObjectID(value string) (string, error) {
	objectID := strings.TrimSpace(value)
	if !strings.HasPrefix(objectID, "(") || !strings.HasSuffix(objectID, ")") {
		return "", errors.New("invalid IMAP object identifier framing")
	}
	objectID = objectID[1 : len(objectID)-1]
	if len(objectID) == 0 || len(objectID) > 255 || strings.ContainsFunc(objectID, func(c rune) bool {
		valid := c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '-'
		return !valid
	}) {
		return "", errors.New("invalid IMAP object identifier")
	}
	return objectID, nil
}

func mirrorResponseMalformed(sess *session, cause error) error {
	sess.dirty = true
	return &transport.TransportError{Code: transport.CodeIMAPResponseMalformed, Message: "IMAP mirror evidence is invalid", Err: cause}
}
