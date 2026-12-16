package imapclient

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"os"
	"slices"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sync/semaphore"

	"mailcli/internal/transport"
)

const (
	// DefaultMaxConnectionsPerAccount is the CLI-safe connection limit.
	DefaultMaxConnectionsPerAccount = 2
	// MaximumConnectionsPerAccount is the largest supported configured limit.
	MaximumConnectionsPerAccount = 8
	poolShutdownBudget           = 2 * time.Second
)

// ClientOptions configures immutable IMAP client resource limits. A zero
// MaxConnectionsPerAccount selects DefaultMaxConnectionsPerAccount.
// MutationLockDir, when non-empty, serializes exclusive account mutations
// (STORE, COPY, EXPUNGE, APPEND) per account across processes through lock
// files inside that directory; reads and hydration never take it. Empty keeps
// politeness inside the process boundary only.
type ClientOptions struct {
	MaxConnectionsPerAccount int
	MutationLockDir          string
}

// PoolStats is a point-in-time, credential-free view of pooled IMAP resources.
type PoolStats struct {
	MaxConnectionsPerAccount int
	AccountPools             int
	PooledSessions           int
	InUseSessions            int
	ConnectingSessions       int
	DedicatedConnections     int
}

// Client is a minimal IMAPv4 client with a bounded authenticated session pool
// per host/port/username. OperationContracts documents its shared and exclusive
// account gates, session ownership, mailbox selection, UIDVALIDITY checks, and
// Close lifecycle. Different identities never share a pool or operation gate.
// Separate Clients do not coordinate with each other. The zero value is usable
// with default limits. Set TLSConfig before first use and do not copy a Client
// after first use. Close waits for acquired operations and leaves the Client
// reusable.
type Client struct {
	TLSConfig *tls.Config
	dialer    contextDialer

	lifecycle           sync.RWMutex
	lifecycleGeneration uint64
	mu                  sync.Mutex
	pools               map[sessionIdentity]*accountSessionPool

	credentialGenerations    map[sessionIdentity]uint64
	maxConnectionsPerAccount int
	mutationLockDir          string
	mutationLockSetupErr     error
	// sentRecheckDelays overrides defaultSentRecheckDelays when not nil.
	sentRecheckDelays []time.Duration
}

type sessionIdentity struct {
	host            string
	port            int
	username        string
	requireStartTLS bool
	profileID       string
	profileRevision uint64
	oauth           bool
	oauthRevision   uint64
}

type accountSessionPool struct {
	sessions   []*pooledSession
	connecting int
	dedicated  int
	operations int
	changed    chan struct{}
	stateGate  *semaphore.Weighted
	retired    bool
}

// pooledSession wraps one authenticated connection with its selected mailbox
// state, so follow-up commands on the same mailbox can skip SELECT. A session
// is reusable only after the cancellation watcher for its current borrower
// has exited; the watcher itself is borrow-scoped and captures this session's
// connection for that generation.
type pooledSession struct {
	sess                 *session
	key                  sessionIdentity
	credentialGeneration uint64
	selected             string
	uidvalidity          uint32
	inUse                bool
	invalidated          bool
}

type operationClass uint8

const (
	independentRead operationClass = iota
	selectedStateRead
	mutation
)

// New returns a Client with conservative CLI-safe defaults.
func New() *Client {
	return &Client{maxConnectionsPerAccount: DefaultMaxConnectionsPerAccount}
}

// NewWithMutationLockSetupError creates a read-capable client that rejects
// mutations because required cross-process lock setup failed.
func NewWithMutationLockSetupError(cause error) *Client {
	return &Client{
		maxConnectionsPerAccount: DefaultMaxConnectionsPerAccount,
		mutationLockSetupErr:     mutationLockUnavailable(cause),
	}
}

// NewWithOptions returns a Client with validated immutable pool limits.
func NewWithOptions(options ClientOptions) (*Client, error) {
	limit, err := normalizeConnectionLimit(options.MaxConnectionsPerAccount)
	if err != nil {
		return nil, err
	}
	return &Client{maxConnectionsPerAccount: limit, mutationLockDir: options.MutationLockDir}, nil
}

// MutationLockSetupError reports a required cross-process lock setup failure.
// Read operations remain available; mutation acquisition returns this error.
func (c *Client) MutationLockSetupError() error {
	return c.mutationLockSetupErr
}

