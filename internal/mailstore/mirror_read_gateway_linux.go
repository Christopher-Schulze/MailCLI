//go:build cgo

package mailstore

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"slices"
	"sync"

	"mailcli/internal/accounts"
	"mailcli/internal/mail"
	"mailcli/internal/mailref"
	"mailcli/internal/statepaths"
	"mailcli/internal/transport"
	"mailcli/internal/transport/imapclient"
)

var errOfflineSource = &mail.OperationError{Code: "offline_source_unavailable", Message: "the requested source is unavailable in the local Linux mirror"}

type LinuxReadGateway struct {
	readSearchDocument func(context.Context, *LinuxMirror, mirrorSearchSource, int64) (mirrorSearchDocument, int64, error)
	// searchPrefixBytes bounds the source prefix one search reads; a larger
	// source with a changed file stamp is hashed completely first.
	searchPrefixBytes int64
	loadMu            sync.Mutex
	loaded            bool
	paths             statepaths.Paths
	profiles          accounts.Catalog
	store             *LinuxMirror
	identity          LinuxMirrorIdentity
	loadError         error
	client            *imapclient.Client
	configure         func(context.Context, statepaths.Paths, accounts.Account) (transport.ImapConfig, error)

	// searchHitLimit and searchStaleLimit bound the FTS hits and the stale
	// memberships of the hit-driven start of a search; zero keeps the date
	// walk.
	searchHitLimit, searchStaleLimit int
	// searchLongLimit and searchShortLimit bound the documents of a query's
	// longer terms and the occurrences of a short one that narrow a search
	// from its first row.
	searchLongLimit, searchShortLimit int
	// searchNewestMessages and searchNewestBytes bound the newest messages a
	// search for very frequent terms reads before their index hits; zero
	// starts with the hits. searchShortSharedLimit bounds the occurrences of
	// all short terms read after those messages.
	searchNewestMessages, searchNewestBytes, searchShortSharedLimit int

	// catalog shares the decoded account catalog between the gateway's load
	// and its profile verifications.
	catalog accounts.CatalogSnapshot

	effectStoreMu sync.Mutex
	effectStore   *LinuxMirror

	// beforeListRows, when set by a test, runs between a list page's scope
	// selection and its row query.
	beforeListRows func()
}

// NewLinuxReadGateway opens no account files, SQLite handles or credentials.
// One invocation owns the gateway and closes it after all its readers exit.
func NewLinuxReadGateway(configure func(context.Context, statepaths.Paths, accounts.Account) (transport.ImapConfig, error)) *LinuxReadGateway {
	return &LinuxReadGateway{configure: configure, readSearchDocument: readMirrorSearchDocument, searchPrefixBytes: maximumRFCSourceBytes,
		searchHitLimit: mirrorSearchHitLimit, searchStaleLimit: mirrorSearchStaleLimit,
		searchLongLimit: mirrorSearchHitLimit, searchShortLimit: mirrorSearchShortInstanceLimit,
		searchNewestMessages: mirrorSearchNewestMessages, searchNewestBytes: mirrorSearchNewestBytes,
		searchShortSharedLimit: mirrorSearchShortSharedLimit}
}

func (gateway *LinuxReadGateway) Close() error {
	var clientErr error
	if gateway.client != nil {
		clientErr = gateway.client.Close()
	}
	return errors.Join(clientErr, gateway.effectStore.Close(), gateway.store.Close())
}

func (gateway *LinuxReadGateway) load(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	gateway.loadMu.Lock()
	defer gateway.loadMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if !gateway.loaded {
		gateway.loadError = gateway.open(ctx)
		gateway.loaded = gateway.loadError == nil || ctx.Err() == nil &&
			!errors.Is(gateway.loadError, context.Canceled) && !errors.Is(gateway.loadError, context.DeadlineExceeded)
	}
	return gateway.loadError
}

func (gateway *LinuxReadGateway) open(ctx context.Context) (resultErr error) {
	paths, err := statepaths.Default()
	if err != nil {
		return operationErrorWithCause("account_configuration_failed", "resolve private Linux mail paths", err)
	}
	profiles, err := accounts.NewStore(paths).LoadShared(ctx, &gateway.catalog)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return operationErrorWithCause("account_configuration_failed", "read the Linux account catalog", err)
	}
	store, err := OpenLinuxMirrorForCommand(ctx, paths, false)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if errors.Is(err, statepaths.ErrRestoreMarker) {
			return err
		}
		return operationErrorWithCause(CodeLinuxMirrorStore, "open the private Linux mail mirror", err)
	}
	defer func() {
		if resultErr != nil {
			resultErr = errors.Join(resultErr, store.Close())
		}
	}()
	identity, err := linuxReferenceIdentity(ctx, paths, store, profiles.StoreID)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if store == nil || errors.Is(err, statepaths.ErrRestoreMarker) {
			return err
		}
		return operationErrorWithCause(CodeLinuxMirrorStore, "the Linux accounts and mail mirror do not share a store identity", err)
	}
	client, err := imapclient.NewWithOptions(imapclient.ClientOptions{MutationLockDir: filepath.Join(paths.State, "imap-locks")})
	if err != nil {
		return err
	}
	gateway.paths, gateway.profiles, gateway.store, gateway.identity, gateway.client = paths, profiles, store, identity, client
	return nil
}

