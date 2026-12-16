package mail

import (
	"context"
	"fmt"
	stdmail "net/mail"
	"strings"

	"mailcli/internal/accounts"
	"mailcli/internal/keychain"
	"mailcli/internal/mailref"
	"mailcli/internal/transport"
)

type resolvedSendIdentity struct {
	Sender     string
	Credential string
	Binding    *AccountBinding
}

// ProfileSendRoute holds the current transport inputs for one protected profile.
// Only Recovery is serialized to the local send claim. SentMailbox is the LIST
// entry of the mailbox that Sent pins.
type ProfileSendRoute struct {
	Submit      transport.SubmitConfig
	Sent        transport.ImapConfig
	SentMailbox transport.MailboxInfo
	Recovery    SendRecoveryIdentity
	Verify      func(context.Context) error
	LockAccount func(context.Context, func() error) error
}

type draftSubmitRoute struct {
	sender     string
	credential string
	submit     transport.SubmitConfig
	sent       transport.ImapConfig
	recovery   *SendRecoveryIdentity
	profile    *ProfileSendRoute
}

func (s *Service) draftSubmitRoute(ctx context.Context, draft Draft) (draftSubmitRoute, error) {
	if s.send.ResolveProfile != nil {
		sender, err := sendSender(draft.From)
		if err != nil {
			return draftSubmitRoute{}, err
		}
		profile, err := s.send.ResolveProfile(ctx, draft, nil)
		if err != nil {
			return draftSubmitRoute{}, err
		}
		normalized, err := normalizeSendRecoveryIdentity(profile.Recovery)
		if err != nil || normalized != profile.Recovery {
			return draftSubmitRoute{}, &OperationError{Code: "send_identity_unverifiable", DraftRef: draft.Ref,
				Message: "the configured Linux Sent route cannot be persisted safely", Err: err}
		}
		return draftSubmitRoute{sender: sender, submit: profile.Submit, sent: profile.Sent, recovery: &profile.Recovery, profile: &profile}, nil
	}
	identity, err := s.resolveSendIdentity(ctx, draft)
	if err != nil {
		return draftSubmitRoute{}, err
	}
	smtpHost, smtpPort, imapHost, imapPort, err := ResolveTransportHosts(identity.Sender, identity.Binding)
	if err != nil {
		return draftSubmitRoute{}, err
	}
	recovery, err := newSendRecoveryIdentity(identity, imapHost, imapPort)
	if err != nil {
		return draftSubmitRoute{}, err
	}
	return draftSubmitRoute{
		sender: identity.Sender, credential: identity.Credential, recovery: recovery,
		submit: transport.SubmitConfig{Host: smtpHost, Port: smtpPort, Username: identity.Credential},
		sent:   transport.ImapConfig{Host: imapHost, Port: imapPort, Username: identity.Credential},
	}, nil
}

func (s *Service) resolveRecoveryRoute(ctx context.Context, draft Draft, attempt SendAttempt) (ProfileSendRoute, error) {
	if s.send.ResolveProfile != nil {
		if attempt.RecoveryIdentity == nil || attempt.RecoveryIdentity.StoreUUID == "" {
			return ProfileSendRoute{}, &OperationError{Code: "send_identity_unverifiable", DraftRef: draft.Ref,
				Message: "the retained claim has no original Linux receiving profile; inspect Sent manually"}
		}
		return s.send.ResolveProfile(ctx, draft, attempt.RecoveryIdentity)
	}
	identity, config, err := s.resolveSendRecoveryTarget(ctx, draft, attempt)
	if err != nil {
		return ProfileSendRoute{}, err
	}
	password, err := s.loadDraftSendPassword(ctx, identity.Sender, identity.Credential)
	if err != nil {
		return ProfileSendRoute{}, err
	}
	config.Password = password
	return ProfileSendRoute{Sent: config}, nil
}

// SentCopyReferencer names a proven Sent copy with the server ref that the
// gateway's own read commands accept. Linux binds its server refs to the local
// store; without this interface the ref is the unbound macOS form.
type SentCopyReferencer interface {
	SentCopyRef(ctx context.Context, accountID string, mailbox transport.MailboxInfo, uidValidity, uid uint32) (string, error)
}

// sentCopyRef returns the server ref of a proven Sent copy, or "" if the claim
// names no account or the ref cannot be built. The ref is a convenience: the
// recorded mailbox, UIDVALIDITY and UID stay the evidence either way.
func (s *Service) sentCopyRef(ctx context.Context, attempt SendAttempt, mailbox *transport.MailboxInfo, uidValidity, uid uint32) string {
	if mailbox == nil || attempt.RecoveryIdentity == nil || attempt.RecoveryIdentity.AccountID == "" {
		return ""
	}
	accountID := attempt.RecoveryIdentity.AccountID
	var ref string
	var err error
	if referencer, ok := s.reads.(SentCopyReferencer); ok {
		ref, err = referencer.SentCopyRef(ctx, accountID, *mailbox, uidValidity, uid)
	} else {
		ref, err = mailref.EncodeServer(mailref.Server{
			AccountID: accountID, MailboxPath: transport.AccountMailboxPath(*mailbox), UIDValidity: uidValidity, UID: uid,
		})
	}
	if err != nil {
		return ""
	}
	return ref
}