// CheckMutationLock probes setup once without waiting for a current holder or
// reserving the account. Empty selects explicit process-only ordering.
func (c *Client) CheckMutationLock(ctx context.Context, cfg transport.ImapConfig) error {
	if err := ctx.Err(); err != nil {
		return wrapIOError(ctx, err, transport.CodeIMAPTimeout, "IMAP mutation lock preflight")
	}
	if c.mutationLockSetupErr != nil {
		return c.mutationLockSetupErr
	}
	if c.mutationLockDir == "" {
		return nil
	}
	return probeMutationLock(c.mutationLockDir, sessionKey(cfg))
}

func normalizeConnectionLimit(limit int) (int, error) {
	if limit == 0 {
		return DefaultMaxConnectionsPerAccount, nil
	}
	if limit < 1 || limit > MaximumConnectionsPerAccount {
		return 0, &transport.TransportError{
			Code: transport.CodeIMAPInvalidValue,
			Message: fmt.Sprintf(
				"IMAP max connections per account must be between 1 and %d",
				MaximumConnectionsPerAccount,
			),
		}
	}
	return limit, nil
}

func (c *Client) connectionLimit() int {
	if c.maxConnectionsPerAccount == 0 {
		return DefaultMaxConnectionsPerAccount
	}
	return c.maxConnectionsPerAccount
}

// MaxConnectionsPerAccount reports the immutable pool capacity used for one
// server/account identity. It lets higher-level independent read planners
// match their worker count to the transport gate.
func (c *Client) MaxConnectionsPerAccount() int {
	return c.connectionLimit()
}

// PoolStats returns a credential-free resource snapshot across all identities.
func (c *Client) PoolStats() PoolStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	stats := PoolStats{
		MaxConnectionsPerAccount: c.connectionLimit(),
		AccountPools:             len(c.pools),
	}
	for _, pool := range c.pools {
		stats.PooledSessions += len(pool.sessions)
		stats.ConnectingSessions += pool.connecting
		stats.DedicatedConnections += pool.dedicated
		for _, pooled := range pool.sessions {
			if pooled.inUse {
				stats.InUseSessions++
			}
		}
	}
	return stats
}

func sessionKey(cfg transport.ImapConfig) sessionIdentity {
	return sessionIdentity{
		host: cfg.Host, port: cfg.Port, username: cfg.Username, requireStartTLS: cfg.RequireStartTLS,
		profileID: cfg.ProfileID, profileRevision: cfg.ProfileRevision,
		oauth: cfg.AccessToken != "", oauthRevision: cfg.OAuthRevision,
	}
}

func nextCredentialGeneration(generation uint64) uint64 {
	generation++
	if generation == 0 {
		return 1
	}
	return generation
}

func (c *Client) poolLocked(key sessionIdentity) *accountSessionPool {
	if c.pools == nil {
		c.pools = make(map[sessionIdentity]*accountSessionPool)
	}
	pool := c.pools[key]
	if pool == nil {
		limit := c.connectionLimit()
		pool = &accountSessionPool{
			changed:   make(chan struct{}),
			stateGate: semaphore.NewWeighted(int64(limit)),
		}
		c.pools[key] = pool
	}
	return pool
}

func signalPoolLocked(pool *accountSessionPool) {
	close(pool.changed)
	pool.changed = make(chan struct{})
}

func (c *Client) removeEmptyPoolLocked(key sessionIdentity, pool *accountSessionPool) {
	if pool.operations == 0 && len(pool.sessions) == 0 && pool.connecting == 0 && pool.dedicated == 0 &&
		c.pools[key] == pool {
		delete(c.pools, key)
		if pool.retired {
			delete(c.credentialGenerations, key)
		}
	}
}

func (c *Client) releaseOperationState(
	key sessionIdentity,
	pool *accountSessionPool,
	weight int64,
) {
	if weight > 0 {
		pool.stateGate.Release(weight)
	}
	c.mu.Lock()
	pool.operations--
	c.removeEmptyPoolLocked(key, pool)
	c.mu.Unlock()
}

