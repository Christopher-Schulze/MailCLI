//go:build cgo && (sqlite_fts5 || fts5)

package cli

import (
	"context"
	"errors"
	stdmail "net/mail"
	"slices"
	"strings"

	"mailcli/internal/accounts"
	"mailcli/internal/credentials"
	"mailcli/internal/mail"
	"mailcli/internal/mailoauth"
	"mailcli/internal/mailref"
	"mailcli/internal/statepaths"
	"mailcli/internal/transport"
	"mailcli/internal/transport/imapclient"
	"mailcli/internal/transport/smtpclient"
)

// NewLinuxSendTransport wires one invocation's SMTP and IMAP clients.
func NewLinuxSendTransport() (mail.SendTransport, func() error) {
	paths, err := statepaths.Default()
	var client *imapclient.Client
	if err == nil {
		client, err = newLinuxMirrorClient(paths)
	}
	if err != nil {
		client = imapclient.NewWithMutationLockSetupError(err)
	}
	setupError := err
	return mail.SendTransport{
		Submitter: smtpclient.New(),
		Mirror:    client,
		Imap:      client,
		ResolveProfile: func(ctx context.Context, draft mail.Draft, previous *mail.SendRecoveryIdentity) (mail.ProfileSendRoute, error) {
			if setupError != nil {
				return mail.ProfileSendRoute{}, linuxAccountFailure(setupError)
			}
			return resolveLinuxSendProfile(ctx, paths, client, draft, previous)
		},
	}, client.Close
}