func (s *Service) loadDraftSendPassword(ctx context.Context, sender, credential string) (string, error) {
	password, err := keychain.LoadContext(ctx, s.send.Credentials, credential)
	if err != nil && transport.ErrorCode(err) != keychain.CodeNotFound {
		return "", fmt.Errorf("load send credentials: %w", err)
	}
	if err != nil || password == "" {
		return "", missingCredentialsErrorFor(sender, credential)
	}
	return password, nil
}

func cloneSendRecoveryIdentity(value *SendRecoveryIdentity) *SendRecoveryIdentity {
	if value == nil {
		return nil
	}
	clone := *value
	return &clone
}

func normalizeSendRecoveryIdentity(value SendRecoveryIdentity) (SendRecoveryIdentity, error) {
	if value.StoreUUID != "" {
		if !mailref.ValidUUID(value.StoreUUID) || !mailref.ValidUUID(value.AccountID) ||
			strings.TrimSpace(value.Username) == "" || strings.ContainsAny(value.Username, "\r\n\x00") ||
			value.SentMailbox == "" || strings.ContainsAny(value.SentMailbox, "\r\n\x00") || value.SentUIDValidity == 0 ||
			(value.TLSMode != "implicit_tls" && value.TLSMode != "starttls") ||
			(value.AuthMethod != "password" && value.AuthMethod != "oauth2") || value.Port < 1 || value.Port > 65535 {
			return SendRecoveryIdentity{}, fmt.Errorf("invalid Linux send recovery profile")
		}
		var err error
		value.Host, err = accounts.NormalizeEndpointHost(value.Host)
		if err != nil {
			return SendRecoveryIdentity{}, fmt.Errorf("invalid Linux send recovery endpoint")
		}
		return value, nil
	}
	if value.SentMailbox != "" || value.TLSMode != "" || value.AuthMethod != "" || value.SentUIDValidity != 0 {
		return SendRecoveryIdentity{}, fmt.Errorf("send recovery mailbox is missing its Linux store identity")
	}
	value.AccountID = strings.ToUpper(strings.TrimSpace(value.AccountID))
	if strings.ContainsAny(value.AccountID, "\r\n\x00") {
		return SendRecoveryIdentity{}, fmt.Errorf("invalid send recovery account ID")
	}
	var err error
	value.Host, value.Port, err = normalizeBindingEndpoint("imap", value.Host, value.Port)
	if err != nil || value.Host == "" {
		return SendRecoveryIdentity{}, fmt.Errorf("invalid send recovery endpoint")
	}
	value.Username, err = normalizeBindingAddress(value.Username)
	if err != nil {
		return SendRecoveryIdentity{}, fmt.Errorf("invalid send recovery username: %w", err)
	}
	return value, nil
}

func newSendRecoveryIdentity(identity resolvedSendIdentity, host string, port int) (*SendRecoveryIdentity, error) {
	value := SendRecoveryIdentity{Host: host, Port: port, Username: identity.Credential}
	if identity.Binding != nil {
		value.AccountID = identity.Binding.AccountID
	}
	normalized, err := normalizeSendRecoveryIdentity(value)
	if err != nil {
		return nil, err
	}
	return &normalized, nil
}

func (s *Service) resolveSendRecoveryTarget(ctx context.Context, draft Draft, attempt SendAttempt) (resolvedSendIdentity, transport.ImapConfig, error) {
	if attempt.RecoveryIdentity == nil {
		return resolvedSendIdentity{}, transport.ImapConfig{}, &OperationError{
			Code: "send_identity_unverifiable", DraftRef: draft.Ref,
			Message: "the retained send claim has no original IMAP target; inspect the draft and verify Sent manually; automatic recovery and SMTP replay remain blocked",
		}
	}
	identity, err := s.resolveSendIdentity(ctx, draft)
	if err != nil {
		return resolvedSendIdentity{}, transport.ImapConfig{}, err
	}
	_, _, host, port, err := ResolveTransportHosts(identity.Sender, identity.Binding)
	if err != nil {
		return resolvedSendIdentity{}, transport.ImapConfig{}, err
	}
	current, err := newSendRecoveryIdentity(identity, host, port)
	if err != nil {
		return resolvedSendIdentity{}, transport.ImapConfig{}, err
	}
	if *current != *attempt.RecoveryIdentity {
		return resolvedSendIdentity{}, transport.ImapConfig{}, &OperationError{
			Code: "send_identity_unverifiable", DraftRef: draft.Ref,
			Message: "the configured IMAP account, endpoint or username differs from the original send target; inspect send_attempt.recovery_identity and restore that target before reconciliation; SMTP replay remains blocked",
		}
	}
	return identity, transport.ImapConfig{Host: host, Port: port, Username: identity.Credential}, nil
}