func (gateway *LinuxReadGateway) ListAccounts(ctx context.Context) ([]mail.Account, error) {
	listing, err := gateway.ListAccountCatalog(ctx)
	return listing.Accounts, err
}

func (gateway *LinuxReadGateway) ListAccountCatalog(ctx context.Context) (mail.AccountCatalog, error) {
	if err := gateway.load(ctx); err != nil {
		return mail.AccountCatalog{}, err
	}
	return mail.LinuxAccountCatalog(gateway.profiles)
}

type mirrorReadTarget struct {
	ref         string
	profile     accounts.Account
	mailbox     LinuxMirrorMailbox
	wire        string
	path        []string
	validity    uint32
	uid         uint32
	server      bool
	member      LinuxMirrorMembership
	memberKnown bool
}

func (gateway *LinuxReadGateway) readTarget(ctx context.Context, value string) (mirrorReadTarget, error) {
	if mailref.IsServerRef(value) {
		return gateway.serverTarget(ctx, value)
	}
	ref, err := mailref.DecodeMessage(value)
	if err != nil || !mailref.ValidUUID(ref.AccountID) {
		return mirrorReadTarget{}, mirrorInvalidReference("supply a valid Linux message reference")
	}
	if !ref.IsStoreBound() || ref.ExpectedIMAPUIDValidity == 0 || !mailref.ValidUUID(ref.ExpectedStoreUUID) {
		return mirrorReadTarget{}, mirrorStaleReference()
	}
	if err := gateway.load(ctx); err != nil {
		return mirrorReadTarget{}, err
	}
	if gateway.store == nil || ref.ExpectedStoreUUID != gateway.identity.StoreID ||
		ref.LibraryID != mailref.LinuxReferenceLibraryPrefix+gateway.identity.ReferenceEpoch {
		return mirrorReadTarget{}, mirrorStaleReference()
	}
	profile, err := gateway.profiles.Find(ref.AccountID)
	if err != nil {
		return mirrorReadTarget{}, mirrorStaleReference()
	}
	box, err := scanMirrorMailbox(gateway.store.database.QueryRowContext(ctx, `SELECT `+mirrorMailboxColumns+`
FROM mirror_mailboxes WHERE account_id = ? AND id = ? AND catalog_state = 'listed' AND selectable = 1`, ref.AccountID, ref.ExpectedStoreMailboxID))
	if errors.Is(err, sql.ErrNoRows) {
		return mirrorReadTarget{}, mirrorStaleReference()
	}
	if err != nil {
		return mirrorReadTarget{}, classifyMirrorError(err)
	}
	if box.UIDValidity != ref.ExpectedIMAPUIDValidity || !slices.Equal(mirrorReadPath(box), ref.MailboxPath) {
		return mirrorReadTarget{}, mirrorStaleReference()
	}
	key := LinuxMirrorMessageKey{AccountID: ref.AccountID, MailboxID: box.ID, UIDValidity: box.UIDValidity, UID: ref.ExpectedIMAPUID}
	member, err := gateway.store.Membership(ctx, key)
	if errors.Is(err, ErrLinuxMirrorNotFound) {
		return mirrorReadTarget{}, mirrorStaleReference()
	}
	if err != nil {
		return mirrorReadTarget{}, err
	}
	if ref.ExpectedMessageID != "" && ref.ExpectedMessageID != member.Header.MessageID {
		return mirrorReadTarget{}, mirrorStaleReference()
	}
	return mirrorReadTarget{ref: value, profile: profile, mailbox: box, wire: box.ServerName, path: ref.MailboxPath,
		validity: ref.ExpectedIMAPUIDValidity, uid: ref.ExpectedIMAPUID, member: member, memberKnown: true}, nil
}