func resolveLinuxSendProfile(ctx context.Context, paths statepaths.Paths, client *imapclient.Client,
	draft mail.Draft, previous *mail.SendRecoveryIdentity) (_ mail.ProfileSendRoute, resultErr error) {
	access, ok := ctx.Value(linuxReadAccessKey{}).(*linuxReadAccess)
	if !ok || mail.OfflineRead(ctx) {
		return mail.ProfileSendRoute{}, &mail.ValidationError{Message: "Linux submission and Sent recovery require online access"}
	}
	sender, err := stdmail.ParseAddress(strings.TrimSpace(draft.From))
	if err != nil || sender.Address == "" {
		return mail.ProfileSendRoute{}, &mail.ValidationError{Message: "the draft needs a valid From address"}
	}
	catalog, err := accounts.NewStore(paths).Load(ctx)
	if err != nil {
		return mail.ProfileSendRoute{}, linuxAccountFailure(err)
	}
	var accountID string
	if draft.AccountRef != "" {
		ref, err := mailref.DecodeAccount(draft.AccountRef)
		if err != nil {
			return mail.ProfileSendRoute{}, &mail.ValidationError{Code: "account_reference_invalid", Message: "the reviewed sender has an invalid account ref"}
		}
		accountID = ref.AccountID
	}
	if previous != nil {
		if previous.StoreUUID != catalog.StoreID || (accountID != "" && accountID != previous.AccountID) {
			return mail.ProfileSendRoute{}, linuxUnverifiableSend(draft.Ref)
		}
		accountID = previous.AccountID
	}
	if accountID != "" {
		profile, err := catalog.Find(accountID)
		if err == nil && !profile.Enabled {
			return mail.ProfileSendRoute{}, &mail.OperationError{Code: "account_disabled", DraftRef: draft.Ref, Message: "the reviewed sender's Linux account is disabled"}
		}
	}
	var profile accounts.Account
	if previous == nil {
		profile, err = catalog.ResolveSender(mail.MailboxAddrSpec(sender.Address), accountID)
		if errors.Is(err, accounts.ErrAmbiguousSender) {
			return mail.ProfileSendRoute{}, &mail.OperationError{Code: "account_binding_ambiguous", DraftRef: draft.Ref, Message: "multiple Linux profiles own the sender; specify the account in the draft and review the new revision"}
		}
		if err != nil {
			return mail.ProfileSendRoute{}, &mail.OperationError{Code: "account_binding_missing", DraftRef: draft.Ref, Message: "configure SMTP for the reviewed From address or select its Linux account"}
		}
	} else {
		profile, err = catalog.Find(accountID)
		if err != nil || !slices.ContainsFunc(profile.SenderAliases, func(alias string) bool {
			return strings.EqualFold(alias, mail.MailboxAddrSpec(sender.Address))
		}) {
			return mail.ProfileSendRoute{}, linuxUnverifiableSend(draft.Ref)
		}
	}
	if profile.IMAP == nil {
		return mail.ProfileSendRoute{}, &mail.OperationError{Code: "account_imap_unavailable", DraftRef: draft.Ref, Message: "the reviewed sender needs IMAP access to its Sent mailbox"}
	}
	if err := paths.RequireRestoredAccount(ctx, profile.ID, profile.CreatedRestoreEpoch); err != nil {
		return mail.ProfileSendRoute{}, err
	}
	identity := mail.SendRecoveryIdentity{AccountID: profile.ID, StoreUUID: catalog.StoreID,
		Host: profile.IMAP.Host, Port: profile.IMAP.Port, Username: profile.IMAP.Username,
		TLSMode: string(profile.IMAP.TLSMode), AuthMethod: string(profile.IMAP.AuthMethod)}
	if previous != nil {
		identity.SentMailbox, identity.SentUIDValidity = previous.SentMailbox, previous.SentUIDValidity
		if identity != *previous {
			return mail.ProfileSendRoute{}, linuxUnverifiableSend(draft.Ref)
		}
	}
	verify := func(ctx context.Context) error {
		if err := paths.RequireRestoredAccount(ctx, profile.ID, profile.CreatedRestoreEpoch); err != nil {
			return err
		}
		current, err := accounts.NewStore(paths).Load(ctx)
		if err != nil {
			return linuxAccountFailure(err)
		}
		currentProfile, err := current.Find(profile.ID)
		if err != nil || current.StoreID != catalog.StoreID || !currentProfile.Enabled || currentProfile.Revision != profile.Revision {
			return &mail.OperationError{Code: "account_binding_changed", DraftRef: draft.Ref, Message: "the Linux profile changed while preparing the reviewed operation"}
		}
		return nil
	}
	if err := verify(ctx); err != nil {
		return mail.ProfileSendRoute{}, err
	}
	if access.unlock != -1 && (profile.CredentialBackend != accounts.CredentialVault || profile.Vault == nil || profile.Vault.Mode != accounts.VaultService) {
		return mail.ProfileSendRoute{}, &mail.ValidationError{Message: "--unlock-fd requires a service vault account", Flag: "--unlock-fd"}
	}
	backend, err := openLinuxCredentialBackend(ctx, paths, profile, access.unlock, access.interactive, false)
	if err != nil {
		return mail.ProfileSendRoute{}, linuxAccountFailure(err)
	}
	defer func() { resultErr = errors.Join(resultErr, closeLinuxCredentialBackend(backend)) }()
	imap, err := linuxMirrorIMAPConfig(ctx, paths, profile, backend, access.interactive)
	if err != nil {
		return mail.ProfileSendRoute{}, err
	}
	sentMailbox, err := linuxSentMailbox(ctx, client, imap, profile.MailboxPolicy.Roles.Sent)
	if err != nil {
		return mail.ProfileSendRoute{}, err
	}
	mailbox := sentMailbox.WireName
	status, err := client.CheckStatus(ctx, imap, mailbox)
	if err != nil {
		return mail.ProfileSendRoute{}, err
	}
	if status.UIDValidity == 0 || previous != nil && (previous.SentUIDValidity != status.UIDValidity || previous.SentMailbox != mailbox) {
		return mail.ProfileSendRoute{}, linuxUnverifiableSend(draft.Ref)
	}
	identity.SentMailbox, identity.SentUIDValidity = mailbox, status.UIDValidity
	imap.SentMailbox, imap.SentUIDValidity = mailbox, status.UIDValidity
	route := mail.ProfileSendRoute{Sent: imap, SentMailbox: sentMailbox, Recovery: identity, Verify: verify}
	route.LockAccount = func(ctx context.Context, effect func() error) error {
		return paths.WithAccountOwner(ctx, profile.ID, func() error {
			if err := verify(ctx); err != nil {
				return err
			}
			return effect()
		})
	}
	if previous == nil {
		route.Submit, err = linuxSubmissionConfig(ctx, paths, profile, backend, access.interactive)
	}
	return route, err
}

