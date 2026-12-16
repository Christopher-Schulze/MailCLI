package mail

import (
	"context"
	"fmt"
	stdmail "net/mail"
	"strings"

	"mailcli/internal/mailref"
)

// ThreadSource carries the reply/forward derivation inputs read from the
// source message's header block.
type ThreadSource struct {
	Subject             string
	Date                string
	From                string
	FromDisplay         string
	FromParseError      error
	ReplyTo             []Recipient
	ReplyToParseError   error
	To                  []Recipient
	CC                  []Recipient
	MessageID           string
	References          string
	InReplyTo           string
	RecipientParseError error
}

// ThreadSourceProvider resolves a source message's thread headers from the
// local Mail store, or over IMAP for a server ref. The durable store gateway
// implements it; the Mail.app fallback does not, so reply/forward derivation
// requires the store.
type ThreadSourceProvider interface {
	MessageThreadSource(ctx context.Context, ref string) (ThreadSource, error)
}

// derivationSource returns the account that holds the source message of a
// reply or forward, and whether a draft can be derived from this kind of ref:
// from a store-bound message ref or a macOS server ref. A Linux server ref
// carries a scope and stays excluded, because Linux derives from its mirror.
func derivationSource(ref string) (accountID string, usable bool) {
	if mailref.IsServerRef(ref) {
		server, err := mailref.DecodeServer(ref)
		return server.AccountID, err == nil && server.Scope == nil
	}
	message, err := mailref.DecodeMessage(ref)
	return message.AccountID, err == nil && message.IsStoreBound()
}

func validateDerivationSource(ref string) error {
	if _, usable := derivationSource(ref); !usable {
		return validationError("reply and forward drafts require a store-bound source message ref; on macOS a server ref works too")
	}
	return nil
}

// maximumThreadReferences bounds the References chain written into new drafts.
const maximumThreadReferences = 20

// ThreadSource resolves the source message headers for reply/forward
// derivation. Gateways without store-bound header access fail with a typed
// error instead of guessing.
func (s *Service) ThreadSource(ctx context.Context, ref string) (ThreadSource, error) {
	if ref == "" {
		return ThreadSource{}, validationError("message ref is required")
	}
	provider, ok := s.reads.(ThreadSourceProvider)
	if !ok {
		return ThreadSource{}, &OperationError{
			Code:    "store_bound_reference_required",
			Message: "reply and forward derivation requires the local Mail store",
		}
	}
	return provider.MessageThreadSource(ctx, ref)
}

// InferDerivedSender chooses the sender of a reply or forward draft from the
// account that holds the source message: the address of that account found in
// the source's To or CC, otherwise its only address. The sender is empty when
// the choice is not unique, so the draft stays unsendable until the caller
// names a sender, but the account reference still binds because the source
// account is identified independently of the sender choice. All values are
// empty when no account matches or the account is unusable. The third return
// value carries the usable source account's own identities even when its
// sender is ambiguous.
func (s *Service) InferDerivedSender(ctx context.Context, messageRef string, source ThreadSource) (string, string, []string) {
	sourceAccountID, _ := derivationSource(messageRef)
	if sourceAccountID == "" {
		return "", "", nil
	}
	accounts, err := s.ListAccounts(ctx)
	if err != nil {
		return "", "", nil
	}
	for _, account := range accounts {
		decoded, err := mailref.DecodeAccount(account.Ref)
		if err != nil || !strings.EqualFold(decoded.AccountID, sourceAccountID) {
			continue
		}
		if account.State == "disabled" || account.State == "degraded" || (account.Linux != nil && !account.Linux.Enabled) {
			return "", "", nil
		}
		identities := derivedSenderIdentities(account)
		if from := derivedSenderAddress(identities, source); from != "" {
			return from, account.Ref, identities
		}
		return "", account.Ref, identities
	}
	return "", "", nil
}

func derivedSenderIdentities(account Account) []string {
	var addresses []string
	seen := map[string]bool{}
	for _, group := range [][]string{account.EmailAddresses, account.ConfiguredSenderAliases, account.DiscoveredSenderIdentities} {
		for _, candidate := range group {
			key, err := recipientAddressKey(Recipient{Address: candidate})
			if err == nil && !seen[key] {
				seen[key] = true
				addresses = append(addresses, key)
			}
		}
	}
	return addresses
}

func derivedSenderAddress(addresses []string, source ThreadSource) string {
	if source.RecipientParseError != nil {
		return ""
	}
	matched := ""
	for _, group := range [][]Recipient{source.To, source.CC} {
		for _, recipient := range group {
			key, err := recipientAddressKey(recipient)
			if err != nil {
				return ""
			}
			for _, address := range addresses {
				if key == address {
					if matched != "" && matched != address {
						return ""
					}
					matched = address
				}
			}
		}
	}
	if matched != "" {
		return matched
	}
	if len(addresses) == 1 {
		return addresses[0]
	}
	return ""
}

