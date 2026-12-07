// Package imapclient implements the IMAP4rev1 client that MailCLI uses for
// direct mailbox reads, mutations and the Sent copy of a sent message.
//
// It provides a per-account pooled session (implicit TLS on the configured
// port or verified STARTTLS, password or XOAUTH2, optional UTF8=ACCEPT) and these
// operations: mailbox LIST and STATUS, SELECT, UID SEARCH and message identity
// resolution by Message-ID, UID FETCH of flags, headers, excerpt prefixes and
// complete sources (always BODY.PEEK), UID STORE, COPY, MOVE (with a verified
// COPY plus flag plus UID EXPUNGE fallback), delete to Trash, APPEND of a sent
// message and a cross-process per-account mutation lock.
//
// Response parsing is intentionally bounded: untagged "* ..." lines,
// continuation "+ ..." lines, and a final tagged "tag OK|NO|BAD ..." line.
// Quoted strings are unescaped. LIST and FETCH literals are reconstructed
// before their values are parsed; malformed responses fail the operation.
package imapclient

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"mailcli/internal/transport"
)

const (
	flagSeen                 = "\\Seen"
	imapDialTimeout          = 10 * time.Second
	maxIMAPResponseLineBytes = 1 << 20
	maxListLiteralBytes      = 1 << 20
	maxListResponseBytes     = 8 << 20
	maxListLiteralCount      = 128
	maxFetchLiteralCount     = 128
	maxFetchNestingDepth     = 128
	maxUIDSearchResults      = 100000
	maxMessageIDHeaderBytes  = 1 << 20
)

const (
	// MaxListOperationResponseBytes includes physical lines, literal payloads, and tagged completion.
	MaxListOperationResponseBytes int64 = 32 << 20
	// MaxListOperationResponseLines counts untagged logical lines, including ignored lines.
	MaxListOperationResponseLines = 10_000
	// MaxListOperationMailboxes caps parsed results for one LIST command.
	MaxListOperationMailboxes = 10_000
)

// mailbox carries the parsed server identity and hierarchy for a LIST response.
type mailbox struct {
	name        string // historical alias for wireName in package-local tests
	wireName    string
	displayName string
	displayPath []string
	delimiter   string
	encoding    transport.MailboxEncoding
	flags       []string
}

type contextDialer interface {
	DialContext(ctx context.Context, network, address string) (net.Conn, error)
}

func (c *Client) dial(ctx context.Context, cfg transport.ImapConfig) (net.Conn, error) {
	host := cfg.Host
	port := cfg.Port
	if port == 0 {
		port = 993
		if cfg.RequireStartTLS {
			port = 143
		}
	}
	addr := net.JoinHostPort(host, strconv.Itoa(port))

	d := c.dialer
	if d == nil {
		network := &net.Dialer{Timeout: imapDialTimeout}
		d = network
		if !cfg.RequireStartTLS {
			d = &tls.Dialer{NetDialer: network, Config: c.tlsConfig(host)}
		}
	}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, wrapDialError(ctx, err)
	}
	return conn, nil
}

func (c *Client) tlsConfig(host string) *tls.Config {
	if c.TLSConfig != nil {
		cfg := c.TLSConfig.Clone()
		if cfg.ServerName == "" {
			cfg.ServerName = host
		}
		return cfg
	}
	return &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}
}

func (c *Client) readGreeting(ctx context.Context, sess *session) error {
	if err := c.setDeadline(ctx, sess); err != nil {
		return wrapIOError(ctx, err, transport.CodeIMAPConnectFailed, "IMAP greeting deadline")
	}
	line, err := c.readLine(sess)
	if err != nil {
		return wrapIOError(ctx, err, transport.CodeIMAPConnectFailed, "IMAP greeting read")
	}
	if !strings.HasPrefix(line, "* ") {
		sess.dirty = true
		return &transport.TransportError{
			Code:    transport.CodeIMAPResponseMalformed,
			Message: "IMAP greeting is malformed",
			Err:     fmt.Errorf("got %q", line),
		}
	}
	sess.mailboxEncoding = transport.MailboxEncodingModifiedUTF7
	return sess.readStatusCapabilities(line, "", "greeting")
}