func (c *Client) acquireOperation(
	ctx context.Context,
	cfg transport.ImapConfig,
	class operationClass,
) (*accountSessionPool, func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, wrapIOError(ctx, err, transport.CodeIMAPTimeout, "IMAP operation acquisition")
	}
	if class == mutation && c.mutationLockSetupErr != nil {
		return nil, nil, c.mutationLockSetupErr
	}
	c.lifecycle.RLock()
	lifecycleGeneration := c.lifecycleGeneration
	c.lifecycle.RUnlock()
	key := sessionKey(cfg)
	c.mu.Lock()
	pool := c.poolLocked(key)
	pool.operations++
	c.mu.Unlock()

	var unlockMutation func()
	if class == mutation && c.mutationLockDir != "" {
		unlock, err := acquireMutationLock(ctx, c.mutationLockDir, key)
		if err != nil {
			c.releaseOperationState(key, pool, 0)
			return nil, nil, err
		}
		unlockMutation = unlock
	}
	releaseOperation := func(weight int64) {
		c.releaseOperationState(key, pool, weight)
		if unlockMutation != nil {
			unlockMutation()
		}
	}

	weight := int64(0)
	switch class {
	case independentRead, selectedStateRead:
		weight = 1
	case mutation:
		weight = int64(c.connectionLimit())
	}
	if weight > 0 {
		if err := pool.stateGate.Acquire(ctx, weight); err != nil {
			releaseOperation(0)
			return nil, nil, wrapIOError(ctx, err, transport.CodeIMAPTimeout, "IMAP selected-state acquisition")
		}
	}
	c.lifecycle.RLock()
	if err := ctx.Err(); err != nil {
		c.lifecycle.RUnlock()
		releaseOperation(weight)
		return nil, nil, wrapIOError(ctx, err, transport.CodeIMAPTimeout, "IMAP operation acquisition")
	}
	if lifecycleGeneration != c.lifecycleGeneration {
		c.lifecycle.RUnlock()
		releaseOperation(weight)
		return nil, nil, &transport.TransportError{
			Code:    transport.CodeIMAPCanceled,
			Message: "IMAP operation acquisition interrupted by client Close",
			Err:     context.Canceled,
		}
	}
	stopNotice := transport.StartPhaseNotice(ctx, "the IMAP server", cfg.Host)
	var once sync.Once
	release := func() {
		once.Do(func() {
			stopNotice()
			releaseOperation(weight)
			c.lifecycle.RUnlock()
		})
	}
	return pool, release, nil
}

// acquire keeps the historical helper for selected-state tests and callers.
func (c *Client) acquire(ctx context.Context, cfg transport.ImapConfig) (*pooledSession, func(), error) {
	return c.acquirePooled(ctx, cfg, selectedStateRead, false)
}

func (c *Client) acquireIndependent(ctx context.Context, cfg transport.ImapConfig) (*pooledSession, func(), error) {
	return c.acquirePooled(ctx, cfg, independentRead, false)
}

func (c *Client) acquireMutation(ctx context.Context, cfg transport.ImapConfig) (*pooledSession, func(), error) {
	return c.acquirePooled(ctx, cfg, mutation, false)
}

func (c *Client) acquirePooled(
	ctx context.Context,
	cfg transport.ImapConfig,
	class operationClass,
	requireUnselected bool,
) (*pooledSession, func(), error) {
	pool, releaseOperation, err := c.acquireOperation(ctx, cfg, class)
	if err != nil {
		return nil, nil, err
	}
	pooled, err := c.borrowSession(ctx, cfg, pool, requireUnselected)
	if err != nil {
		releaseOperation()
		return nil, nil, err
	}
	watchCtx, cancelWatch := context.WithCancel(context.Background())
	watchDone := startCancellationWatcher(ctx, watchCtx, pooled.sess.conn)
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() {
			cancelWatch()
			<-watchDone
			c.releaseSession(ctx, pool, pooled)
			releaseOperation()
		})
	}
	return pooled, release, nil
}

// startCancellationWatcher closes only the connection captured for one
// borrower when that borrow's context is canceled. The returned completion
// channel must be joined before the session can become reusable.
func startCancellationWatcher(
	ctx context.Context,
	watchCtx context.Context,
	connection net.Conn,
) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		select {
		case <-ctx.Done():
			_ = closeIMAPSocket(connection)
		case <-watchCtx.Done():
		}
	}()
	return done
}

