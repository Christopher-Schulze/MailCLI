package credentials

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"time"

	"github.com/godbus/dbus/v5"

	"mailcli/internal/privatefile"
	"mailcli/internal/statepaths"
)

const (
	secretItemInterface       = "org.freedesktop.Secret.Item"
	secretCollectionInterface = "org.freedesktop.Secret.Collection"
	secretPromptInterface     = "org.freedesktop.Secret.Prompt"
)

var (
	ErrPromptDismissed     = errors.New("credential unlock was dismissed")
	ErrCredentialUncertain = errors.New("credential update requires observation before another write")
	ErrKeyringUnavailable  = errors.New("secret service has no default keyring")
)

// SecretService reads through one connection and one encrypted session that
// it opens on the first read and keeps until Close or a failed read, so the
// credential reads of one command share a socket, authentication and key
// exchange. Writes and deletes keep a dedicated connection each: a write that
// fails on a reused connection cannot be retried safely.
type SecretService struct {
	lockRoot string

	readMu       sync.Mutex
	readBus      *localBus
	readSession  *secretSession
	readConnects int
	readSessions int
}

var _ Store = (*SecretService)(nil)

func NewSecretService(paths statepaths.Paths) *SecretService {
	return &SecretService{lockRoot: filepath.Join(paths.Data, "credential-locks")}
}

func (*SecretService) Probe(ctx context.Context) error {
	bus, err := connectLocalBus(ctx)
	if err != nil {
		return err
	}
	return bus.conn.Close()
}

// InspectSecretServiceCollection checks the default collection without reading
// an item or displaying an unlock prompt.
func InspectSecretServiceCollection(ctx context.Context) (resultErr error) {
	ctx, cancel := context.WithTimeout(ctx, desktopProbeTimeout)
	defer cancel()
	bus, err := connectLocalBus(ctx)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, bus.conn.Close()) }()
	_, err = bus.defaultCollection(ctx, false)
	if ownerErr := bus.verifyOwner(ctx); ownerErr != nil {
		return ownerErr
	}
	return err
}

func (s *SecretService) Read(ctx context.Context, slot Slot, interactive bool) (Record, error) {
	if len(slot.endpoints) == 0 {
		return Record{}, ErrBinding
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	s.readMu.Lock()
	defer s.readMu.Unlock()
	record, err := s.readShared(ctx, slot, interactive)
	if err == nil || ctx.Err() != nil || !errors.Is(err, ErrServiceConnection) {
		return record, err
	}
	// A reused connection may have been dropped by a restarted service, and
	// gnome-keyring can fail a call on a fresh connection that it has not yet
	// registered as a client: reconnect once. A read changes nothing, so the
	// retry is safe, and it never reaches a slot lock.
	retried, retryErr := s.readShared(ctx, slot, interactive)
	if retryErr == nil {
		return retried, nil
	}
	return Record{}, retriedResult(err, retryErr, false)
}

// retriedResult chooses the reported error of an operation retried once
// after a connection failure. A retry that reached its slot lock may have
// written, and one that failed for another reason knows more than the first
// attempt: either reports its own error. A retry that failed to connect again
// reports the first attempt's error.
func retriedResult(first, retry error, retryLocked bool) error {
	if retry == nil {
		return nil
	}
	if retryLocked || !errors.Is(retry, ErrServiceConnection) {
		return retry
	}
	return first
}

// readShared reads through the shared connection and session, opening them
// when absent. Any failure drops both, so the next read starts fresh.
func (s *SecretService) readShared(ctx context.Context, slot Slot, interactive bool) (record Record, resultErr error) {
	defer func() {
		if resultErr != nil {
			record = Record{}
			resultErr = errors.Join(resultErr, s.dropRead())
		}
	}()
	if s.readBus == nil {
		bus, err := dialLocalBus(ctx, context.WithoutCancel(ctx))
		if err != nil {
			return Record{}, err
		}
		s.readBus = bus
		s.readConnects++
	}
	item, err := s.readBus.findItem(ctx, slot, interactive)
	if err != nil {
		return Record{}, err
	}
	if s.readSession == nil {
		session, err := s.readBus.openSecretSession(ctx)
		if err != nil {
			return Record{}, err
		}
		s.readSession = session
		s.readSessions++
	}
	return s.readBus.readItem(ctx, s.readSession, slot, item)
}

// Close ends the shared read connection and its encrypted session.
func (s *SecretService) Close() error {
	s.readMu.Lock()
	defer s.readMu.Unlock()
	return s.dropRead()
}

func (s *SecretService) dropRead() error {
	if s.readBus == nil {
		return nil
	}
	var err error
	if s.readSession != nil {
		err = s.readSession.close()
	}
	err = errors.Join(err, s.readBus.conn.Close())
	s.readBus, s.readSession = nil, nil
	return err
}

func (s *SecretService) Replace(ctx context.Context, slot Slot, expectedRevision uint64, value Value, interactive bool) (Record, error) {
	if expectedRevision >= maxRevision {
		return Record{}, ErrConflict
	}
	next := Record{Revision: expectedRevision + 1, Value: value}
	payload, err := encode(slot, next)
	if err != nil {
		return Record{}, err
	}
	defer clear(payload)
	err = s.change(ctx, slot, expectedRevision, payload, interactive)
	if err != nil {
		return Record{}, err
	}
	return next, nil
}

func (s *SecretService) Delete(ctx context.Context, slot Slot, expectedRevision uint64, interactive bool) error {
	if len(slot.endpoints) == 0 || expectedRevision == 0 {
		return ErrBinding
	}
	return s.change(ctx, slot, expectedRevision, nil, interactive)
}

func (s *SecretService) change(ctx context.Context, slot Slot, expectedRevision uint64, payload []byte, interactive bool) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	locked, err := s.changeOnce(ctx, slot, expectedRevision, payload, interactive)
	if err == nil || locked || ctx.Err() != nil || !errors.Is(err, ErrServiceConnection) {
		return err
	}
	// gnome-keyring can fail the first call of a fresh connection that it has
	// not yet registered as a client. A failure before the slot lock changed
	// nothing, so the change starts once more on a new connection; once the
	// lock is taken nothing is repeated.
	retryLocked, retryErr := s.changeOnce(ctx, slot, expectedRevision, payload, interactive)
	return retriedResult(err, retryErr, retryLocked)
}