func (c *Client) enableUTF8(ctx context.Context, sess *session) error {
	if !sess.utf8Accept {
		return nil
	}
	tag := sess.nextTag()
	if err := c.setDeadline(ctx, sess); err != nil {
		return wrapIOError(ctx, err, transport.CodeIMAPTimeout, "IMAP ENABLE UTF8 deadline")
	}
	if err := c.writeLine(sess, tag+" ENABLE UTF8=ACCEPT"); err != nil {
		return wrapIOError(ctx, err, transport.CodeIMAPConnectFailed, "IMAP ENABLE UTF8 write")
	}
	enabled := false
	budget := responseBudget{}
	for range maxFlagResponseCount {
		line, wireBytes, err := c.readLineWithWireByteCount(sess)
		if err != nil {
			return wrapIOError(ctx, err, transport.CodeIMAPConnectFailed, "IMAP ENABLE UTF8 read")
		}
		if err := budget.consume(sess, wireBytes, false); err != nil {
			return err
		}
		if strings.HasPrefix(strings.ToUpper(line), "* ENABLED ") {
			for capability := range strings.FieldsSeq(line[len("* ENABLED "):]) {
				if strings.EqualFold(capability, "UTF8=ACCEPT") {
					enabled = true
				}
			}
			continue
		}
		if line != tag && !strings.HasPrefix(line, tag+" ") {
			continue
		}
		status, statusErr := parseTaggedCompletionStatus(line, tag)
		if statusErr != nil {
			return malformedTaggedCommandResponse(sess, "ENABLE", statusErr)
		}
		if status == "OK" && enabled {
			sess.mailboxEncoding = transport.MailboxEncodingUTF8
		}
		if sess.utf8Only && sess.mailboxEncoding != transport.MailboxEncodingUTF8 {
			sess.dirty = true
			return &transport.TransportError{
				Code:    transport.CodeIMAPResponseMalformed,
				Message: "IMAP UTF8=ONLY capability was not enabled",
				Err:     fmt.Errorf("ENABLE UTF8=ACCEPT returned %s without UTF8=ACCEPT", status),
			}
		}
		return nil
	}
	return completionResponseLimitExceeded(sess, "command response lines", maxFlagResponseCount)
}

func (c *Client) refreshCapabilities(ctx context.Context, sess *session) error {
	tag := sess.nextTag()
	if err := c.setDeadline(ctx, sess); err != nil {
		return wrapIOError(ctx, err, transport.CodeIMAPTimeout, "IMAP CAPABILITY deadline")
	}
	if err := c.writeLine(sess, tag+" CAPABILITY"); err != nil {
		return wrapIOError(ctx, err, transport.CodeIMAPConnectFailed, "IMAP CAPABILITY write")
	}
	seen := false
	var capabilities []string
	remaining := maxFlagResponseBytes
	for range maxFlagResponseCount {
		line, err := c.readLine(sess)
		if err != nil {
			return wrapIOError(ctx, err, transport.CodeIMAPConnectFailed, "IMAP CAPABILITY read")
		}
		remaining -= len(line) + 2
		if remaining < 0 {
			break
		}
		if strings.HasPrefix(strings.ToUpper(line), "* CAPABILITY ") {
			if seen || strings.ContainsAny(line, "\t]") {
				return malformedTaggedCommandResponse(sess, "CAPABILITY", fmt.Errorf("duplicate or malformed capability response"))
			}
			seen, capabilities = true, capabilityLineTokens(line)
		}
		if !strings.HasPrefix(line, tag+" ") {
			continue
		}
		status, err := parseTaggedCompletionStatus(line, tag)
		if err != nil {
			return malformedTaggedCommandResponse(sess, "CAPABILITY", err)
		}
		if status != "OK" {
			return taggedCommandRejection("CAPABILITY", status, strings.TrimPrefix(line, tag+" "+status+" "))
		}
		if !seen || !sess.observeCapabilities(capabilities) {
			return malformedTaggedCommandResponse(sess, "CAPABILITY", fmt.Errorf("missing or invalid capability response"))
		}
		return nil
	}
	return malformedTaggedCommandResponse(sess, "CAPABILITY", fmt.Errorf("capability response exceeded its budget"))
}