func (gateway *LinuxReadGateway) serverTarget(ctx context.Context, value string) (mirrorReadTarget, error) {
	ref, err := mailref.DecodeServer(value)
	if err != nil {
		return mirrorReadTarget{}, mirrorInvalidReference("supply a valid Linux server reference")
	}
	if ref.Scope == nil {
		return mirrorReadTarget{}, mirrorStaleReference()
	}
	if err := gateway.load(ctx); err != nil {
		return mirrorReadTarget{}, err
	}
	profile, err := gateway.profiles.Find(ref.AccountID)
	if err != nil || ref.Scope.StoreUUID != gateway.identity.StoreID || ref.Scope.ReferenceEpoch != gateway.identity.ReferenceEpoch ||
		ref.Scope.Endpoint != mirrorReceivingScope(profile.IMAP) {
		return mirrorReadTarget{}, mirrorStaleReference()
	}
	target := mirrorReadTarget{ref: value, profile: profile, wire: ref.Scope.MailboxName, path: ref.MailboxPath,
		validity: ref.UIDValidity, uid: ref.UID, server: true}
	if gateway.store == nil {
		return target, nil
	}
	scope, _, err := readMirrorCatalogScope(ctx, gateway.store.database, ref.AccountID)
	if err != nil || !bytes.Equal(scope, ref.Scope.Endpoint[:]) {
		return target, err
	}
	box, err := gateway.store.Mailbox(ctx, ref.AccountID, ref.Scope.MailboxName)
	if errors.Is(err, ErrLinuxMirrorNotFound) {
		return target, nil
	}
	if err != nil {
		return target, err
	}
	if box.UIDValidity != ref.UIDValidity {
		var retired bool
		err := gateway.store.database.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM mirror_mailbox_generations
WHERE account_id = ? AND mailbox_id = ? AND uid_validity = ?)`, ref.AccountID, box.ID, ref.UIDValidity).Scan(&retired)
		if retired {
			return target, mirrorStaleReference()
		}
		return target, classifyMirrorError(err)
	}
	if !slices.Equal(target.path, mirrorReadPath(box)) {
		return target, mirrorStaleReference()
	}
	key := LinuxMirrorMessageKey{AccountID: ref.AccountID, MailboxID: box.ID, UIDValidity: ref.UIDValidity, UID: ref.UID}
	member, err := gateway.store.Membership(ctx, key)
	if errors.Is(err, ErrLinuxMirrorNotFound) {
		var retired bool
		err := gateway.store.database.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM mirror_memberships
WHERE account_id = ? AND mailbox_id = ? AND uid_validity = ? AND uid = ?)`, ref.AccountID, box.ID, ref.UIDValidity, ref.UID).Scan(&retired)
		if retired {
			return target, mirrorStaleReference()
		}
		return target, classifyMirrorError(err)
	}
	if err == nil {
		target.mailbox, target.member, target.memberKnown = box, member, true
	}
	return target, err
}

// SentCopyRef names one message of the listed Sent mailbox with the bound
// server ref that NewAccountMessages issues for it, so the read commands accept
// it before the next synchronization.
func (gateway *LinuxReadGateway) SentCopyRef(ctx context.Context, accountID string, mailbox transport.MailboxInfo,
	uidValidity, uid uint32) (string, error) {
	if err := gateway.load(ctx); err != nil {
		return "", err
	}
	profile, err := gateway.profiles.Find(accountID)
	if err != nil {
		return "", err
	}
	return mailref.EncodeServer(mailref.Server{
		AccountID:   accountID,
		MailboxPath: mirrorRefPath(mirrorCatalogEntry{ServerName: mailbox.WireName, DisplayPath: mailbox.DisplayPath}),
		UIDValidity: uidValidity, UID: uid,
		Scope: &mailref.ServerScope{
			StoreUUID: gateway.identity.StoreID, ReferenceEpoch: gateway.identity.ReferenceEpoch,
			MailboxName: mailbox.WireName, Endpoint: mirrorReceivingScope(profile.IMAP),
		},
	})
}

func (gateway *LinuxReadGateway) remoteReadConfig(ctx context.Context, target mirrorReadTarget) (transport.ImapConfig, error) {
	if mail.OfflineRead(ctx) {
		return transport.ImapConfig{}, errOfflineSource
	}
	if !target.profile.Enabled || target.profile.IMAP == nil {
		return transport.ImapConfig{}, operationError("account_imap_unavailable", "the account has no enabled IMAP endpoint")
	}
	if !target.server {
		stored, _, err := readMirrorCatalogScope(ctx, gateway.store.database, target.profile.ID)
		if err != nil {
			return transport.ImapConfig{}, err
		}
		scope := mirrorReceivingScope(target.profile.IMAP)
		if !bytes.Equal(stored, scope[:]) {
			return transport.ImapConfig{}, errMirrorReceivingScope
		}
	}
	if err := verifyMirrorProfile(ctx, gateway.paths, &gateway.catalog, target.profile); err != nil {
		return transport.ImapConfig{}, mirrorProfileError(err)
	}
	return gateway.configure(ctx, gateway.paths, target.profile)
}

func (gateway *LinuxReadGateway) localRef(box LinuxMirrorMailbox, member LinuxMirrorMembership) (string, error) {
	return mailref.EncodeMessage(mailref.Message{
		AccountID: box.AccountID, MailboxPath: mirrorReadPath(box), LibraryID: mailref.LinuxReferenceLibraryPrefix + gateway.identity.ReferenceEpoch,
		ExpectedStoreUUID: gateway.identity.StoreID, ExpectedStoreMailboxID: box.ID, ExpectedIMAPUID: member.Key.UID,
		ExpectedIMAPUIDValidity: box.UIDValidity, ExpectedMessageID: member.Header.MessageID,
	})
}

func mirrorReadPath(box LinuxMirrorMailbox) []string {
	if len(box.DisplayPath) == 0 {
		return []string{box.ServerName}
	}
	return box.DisplayPath
}

func mirrorInvalidReference(message string) error {
	return &mail.ValidationError{Code: "invalid_reference", Message: message}
}

func mirrorStaleReference() error {
	return operationError("stale_reference", "the reference no longer identifies a message in this Linux store and mailbox generation")
}