// DeriveReplyInput merges source-derived defaults with the caller input.
// Explicit input fields win (documented last-wins). The subject gains exactly
// one Re:/Fwd: prefix after stripping existing ones; reply recipients default
// to the complete source Reply-To list (preferred) or From address; reply --all
// promotes the source To/CC recipients into CC minus the reply targets and
// final To roles and verified own identities; the thread chain is the source
// References plus the source Message-ID, bounded to maximumThreadReferences,
// deduplicated, and free of control characters.
func DeriveReplyInput(source ThreadSource, kind DraftKind, replyAll bool, input DraftInput, ownIdentities []string) (DraftInput, string, string, error) {
	subject := threadSubject(source.Subject, kind)
	if input.SubjectSet || input.Subject != "" {
		subject = input.Subject
	}
	out := input
	out.Subject = subject

	if kind == DraftKindReply {
		deriveTo := !input.ToSet && len(out.To) == 0
		deriveCC := replyAll && !input.CCSet && len(out.CC) == 0
		var targets []Recipient
		if deriveTo || deriveCC {
			var err error
			targets, err = replyTargetRecipients(source)
			if err != nil && deriveTo {
				return DraftInput{}, "", "", err
			}
		}
		if deriveTo {
			out.To = append([]Recipient(nil), targets...)
		}
		if deriveCC {
			if source.RecipientParseError != nil {
				return DraftInput{}, "", "", &OperationError{
					Code: "invalid_message_source", Message: "source To or CC header is malformed; automatic reply-all requires complete recipients",
				}
			}
			out.CC = promotedReplyAllRecipients(source.To, source.CC, targets, out.To, ownIdentities)
		}
		if replyAll {
			out.CC = deduplicateRecipientsAgainst(out.CC, out.To)
		}
	}

	// Empty References and In-Reply-To headers carry no ancestry;
	// applicant-tracking systems send them, so they are treated as absent.
	references := source.References
	if references == "" && source.InReplyTo != "" {
		ancestors, complete := scanMessageIDs(source.InReplyTo)
		if !complete || len(ancestors) == 0 {
			return DraftInput{}, "", "", invalidThreadMessageID("source In-Reply-To header is malformed")
		}
		if len(ancestors) == 1 {
			references = ancestors[0]
		}
	}
	chain, err := threadChain(references, source.MessageID)
	if err != nil {
		return DraftInput{}, "", "", err
	}
	return out, source.MessageID, chain, nil
}

// threadSubject normalizes the source subject to exactly one prefix.
func threadSubject(subject string, kind DraftKind) string {
	trimmed := strings.TrimSpace(subject)
	for {
		match := subjectPrefix.FindStringSubmatchIndex(trimmed)
		if match == nil {
			break
		}
		trimmed = strings.TrimSpace(trimmed[match[2]:match[3]] + trimmed[match[1]:])
	}
	prefix := "Re: "
	if kind == DraftKindForward {
		prefix = "Fwd: "
	}
	return prefix + trimmed
}

func promotedReplyAllRecipients(to []Recipient, cc []Recipient, targets []Recipient, existingTo []Recipient, ownIdentities []string) []Recipient {
	seen := make(map[string]struct{}, len(existingTo)+len(targets)+len(ownIdentities))
	for _, identity := range ownIdentities {
		if key, err := recipientAddressKey(Recipient{Address: identity}); err == nil {
			seen[key] = struct{}{}
		}
	}
	for _, target := range targets {
		if key, err := recipientAddressKey(target); err == nil {
			seen[key] = struct{}{}
		}
	}
	for _, recipient := range existingTo {
		if key, err := recipientAddressKey(recipient); err == nil {
			seen[key] = struct{}{}
		}
	}
	promoted := make([]Recipient, 0, len(to)+len(cc))
	for _, group := range [][]Recipient{to, cc} {
		for _, recipient := range group {
			key, err := recipientAddressKey(recipient)
			if err != nil {
				promoted = append(promoted, recipient)
				continue
			}
			if key == "" {
				continue
			}
			if _, duplicate := seen[key]; duplicate {
				continue
			}
			seen[key] = struct{}{}
			promoted = append(promoted, recipient)
		}
	}
	return promoted
}