func (c *Client) doLogin(ctx context.Context, sess *session, tag string, cfg transport.ImapConfig) error {
	if err := c.setDeadline(ctx, sess); err != nil {
		return wrapIOError(ctx, err, transport.CodeIMAPTimeout, "IMAP login deadline")
	}
	username, err := safeQuoteIMAP(cfg.Username)
	if err != nil {
		return err
	}
	password, err := safeQuoteIMAPBytes(cfg.Password)
	if err != nil {
		return err
	}
	defer wipeBytes(password)
	cmd := make([]byte, 0, len(tag)+7+len(username)+1+len(password))
	cmd = append(cmd, tag...)
	cmd = append(cmd, " LOGIN "...)
	cmd = append(cmd, username...)
	cmd = append(cmd, ' ')
	cmd = append(cmd, password...)
	defer wipeBytes(cmd)
	if err := c.writeLineBytes(sess, cmd); err != nil {
		return wrapIOError(ctx, err, transport.CodeIMAPAuthFailed, "IMAP LOGIN write")
	}
	status, responseText, err := c.readFinal(ctx, sess, tag, "LOGIN", transport.CodeIMAPAuthFailed)
	if err != nil {
		return err
	}
	if status == "OK" {
		return sess.readStatusCapabilities(tag+" "+status+" "+responseText, tag, "LOGIN")
	}
	return taggedCommandRejection("LOGIN", status, responseText)
}

type session struct {
	conn              net.Conn
	br                *bufio.Reader
	bw                *bufio.Writer
	nextTag           func() string
	mailboxEncoding   transport.MailboxEncoding
	selectedMailbox   string
	utf8Accept        bool
	utf8Only          bool
	capabilitiesKnown bool
	moveSupported     bool
	startTLSSupported bool
	condstore         bool
	idle              bool
	qresync           bool
	qresyncAttempted  bool
	qresyncEnabled    bool
	objectID          bool
	esearch           bool
	loginDisabled     bool
	plainAuth         bool
	xoauth2           bool
	saslInitial       bool
	// rev2Only marks a server that advertises IMAP4rev2 without IMAP4rev1;
	// MailCLI parses only rev1 responses and never sends ENABLE IMAP4rev2.
	rev2Only bool
	// dirty marks an IO-level failure (read, write, deadline, cancel): the
	// connection state is no longer trustworthy and the pooled session must
	// be discarded. Protocol rejections (NO/BAD) do not set it.
	dirty bool
}

func (sess *session) readStatusCapabilities(line, tag, command string) error {
	code, err := flagResponseCode(line, tag)
	if err != nil {
		return malformedTaggedCommandResponse(sess, command, err)
	}
	name, values, _ := strings.Cut(code, " ")
	if !strings.EqualFold(name, "CAPABILITY") {
		sess.capabilitiesKnown = false
		return nil
	}
	if !sess.observeCapabilities(strings.Fields(strings.ToUpper(values))) {
		return malformedTaggedCommandResponse(sess, command, fmt.Errorf("invalid IMAP capability response code"))
	}
	return nil
}