// changeOnce runs one change on its own connection. locked reports that the
// change reached its slot lock, so it may have written.
func (s *SecretService) changeOnce(ctx context.Context, slot Slot, expectedRevision uint64, payload []byte, interactive bool) (locked bool, resultErr error) {
	bus, err := connectLocalBus(ctx)
	if err != nil {
		return false, err
	}
	defer func() { resultErr = errors.Join(resultErr, bus.conn.Close()) }()

	// Ask for interactive unlock before taking the cross-process slot lock.
	var collection dbus.ObjectPath
	if expectedRevision == 0 {
		collection, err = bus.defaultCollection(ctx, interactive)
	} else {
		_, err = bus.findItem(ctx, slot, interactive)
	}
	if err != nil {
		return false, err
	}
	lockName := slot.accountID + "-" + slot.id
	return true, privatefile.WithLock(ctx, s.lockRoot, lockName, func() error {
		return bus.changeLocked(ctx, slot, collection, expectedRevision, payload)
	})
}

func (bus *localBus) changeLocked(ctx context.Context, slot Slot, collection dbus.ObjectPath, expectedRevision uint64, payload []byte) error {
	item, err := bus.findItem(ctx, slot, false)
	if expectedRevision == 0 {
		if !errors.Is(err, ErrNotFound) {
			if err != nil {
				return err
			}
			return ErrConflict
		}
		return bus.writeItem(ctx, slot, collection, "", payload)
	}
	if err != nil {
		return err
	}
	session, err := bus.openSecretSession(ctx)
	if err != nil {
		return err
	}
	current, err := bus.readItem(ctx, session, slot, item)
	if err = errors.Join(err, session.close()); err != nil {
		return err
	}
	if current.Revision != expectedRevision {
		return ErrConflict
	}
	if payload == nil {
		return bus.deleteItem(ctx, item)
	}
	return bus.writeItem(ctx, slot, "", item, payload)
}

func (slot Slot) attributes() map[string]string {
	return map[string]string{
		"application": "mailcli",
		"purpose":     "mail-transport",
		"account_id":  slot.accountID,
		"slot_id":     slot.id,
	}
}

func (bus *localBus) findItem(ctx context.Context, slot Slot, interactive bool) (dbus.ObjectPath, error) {
	var unlocked, locked []dbus.ObjectPath
	err := bus.conn.Object(bus.owner, servicePath).CallWithContext(ctx,
		secretServiceInterface+".SearchItems", 0, slot.attributes()).Store(&unlocked, &locked)
	if err != nil {
		return "", bus.operationError(ctx, err)
	}
	switch len(unlocked) + len(locked) {
	case 0:
		return "", ErrNotFound
	case 1:
	default:
		return "", ErrAmbiguous
	}
	if len(locked) == 1 {
		if !interactive {
			return "", ErrLocked
		}
		if err := bus.unlock(ctx, locked[0]); err != nil {
			return "", err
		}
		return bus.findItem(ctx, slot, false)
	}
	return unlocked[0], nil
}