func resolveTransportIdentity(ctx context.Context, send SendTransport, draft Draft) (resolvedSendIdentity, error) {
	sender, err := sendSender(draft.From)
	if err != nil {
		return resolvedSendIdentity{}, err
	}
	accountID, err := accountIDForDraft(draft.AccountRef)
	if err != nil {
		return resolvedSendIdentity{}, err
	}
	if send.AccountBindings == nil {
		if accountID != "" {
			return resolvedSendIdentity{}, accountBindingMissingError(sender, accountID)
		}
		return resolvedSendIdentity{Sender: sender, Credential: sender}, nil
	}
	document, err := send.AccountBindings.LoadAccountBindings(ctx)
	if err != nil {
		return resolvedSendIdentity{}, err
	}
	binding, found, err := ResolveAccountBinding(document, sender, accountID)
	if err != nil {
		return resolvedSendIdentity{}, err
	}
	if !found {
		if accountID != "" {
			return resolvedSendIdentity{}, accountBindingMissingError(sender, accountID)
		}
		return resolvedSendIdentity{Sender: sender, Credential: sender}, nil
	}
	return resolvedSendIdentity{Sender: sender, Credential: binding.CredentialAccount, Binding: &binding}, nil
}

func accountIDForDraft(accountRef string) (string, error) {
	accountRef = strings.TrimSpace(accountRef)
	if accountRef == "" {
		return "", nil
	}
	ref, err := mailref.DecodeAccount(accountRef)
	if err != nil {
		return "", &OperationError{
			Code:    "account_reference_invalid",
			Message: fmt.Sprintf("account ref %q cannot be decoded: %v", accountRef, err),
		}
	}
	return ref.AccountID, nil
}

func accountBindingMissingError(sender, accountID string) error {
	message := "sender " + sender + " has no configured account binding"
	if accountID != "" {
		message = fmt.Sprintf("sender %s is not bound to account %s", sender, accountID)
	}
	return &OperationError{Code: "account_binding_missing", Message: message + "; run 'mailcli send setup --from " + sender + " --account <account-ref>'"}
}

func (s *Service) resolveSendIdentity(ctx context.Context, draft Draft) (resolvedSendIdentity, error) {
	identity, err := resolveTransportIdentity(ctx, s.send, draft)
	if err != nil {
		return resolvedSendIdentity{}, err
	}
	if identity.Binding == nil || s.gateway == nil {
		return identity, nil
	}
	if err := s.validateBindingCatalog(ctx, draft.AccountRef, *identity.Binding, identity.Sender); err != nil {
		return resolvedSendIdentity{}, err
	}
	return identity, nil
}

func (s *Service) validateBindingCatalog(
	ctx context.Context,
	accountRef string,
	binding AccountBinding,
	sender string,
) error {
	accountID, err := accountIDForDraft(accountRef)
	if err != nil {
		return err
	}
	if accountID == "" {
		accountID = binding.AccountID
	}
	var accounts []Account
	if reader, ok := s.gateway.(BindingValidationCatalogReader); ok {
		catalog, err := reader.ListBindingValidationCatalog(ctx)
		if err != nil {
			return &OperationError{
				Code:    "account_catalog_incomplete",
				Message: fmt.Sprintf("cannot validate account binding %s before send: %v", binding.AccountID, err),
			}
		}
		accounts = catalog.Accounts
	} else {
		accounts, err = s.ListAccounts(ctx)
		if err != nil {
			return &OperationError{
				Code:    "account_catalog_incomplete",
				Message: fmt.Sprintf("cannot validate account binding %s before send: %v", binding.AccountID, err),
			}
		}
	}
	for _, account := range accounts {
		ref, decodeErr := mailref.DecodeAccount(account.Ref)
		if decodeErr != nil || !strings.EqualFold(ref.AccountID, accountID) {
			continue
		}
		if account.State == "disabled" {
			return &OperationError{Code: "account_binding_stale", Message: fmt.Sprintf("account binding %s refers to a disabled account", binding.AccountID)}
		}
		if account.State == "degraded" {
			return &OperationError{Code: "account_binding_account_degraded", Message: fmt.Sprintf("account binding %s refers to a degraded account: %s", binding.AccountID, account.DegradedReason)}
		}
		if !accountContainsAddress(account, sender) {
			return &OperationError{Code: "account_binding_stale", Message: fmt.Sprintf("sender %s is no longer permitted by account binding %s", sender, binding.AccountID)}
		}
		return nil
	}
	return &OperationError{Code: "account_binding_stale", Message: fmt.Sprintf("account binding %s refers to an account that is no longer enabled in Mail.app", binding.AccountID)}
}

func accountContainsAddress(account Account, address string) bool {
	sender, err := stdmail.ParseAddress(address)
	if err != nil {
		return false
	}
	for _, group := range [][]string{
		account.EmailAddresses, account.DiscoveredSenderIdentities, account.ConfiguredSenderAliases,
	} {
		for _, candidate := range group {
			parsed, err := stdmail.ParseAddress(candidate)
			if err == nil && strings.EqualFold(parsed.Address, sender.Address) {
				return true
			}
		}
	}
	return false
}