func (sess *session) observeCapabilities(tokens []string) bool {
	rev1, rev2, move, utf8Accept, utf8Only, startTLS := false, false, false, false, false, false
	condstore, qresync, objectID, idle, esearch := false, false, false, false, false
	xoauth2, saslInitial := false, false
	loginDisabled, plainAuth := false, false
	for _, token := range tokens {
		if !validFlagAtom(token) {
			return false
		}
		switch token {
		case "IMAP4REV1":
			rev1 = true
		case "IMAP4REV2":
			rev2, move = true, true
		case "MOVE":
			move = true
		case "STARTTLS":
			startTLS = true
		case "CONDSTORE":
			condstore = true
		case "IDLE":
			idle = true
		case "QRESYNC":
			qresync = true
		case "OBJECTID":
			objectID = true
		case "ESEARCH":
			esearch = true
		case "LOGINDISABLED":
			loginDisabled = true
		case "AUTH=PLAIN":
			plainAuth = true
		case "AUTH=XOAUTH2":
			xoauth2 = true
		case "SASL-IR":
			saslInitial = true
		case "UTF8=ACCEPT":
			utf8Accept = true
		case "UTF8=ONLY":
			utf8Accept, utf8Only = true, true
		}
	}
	if !rev1 && !rev2 {
		return false
	}
	sess.capabilitiesKnown, sess.moveSupported, sess.rev2Only = true, move, rev2 && !rev1
	sess.utf8Accept, sess.utf8Only = utf8Accept, utf8Only
	sess.startTLSSupported = startTLS
	sess.condstore, sess.qresync, sess.objectID = condstore || qresync, qresync, objectID
	sess.esearch = esearch
	sess.idle = idle
	sess.loginDisabled, sess.plainAuth = loginDisabled, plainAuth
	sess.xoauth2, sess.saslInitial = xoauth2, saslInitial
	return true
}

// connect dials and logs in, returning a ready session. When the server
// rejects the OAuth access token and the configuration carries a renewer,
// it renews the token once and dials once more; a second rejection is
// returned. The session outlives ctx: per-command cancellation is handled by
// the acquire watcher, which force-closes the connection.
func (c *Client) connect(ctx context.Context, cfg transport.ImapConfig) (*session, error) {
	sess, err := c.connectOnce(ctx, cfg)
	if err == nil || cfg.OAuthRenewer == nil || cfg.AccessToken == "" || !errors.Is(err, transport.ErrOAuthAccessRejected) {
		return sess, err
	}
	token, renewErr := cfg.OAuthRenewer.Renew(ctx, cfg.AccessToken)
	if renewErr != nil {
		return nil, renewErr
	}
	if token == "" || token == cfg.AccessToken {
		return nil, err
	}
	cfg.AccessToken = token
	return c.connectOnce(ctx, cfg)
}

func (c *Client) connectOnce(ctx context.Context, cfg transport.ImapConfig) (*session, error) {
	if cfg.Host == "" {
		return nil, &transport.TransportError{
			Code:    transport.CodeIMAPConnectFailed,
			Message: "IMAP host is empty",
		}
	}
	conn, err := c.dial(ctx, cfg)
	if err != nil {
		return nil, err
	}
	stopCancellation := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stopCancellation()
	sess := &session{
		conn: conn,
		br:   bufio.NewReader(conn),
		bw:   bufio.NewWriter(conn),
	}
	prefix := makeTagPrefix()
	var cmdNum int
	sess.nextTag = func() string {
		cmdNum++
		return fmt.Sprintf("%s%04d", prefix, cmdNum)
	}
	if err := c.readGreeting(ctx, sess); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if cfg.RequireStartTLS {
		if err := c.startTLS(ctx, sess, cfg.Host); err != nil {
			_ = conn.Close()
			return nil, err
		}
	}
	// A greeting without CAPABILITY leaves the revision and LOGINDISABLED
	// unknown; ask once before sending any credential.
	if !sess.capabilitiesKnown {
		if err := c.refreshCapabilities(ctx, sess); err != nil {
			_ = conn.Close()
			return nil, err
		}
	}
	if sess.rev2Only {
		_ = conn.Close()
		return nil, unsupportedIMAPRevision()
	}
	var authErr error
	if cfg.AccessToken != "" {
		authErr = c.authenticateXOAUTH2(ctx, sess, cfg)
	} else {
		authErr = c.authenticatePassword(ctx, sess, cfg)
	}
	if authErr != nil {
		_ = conn.Close()
		return nil, authErr
	}
	if !sess.capabilitiesKnown {
		err = c.refreshCapabilities(ctx, sess)
	}
	if err == nil && sess.rev2Only {
		_ = conn.Close()
		return nil, unsupportedIMAPRevision()
	}
	if err == nil {
		err = c.enableUTF8(ctx, sess)
	}
	if err != nil {
		_ = conn.Close()
		if cfg.AccessToken != "" {
			return nil, &transport.TransportError{Code: transport.ErrorCode(err), Message: "IMAP capabilities could not be verified after XOAUTH2", Err: ctx.Err()}
		}
		return nil, err
	}
	return sess, nil
}