func (bus *localBus) defaultCollection(ctx context.Context, interactive bool) (dbus.ObjectPath, error) {
	var collection dbus.ObjectPath
	err := bus.conn.Object(bus.owner, servicePath).CallWithContext(ctx,
		secretServiceInterface+".ReadAlias", 0, "default").Store(&collection)
	if err != nil {
		err = bus.operationError(ctx, err)
		if errors.Is(err, ErrNotFound) {
			return "", ErrKeyringUnavailable
		}
		return "", err
	}
	if collection == "/" {
		return "", ErrKeyringUnavailable
	}
	if !collection.IsValid() {
		return "", ErrServiceConnection
	}
	var reply dbus.Variant
	err = bus.conn.Object(bus.owner, collection).CallWithContext(ctx,
		"org.freedesktop.DBus.Properties.Get", 0, secretCollectionInterface, "Locked").Store(&reply)
	if err != nil {
		err = bus.operationError(ctx, err)
		if errors.Is(err, ErrNotFound) {
			return "", ErrKeyringUnavailable
		}
		return "", err
	}
	locked, ok := reply.Value().(bool)
	if !ok {
		return "", ErrServiceConnection
	}
	if locked {
		if !interactive {
			return "", ErrLocked
		}
		if err := bus.unlock(ctx, collection); err != nil {
			return "", err
		}
		return bus.defaultCollection(ctx, false)
	}
	return collection, nil
}

func (bus *localBus) readItem(ctx context.Context, session *secretSession, slot Slot, item dbus.ObjectPath) (Record, error) {
	var secret busSecret
	err := bus.conn.Object(bus.owner, item).CallWithContext(ctx, secretItemInterface+".GetSecret", 0, session.path).Store(&secret)
	if err != nil {
		return Record{}, bus.operationError(ctx, err)
	}
	value, err := session.open(secret)
	if err != nil {
		return Record{}, err
	}
	defer clear(value)
	if err := bus.verifyOwner(ctx); err != nil {
		return Record{}, err
	}
	return decode(slot, value)
}

func (bus *localBus) writeItem(ctx context.Context, slot Slot, collection, item dbus.ObjectPath, payload []byte) (resultErr error) {
	session, err := bus.openSecretSession(ctx)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, session.close()) }()
	secret, err := session.seal(payload)
	if err != nil {
		return err
	}
	if err := bus.verifyOwner(ctx); err != nil {
		return err
	}
	if item != "" {
		err = bus.conn.Object(bus.owner, item).CallWithContext(ctx, secretItemInterface+".SetSecret", 0, secret).Err
		return bus.mutationResult(ctx, err)
	}
	properties := map[string]dbus.Variant{
		secretItemInterface + ".Label":      dbus.MakeVariant("MailCLI " + slot.accountID + " (" + slot.id + ")"),
		secretItemInterface + ".Attributes": dbus.MakeVariant(slot.attributes()),
	}
	var created, prompt dbus.ObjectPath
	err = bus.conn.Object(bus.owner, collection).CallWithContext(ctx,
		secretCollectionInterface+".CreateItem", 0, properties, secret, false).Store(&created, &prompt)
	if err == nil && prompt != "/" {
		return errors.Join(ErrLocked, bus.dismissPrompt(prompt))
	}
	if err == nil && (!created.IsValid() || created == "/") {
		return ErrCredentialUncertain
	}
	return bus.mutationResult(ctx, err)
}

func (bus *localBus) deleteItem(ctx context.Context, item dbus.ObjectPath) error {
	if err := bus.verifyOwner(ctx); err != nil {
		return err
	}
	var prompt dbus.ObjectPath
	err := bus.conn.Object(bus.owner, item).CallWithContext(ctx, secretItemInterface+".Delete", 0).Store(&prompt)
	if err == nil && prompt != "/" {
		return errors.Join(ErrLocked, bus.dismissPrompt(prompt))
	}
	return bus.mutationResult(ctx, err)
}