func replyTargetRecipients(source ThreadSource) ([]Recipient, error) {
	if source.ReplyToParseError != nil {
		return nil, &OperationError{
			Code: "invalid_message_source", Message: fmt.Sprintf("source Reply-To header is malformed: %v", source.ReplyToParseError),
		}
	}
	if len(source.ReplyTo) > 0 {
		return append([]Recipient(nil), source.ReplyTo...), nil
	}
	if source.FromParseError != nil {
		return nil, &OperationError{
			Code: "invalid_message_source", Message: source.FromParseError.Error(),
		}
	}
	if source.From != "" {
		recipient, err := recipientFromFormatted(source.From)
		if err != nil {
			return nil, &OperationError{
				Code:    "invalid_message_source",
				Message: fmt.Sprintf("source reply target is not a valid address: %v", err),
			}
		}
		return []Recipient{recipient}, nil
	}
	return nil, &OperationError{
		Code:    "invalid_message_source",
		Message: "source message has no reply target",
	}
}

func deduplicateRecipientsAgainst(recipients []Recipient, existing []Recipient) []Recipient {
	seen := make(map[string]struct{}, len(existing)+len(recipients))
	for _, recipient := range existing {
		if key, err := recipientAddressKey(recipient); err == nil {
			seen[key] = struct{}{}
		}
	}
	result := make([]Recipient, 0, len(recipients))
	for _, recipient := range recipients {
		key, err := recipientAddressKey(recipient)
		if err != nil || key == "" {
			result = append(result, recipient)
			continue
		}
		if _, duplicate := seen[key]; duplicate {
			continue
		}
		seen[key] = struct{}{}
		result = append(result, recipient)
	}
	return result
}

func recipientAddressKey(recipient Recipient) (string, error) {
	parsed, err := stdmail.ParseAddress(recipient.Address)
	if err != nil || parsed.Address == "" {
		if err == nil {
			err = fmt.Errorf("recipient address is empty")
		}
		return "", err
	}
	at := strings.LastIndexByte(parsed.Address, '@')
	if at <= 0 || at == len(parsed.Address)-1 {
		return "", fmt.Errorf("recipient address has no mailbox domain")
	}
	return MailboxAddrSpec(parsed.Address[:at+1] + strings.ToLower(parsed.Address[at+1:])), nil
}

// threadChain builds the outgoing References value from the source headers.
func threadChain(references string, messageID string) (string, error) {
	return canonicalThreadReferences(references, messageID)
}

// canonicalThreadReferences validates and canonicalizes a References chain.
// Valid entries remain in first-seen order, the direct parent is removed from
// any historical position and appended exactly once, and the final chain is
// capped to the newest maximumThreadReferences entries.
func canonicalThreadReferences(references, messageID string) (string, error) {
	// Control characters must be checked on the RAW header values:
	// strings.Fields treats CR/LF as whitespace and would hide them.
	if strings.ContainsAny(references, "\r\n") || strings.ContainsAny(messageID, "\r\n") {
		return "", &OperationError{
			Code:    "invalid_message_source",
			Message: "source thread headers contain control characters",
		}
	}

	parent := ""
	if messageID != "" {
		if strings.TrimSpace(messageID) != messageID {
			return "", invalidThreadMessageID("source message ID must be one standalone angle-bracket Message-ID")
		}
		if err := validateThreadMessageID(messageID); err != nil {
			return "", err
		}
		parent = messageID
	}

	fields, complete := scanMessageIDs(references)
	if !complete || references != "" && len(fields) == 0 {
		return "", invalidThreadMessageID("source thread header contains a malformed Message-ID")
	}
	chain := make([]string, 0, len(fields)+1)
	seen := make(map[string]struct{}, len(fields)+1)
	for _, field := range fields {
		if field == parent {
			continue
		}
		if _, duplicate := seen[field]; duplicate {
			continue
		}
		seen[field] = struct{}{}
		chain = append(chain, field)
	}
	if parent != "" {
		chain = append(chain, parent)
	}
	if len(chain) > maximumThreadReferences {
		chain = chain[len(chain)-maximumThreadReferences:]
	}
	return strings.Join(chain, " "), nil
}

func validateThreadMessageID(value string) error {
	if value == "" || !strings.HasPrefix(value, "<") || !strings.HasSuffix(value, ">") {
		return invalidThreadMessageID("source thread header contains a malformed Message-ID")
	}
	ids, complete := scanMessageIDs(value)
	if !complete || len(ids) != 1 || ids[0] != value {
		return invalidThreadMessageID("source thread header contains a malformed Message-ID")
	}
	return nil
}

func invalidThreadMessageID(message string) error {
	return &OperationError{Code: "invalid_message_source", Message: message}
}

func recipientFromFormatted(formatted string) (Recipient, error) {
	parsed, err := stdmail.ParseAddress(formatted)
	if err != nil {
		return Recipient{}, err
	}
	return Recipient{Name: parsed.Name, Address: MailboxAddrSpec(parsed.Address)}, nil
}