func linuxUnverifiableSend(ref string) error {
	return &mail.OperationError{Code: "send_identity_unverifiable", DraftRef: ref,
		Message: "the receiving profile or Sent mailbox differs from the retained attempt; inspect Sent manually before taking further action"}
}

func linuxSentMailbox(ctx context.Context, client *imapclient.Client, config transport.ImapConfig, override string) (transport.MailboxInfo, error) {
	boxes, err := client.ListMirrorMailboxes(ctx, config)
	if err != nil {
		return transport.MailboxInfo{}, err
	}
	if override == "" {
		return transport.ResolveSentMailboxInfo(boxes)
	}
	var selected transport.MailboxInfo
	for _, box := range boxes {
		if override != box.WireName && override != box.DisplayName && override != strings.Join(box.DisplayPath, box.Delimiter) {
			continue
		}
		if slices.ContainsFunc(box.Flags, func(flag string) bool {
			return strings.EqualFold(flag, `\Noselect`) || strings.EqualFold(flag, `\NonExistent`)
		}) {
			continue
		}
		if selected.WireName != "" {
			return transport.MailboxInfo{}, &transport.TransportError{Code: transport.CodeIMAPAmbiguousMailbox, Message: "the configured Sent role matches several selectable mailboxes"}
		}
		selected = box
	}
	if selected.WireName == "" {
		return transport.MailboxInfo{}, &transport.TransportError{Code: transport.CodeIMAPSentMailboxNotFound, Message: "the configured Sent mailbox is unavailable"}
	}
	return selected, nil
}

func linuxSubmissionConfig(ctx context.Context, paths statepaths.Paths, profile accounts.Account, backend credentials.Store,
	interactive bool) (transport.SubmitConfig, error) {
	endpoint := profile.SMTP
	config := transport.SubmitConfig{Host: endpoint.Host, Port: endpoint.Port, Username: endpoint.Username, ImplicitTLS: endpoint.TLSMode == accounts.TLSImplicit}
	if endpoint.AuthMethod == accounts.AuthOAuth {
		for _, name := range []mailoauth.ProviderName{mailoauth.Google, mailoauth.Microsoft} {
			if !mailoauth.MailEndpoint(name, endpoint, true) {
				continue
			}
			provider, err := newLinuxOAuthProvider(ctx, paths, name, false, true)
			if err != nil {
				return transport.SubmitConfig{}, linuxAccountFailure(err)
			}
			access, err := credentials.RefreshOAuth(ctx, paths, backend, profile, credentials.SMTP, provider, interactive)
			if err != nil {
				return transport.SubmitConfig{}, linuxAccountFailure(err)
			}
			config.AccessToken = access.Token
			config.OAuthRenewer = newLinuxOAuthRenewer(paths, profile, credentials.SMTP, provider, backend)
			return config, nil
		}
		return transport.SubmitConfig{}, &commandError{code: mailoauth.CodeInvalidBinding, message: "the SMTP endpoint does not accept the configured OAuth grant"}
	}
	record, err := credentials.Resolve(ctx, backend, profile, credentials.SMTP, false, interactive)
	if err != nil {
		return transport.SubmitConfig{}, linuxAccountFailure(err)
	}
	if endpoint.AuthMethod != accounts.AuthPassword || record.Value.Password == "" {
		return transport.SubmitConfig{}, &mail.OperationError{Code: "smtp_credentials_missing", Message: "the Linux SMTP profile needs an authorized submission credential"}
	}
	config.Password = record.Value.Password
	return config, nil
}