func (bus *localBus) operationError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	switch dbusErrorName(err) {
	case "org.freedesktop.Secret.Error.IsLocked":
		return ErrLocked
	case "org.freedesktop.Secret.Error.NoSuchObject", "org.freedesktop.DBus.Error.UnknownObject":
		return ErrNotFound
	case "org.freedesktop.DBus.Error.AccessDenied", "org.freedesktop.DBus.Error.AuthFailed":
		return ErrKeyringDenied
	default:
		return errors.Join(serviceConnectionFailure(err), bus.verifyOwner(ctx))
	}
}

func (bus *localBus) mutationResult(ctx context.Context, err error) error {
	if err == nil {
		if ownerErr := bus.verifyOwner(ctx); ownerErr != nil {
			return errors.Join(ErrCredentialUncertain, ownerErr)
		}
		return nil
	}
	result := bus.operationError(ctx, err)
	if errors.Is(result, ErrNotFound) || errors.Is(result, ErrLocked) {
		return result
	}
	return errors.Join(ErrCredentialUncertain, result)
}

func (bus *localBus) unlock(ctx context.Context, path dbus.ObjectPath) error {
	var unlocked []dbus.ObjectPath
	var prompt dbus.ObjectPath
	err := bus.conn.Object(bus.owner, servicePath).CallWithContext(ctx,
		secretServiceInterface+".Unlock", 0, []dbus.ObjectPath{path}).Store(&unlocked, &prompt)
	if err != nil {
		return bus.operationError(ctx, err)
	}
	if prompt == "/" {
		return nil
	}
	return bus.runUnlockPrompt(ctx, prompt)
}

func (bus *localBus) runUnlockPrompt(ctx context.Context, prompt dbus.ObjectPath) error {
	if !prompt.IsValid() || prompt == "/" {
		return ErrServiceConnection
	}
	ch := make(chan *dbus.Signal, 4)
	bus.conn.Signal(ch)
	defer bus.conn.RemoveSignal(ch)
	match := []dbus.MatchOption{
		dbus.WithMatchSender(bus.owner), dbus.WithMatchObjectPath(prompt),
		dbus.WithMatchInterface(secretPromptInterface), dbus.WithMatchMember("Completed"),
	}
	if err := bus.conn.AddMatchSignalContext(ctx, match...); err != nil {
		return bus.operationError(ctx, err)
	}
	ownerMatch := []dbus.MatchOption{
		dbus.WithMatchSender("org.freedesktop.DBus"), dbus.WithMatchInterface("org.freedesktop.DBus"),
		dbus.WithMatchMember("NameOwnerChanged"), dbus.WithMatchArg(0, serviceName),
	}
	if err := bus.conn.AddMatchSignalContext(ctx, ownerMatch...); err != nil {
		return bus.operationError(ctx, err)
	}
	if err := bus.verifyOwner(ctx); err != nil {
		return err
	}
	err := bus.conn.Object(bus.owner, prompt).CallWithContext(ctx, secretPromptInterface+".Prompt", 0, "").Err
	if err != nil {
		return errors.Join(bus.operationError(ctx, err), bus.dismissPrompt(prompt))
	}
	for {
		select {
		case <-ctx.Done():
			return errors.Join(ctx.Err(), bus.dismissPrompt(prompt))
		case signal, ok := <-ch:
			if !ok {
				return ErrServiceConnection
			}
			if signal != nil && signal.Sender == "org.freedesktop.DBus" &&
				signal.Name == "org.freedesktop.DBus.NameOwnerChanged" {
				var name, oldOwner, nextOwner string
				if dbus.Store(signal.Body, &name, &oldOwner, &nextOwner) == nil &&
					name == serviceName && nextOwner != bus.owner {
					return ErrServiceOwnerChange
				}
			}
			if signal == nil || signal.Sender != bus.owner || signal.Path != prompt ||
				signal.Name != secretPromptInterface+".Completed" {
				continue
			}
			var dismissed bool
			var result dbus.Variant
			if err := dbus.Store(signal.Body, &dismissed, &result); err != nil {
				return ErrServiceConnection
			}
			if dismissed {
				return ErrPromptDismissed
			}
			return bus.verifyOwner(ctx)
		}
	}
}

func (bus *localBus) dismissPrompt(prompt dbus.ObjectPath) error {
	if !prompt.IsValid() || prompt == "/" {
		return ErrServiceConnection
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	err := bus.conn.Object(bus.owner, prompt).CallWithContext(ctx, secretPromptInterface+".Dismiss", 0).Err
	if err != nil {
		return ErrServiceConnection
	}
	return nil
}