func (c *Client) borrowSession(
	ctx context.Context,
	cfg transport.ImapConfig,
	pool *accountSessionPool,
	requireUnselected bool,
) (*pooledSession, error) {
	key := sessionKey(cfg)
	for {
		if err := ctx.Err(); err != nil {
			return nil, wrapIOError(ctx, err, transport.CodeIMAPTimeout, "IMAP pool acquisition")
		}
		var stale []*pooledSession
		c.mu.Lock()
		generation := c.credentialGenerations[key]
		for index, pooled := range slices.Backward(pool.sessions) {

			if pooled.inUse || !pooled.invalidated && pooled.credentialGeneration == generation {
				continue
			}
			pool.sessions = append(pool.sessions[:index], pool.sessions[index+1:]...)
			stale = append(stale, pooled)
		}
		if len(stale) > 0 {
			signalPoolLocked(pool)
			c.mu.Unlock()
			closePooledConnections(stale)
			continue
		}
		var selected *pooledSession
		for _, pooled := range pool.sessions {
			if !pooled.inUse && !pooled.invalidated && pooled.credentialGeneration == generation {
				if requireUnselected && pooled.sess.selectedMailbox != "" {
					selected = pooled
					continue
				}
				pooled.inUse = true
				c.mu.Unlock()
				return pooled, nil
			}
		}
		if len(pool.sessions)+pool.connecting+pool.dedicated < c.connectionLimit() {
			pool.connecting++
			c.mu.Unlock()
			sess, err := c.connect(ctx, cfg)
			c.mu.Lock()
			pool.connecting--
			if err == nil {
				pooled := &pooledSession{
					sess: sess, key: key, credentialGeneration: generation, inUse: true,
				}
				pool.sessions = append(pool.sessions, pooled)
				signalPoolLocked(pool)
				c.mu.Unlock()
				return pooled, nil
			}
			signalPoolLocked(pool)
			c.mu.Unlock()
			return nil, err
		}
		if selected != nil {
			removePooledSessionLocked(pool, selected)
			signalPoolLocked(pool)
			c.mu.Unlock()
			_ = selected.sess.conn.Close()
			continue
		}
		changed := pool.changed
		c.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, wrapIOError(ctx, ctx.Err(), transport.CodeIMAPTimeout, "IMAP pool acquisition")
		case <-changed:
		}
	}
}

func (c *Client) releaseSession(ctx context.Context, pool *accountSessionPool, pooled *pooledSession) {
	stale := false
	c.mu.Lock()
	pooled.inUse = false
	stale = ctx.Err() != nil || pooled.sess.dirty || pooled.invalidated ||
		c.credentialGenerations[pooled.key] != pooled.credentialGeneration
	if stale {
		removePooledSessionLocked(pool, pooled)
	}
	signalPoolLocked(pool)
	c.mu.Unlock()
	if stale {
		_ = closeIMAPSocket(pooled.sess.conn)
	}
}

func removePooledSessionLocked(pool *accountSessionPool, target *pooledSession) {
	for index, pooled := range pool.sessions {
		if pooled == target {
			pool.sessions = append(pool.sessions[:index], pool.sessions[index+1:]...)
			return
		}
	}
}

func closePooledConnections(sessions []*pooledSession) {
	for _, pooled := range sessions {
		_ = closeIMAPSocket(pooled.sess.conn)
	}
}

func closeIMAPSocket(connection net.Conn) error {
	if secure, ok := connection.(*tls.Conn); ok {
		return secure.NetConn().Close()
	}
	return connection.Close()
}

func (c *Client) acquireDedicated(ctx context.Context, cfg transport.ImapConfig) (func(), error) {
	pool, releaseOperation, err := c.acquireOperation(ctx, cfg, mutation)
	if err != nil {
		return nil, err
	}
	for {
		if err := ctx.Err(); err != nil {
			releaseOperation()
			return nil, wrapIOError(ctx, err, transport.CodeIMAPTimeout, "IMAP pool acquisition")
		}
		var evicted *pooledSession
		c.mu.Lock()
		if len(pool.sessions)+pool.connecting+pool.dedicated < c.connectionLimit() {
			pool.dedicated++
			signalPoolLocked(pool)
			c.mu.Unlock()
			var once sync.Once
			return func() {
				once.Do(func() {
					c.mu.Lock()
					pool.dedicated--
					signalPoolLocked(pool)
					c.mu.Unlock()
					releaseOperation()
				})
			}, nil
		}
		for _, pooled := range pool.sessions {
			if !pooled.inUse {
				evicted = pooled
				removePooledSessionLocked(pool, pooled)
				signalPoolLocked(pool)
				break
			}
		}
		if evicted != nil {
			c.mu.Unlock()
			_ = evicted.sess.conn.Close()
			continue
		}
		changed := pool.changed
		c.mu.Unlock()
		select {
		case <-ctx.Done():
			releaseOperation()
			return nil, wrapIOError(ctx, ctx.Err(), transport.CodeIMAPTimeout, "IMAP pool acquisition")
		case <-changed:
		}
	}
}