func unsupportedIMAPRevision() error {
	return &transport.TransportError{Code: transport.CodeIMAPProtocolUnsupported,
		Message: "the IMAP server supports only IMAP4rev2, which MailCLI does not support yet"}
}

type selectInfo struct {
	uidvalidity uint32
	exists      int
	existsKnown bool
	permissions flagPermissions
}

func (c *Client) doSelectInfo(ctx context.Context, sess *session, tag, mbox string) (selectInfo, error) {
	return c.selectFlagInfo(ctx, sess, tag, mbox, false)
}

func (c *Client) selectFlagInfo(ctx context.Context, sess *session, tag, mbox string, conditional bool) (selectInfo, error) {
	var info selectInfo
	if err := c.setDeadline(ctx, sess); err != nil {
		return info, wrapCommandIOError(ctx, err, "IMAP SELECT deadline")
	}
	quotedMailbox, err := safeQuoteIMAP(mbox)
	if err != nil {
		return info, err
	}
	selectedMailbox := quotedMailbox
	if conditional {
		quotedMailbox += " (CONDSTORE)"
	}
	if err := c.writeLine(sess, tag+" SELECT "+quotedMailbox); err != nil {
		return info, wrapCommandIOError(ctx, err, "IMAP SELECT write")
	}
	remaining := int64(maxFlagResponseBytes)
	for range maxFlagResponseCount {
		line, literals, _, err := c.readLogicalLineWithLiteralReaderCounted(sess, maxIMAPResponseLineBytes, remaining, maxFetchLiteralCount, nil, nil)
		if err != nil {
			return info, wrapCommandIOError(ctx, err, "IMAP SELECT read")
		}
		remaining -= int64(len(line) + 2)
		for _, literal := range literals {
			remaining -= int64(len(literal))
		}
		if remaining < 0 {
			break
		}
		isTaggedCompletion := strings.HasPrefix(line, tag+" ")
		if isTaggedCompletion {
			status, statusErr := parseTaggedCompletionStatus(line, tag)
			if statusErr != nil {
				return info, malformedTaggedCommandResponse(sess, "SELECT", statusErr)
			}
			if status != "OK" {
				return info, rejectedTaggedCompletion(line, tag, "SELECT", status)
			}
		}
		code, err := flagResponseCode(line, tag)
		if err == nil {
			err = info.observeFlagCode(code)
		}
		if err == nil && conditional {
			err = info.permissions.observeConditionalSelection(code)
		}
		if err != nil {
			sess.dirty = true
			return info, &transport.TransportError{Code: transport.CodeIMAPResponseMalformed, Message: "IMAP SELECT metadata malformed", Err: err}
		}
		if isTaggedCompletion {
			if conditional && !info.permissions.modSeqReported {
				sess.dirty = true
				return info, &transport.TransportError{Code: transport.CodeIMAPResponseMalformed, Message: "conditional IMAP SELECT omitted modification sequence state"}
			}
			sess.selectedMailbox = selectedMailbox
			return info, nil
		}
		if strings.HasPrefix(line, "* ") {
			fields := strings.Fields(line)
			if len(fields) >= 3 && strings.EqualFold(fields[2], "EXISTS") {
				switch strings.ToUpper(fields[1]) {
				case "OK", "NO", "BAD", "BYE", "PREAUTH":
					continue
				}
				count, err := strconv.ParseUint(fields[1], 10, 32)
				if len(fields) != 3 || err != nil || fields[1][0] < '0' || fields[1][0] > '9' {
					sess.dirty = true
					return info, &transport.TransportError{Code: transport.CodeIMAPResponseMalformed, Message: fmt.Sprintf("IMAP SELECT EXISTS response has invalid count or shape (%q)", fields[1]), Err: err}
				}
				info.exists, info.existsKnown = int(count), true
			}
		}
	}
	sess.dirty = true
	return info, &transport.TransportError{Code: transport.CodeIMAPResponseMalformed, Message: "IMAP SELECT exceeded its response budget"}
}