// InvalidateCredentials advances the non-secret credential generation for one
// IMAP identity. Idle sessions are closed immediately. In-flight sessions are
// discarded on release; password material is never retained in the pool key.
func (c *Client) InvalidateCredentials(cfg transport.ImapConfig) {
	c.invalidateCredentials(sessionKey(cfg), false)
}

// RetireCredentials closes the sessions for a binding the caller discarded.
// The generation can be released once its last outstanding operation exits.
func (c *Client) RetireCredentials(cfg transport.ImapConfig) {
	c.invalidateCredentials(sessionKey(cfg), true)
}

// RefreshCredentials retires the previous binding when its account or token
// generation changes. A changed secret under the same identity also reauthenticates.
func (c *Client) RefreshCredentials(previous, current transport.ImapConfig) {
	if previous.Host == "" {
		return
	}
	if current.Host == "" || sessionKey(previous) != sessionKey(current) {
		c.RetireCredentials(previous)
	} else if previous.Password != current.Password || previous.AccessToken != current.AccessToken {
		c.InvalidateCredentials(previous)
	}
}

func (c *Client) invalidateCredentials(key sessionIdentity, retire bool) {
	var stale []*pooledSession
	c.mu.Lock()
	pool := c.pools[key]
	if pool == nil && retire {
		delete(c.credentialGenerations, key)
		c.mu.Unlock()
		return
	}
	if c.credentialGenerations == nil {
		c.credentialGenerations = make(map[sessionIdentity]uint64)
	}
	c.credentialGenerations[key] = nextCredentialGeneration(c.credentialGenerations[key])
	if pool != nil {
		pool.retired = retire
		for index, pooled := range slices.Backward(pool.sessions) {

			pooled.invalidated = true
			if pooled.inUse {
				continue
			}
			pool.sessions = append(pool.sessions[:index], pool.sessions[index+1:]...)
			stale = append(stale, pooled)
		}
		signalPoolLocked(pool)
		c.removeEmptyPoolLocked(key, pool)
	}
	c.mu.Unlock()
	closePooledConnections(stale)
}

// Close stops the current acquisition generation, waits for operations that
// already own a session, then logs out of and closes every pooled session. It
// is safe to call repeatedly; later operations start a new generation and
// reconnect.
func (c *Client) Close() error {
	c.lifecycle.Lock()
	c.lifecycleGeneration = nextCredentialGeneration(c.lifecycleGeneration)

	c.mu.Lock()
	var pooled []*pooledSession
	for _, pool := range c.pools {
		pooled = append(pooled, pool.sessions...)
	}
	c.pools = nil
	c.credentialGenerations = nil
	c.mu.Unlock()
	c.lifecycle.Unlock()
	if len(pooled) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), poolShutdownBudget)
	defer cancel()
	joined := make([]error, len(pooled))
	var closing sync.WaitGroup
	for index, pooled := range pooled {
		closing.Go(func() {
			joined[index] = c.closeSession(ctx, pooled.sess)
		})
	}
	closing.Wait()
	return errors.Join(joined...)
}

func (c *Client) closeSession(ctx context.Context, session *session) error {
	forced := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		_ = closeIMAPSocket(session.conn)
		close(forced)
	})
	if !session.dirty && ctx.Err() == nil {
		_ = c.doLogout(ctx, session, session.nextTag())
	}
	err := session.conn.Close()
	if !stop() {
		<-forced
		if errors.Is(err, net.ErrClosed) || errors.Is(err, os.ErrDeadlineExceeded) {
			return nil
		}
	}
	// The underlying socket still closes when a disconnected peer rejects
	// the TLS close notification.
	if errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ECONNRESET) {
		return nil
	}
	return err
}
