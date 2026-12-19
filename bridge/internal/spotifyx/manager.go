// Package spotifyx owns the shared Spotify session the bridge uses: eager
// background creation with single-flight retries, the account country,
// metadata lookups and decoded track streams.
package spotifyx

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	librespot "github.com/devgianlu/go-librespot"
	"github.com/devgianlu/go-librespot/ap"
	"github.com/devgianlu/go-librespot/apresolve"
	"github.com/devgianlu/go-librespot/audio"
	"github.com/devgianlu/go-librespot/cache"
	"github.com/devgianlu/go-librespot/player"
	devicespb "github.com/devgianlu/go-librespot/proto/spotify/connectstate/devices"
	"github.com/devgianlu/go-librespot/session"
	"github.com/devgianlu/go-librespot/spclient"

	"foo_librespot/bridge/internal/creds"
	"foo_librespot/bridge/internal/logging"
)

// ErrNotLoggedIn is returned when no usable credentials file exists.
var ErrNotLoggedIn = errors.New("not logged in")

// Session states reported by status.
const (
	StateConnecting = "connecting"
	StateConnected  = "connected"
	StateError      = "error"
)

// Connection tuning. A single accesspoint that stops answering must not hold
// the whole bridge for the library's 30s handshake timeout: each attempt gets
// its own short deadline and the next accesspoint is tried right after.
const (
	// sessionAttemptTimeout bounds one accesspoint attempt.
	sessionAttemptTimeout = 10 * time.Second
	// sessionAttempts is how many accesspoints one creation round tries.
	sessionAttempts = 3
	// retryBase and retryMax bound the pause between failed creation rounds.
	retryBase = 2 * time.Second
	retryMax  = 30 * time.Second

	// openTimeout bounds opening a track, under the component's 30 s wait for
	// the reply. While go-librespot reconnects to an unreachable accesspoint,
	// its audio key request waits for that reconnection, for up to its 15
	// minute backoff, unless the caller's context ends it.
	openTimeout = 25 * time.Second
	// closeWait bounds how long Close waits for old sessions to finish
	// closing, which can wait for the same reconnection. The component stops
	// waiting for its bridge 3 s after asking it to shut down, and the server
	// first waits up to 1 s for its connections.
	closeWait = time.Second
)

// Env is one session generation with its player.
//
// An Env is shared by pointer and must not be copied. It is closed only once
// every request using it is done (see retireLocked), so a request never sees
// its session closed under it, and replacing a session never waits for one.
// A cache change gives the session a new player in a new Env (swapPlayer);
// such Envs share one sessionLife.
type Env struct {
	Session *session.Session
	Player  *player.Player
	// Username is the account's canonical username, read once when the
	// session is created: Session.Username takes the accesspoint's connection
	// lock, which go-librespot holds for a whole reconnection.
	Username string
	// DeviceID is the device id of the login the session was created with.
	DeviceID string

	// gen is the login generation the session belongs to.
	gen uint64
	// cache is the audio cache Player was built with.
	cache *cache.Cache
	// users counts the requests, and the open work they left running, that
	// still use this Env's player.
	users sync.WaitGroup
	// life counts the same for the session, across the Envs sharing it.
	life *sessionLife
	// stream serialises Player.NewStream: the player's CDN quarantine map is
	// not concurrency safe. A channel, so a request can stop waiting.
	stream chan struct{}
	// replaced is closed when the Env stops being the current one (a new
	// player, a reset, a logout, Close): opens still waiting for its player
	// start over on the current one. nil for a test stand-in.
	replaced     chan struct{}
	replacedOnce sync.Once
	// account receives the accesspoint's country and product packets; it is
	// registered while the session is created (see trackAccount).
	account <-chan ap.Packet
}

// sessionLife is the lifetime of one Spotify session, shared by the Envs
// that give it different players.
type sessionLife struct {
	users sync.WaitGroup
	// country is the account country the accesspoint reported for this
	// session: requests and the player use it, not the manager's, which a
	// later login replaces.
	country atomic.Value // string
	// product is the account's product type for this session, likewise.
	product atomic.Value // string
}

// Country returns the session's account country, or "" until known.
func (l *sessionLife) Country() string {
	if l == nil {
		return ""
	}
	v, _ := l.country.Load().(string)
	return v
}

// Product returns the session's account product type, or "" until known.
func (l *sessionLife) Product() string {
	if l == nil {
		return ""
	}
	v, _ := l.product.Load().(string)
	return v
}

// Country is the account country of env's session, or "" until known.
func (e *Env) Country() string { return e.life.Country() }

// prepare fills in what a new Env needs before it is published.
func (e *Env) prepare() {
	if e.life == nil {
		e.life = &sessionLife{}
	}
	if e.stream == nil {
		e.stream = make(chan struct{}, 1)
	}
	if e.replaced == nil {
		e.replaced = make(chan struct{})
	}
}

// markReplaced tells opens waiting for the Env's player that it is no longer
// the current one.
func (e *Env) markReplaced() {
	if e.replaced != nil {
		e.replacedOnce.Do(func() { close(e.replaced) })
	}
}

// acquire counts one more user of the Env and its session. The caller holds
// m.mu with the Env published, or already holds a count on it.
func (e *Env) acquire() {
	e.users.Add(1)
	if e.life != nil {
		e.life.users.Add(1)
	}
}

func (e *Env) release() {
	if e.life != nil {
		e.life.users.Done()
	}
	e.users.Done()
}

// sameSession reports whether a and b use one Spotify session.
func sameSession(a, b *Env) bool {
	return a != nil && b != nil && (a == b || (a.life != nil && a.life == b.life))
}

// Status is the snapshot the status request answers with.
type Status struct {
	// LoggedIn reports whether credentials exist, not whether Spotify accepted
	// them: it is known immediately and is what decides "run login".
	LoggedIn bool
	// State is StateConnecting, StateConnected or StateError.
	State string
	// LastError is the reason of the last failed creation, if any.
	LastError string
	// Username comes from the credentials, so it is known while connecting.
	Username string
	// Country is the account country reported by the accesspoint; empty until
	// a session exists.
	Country string
	// Product is the account product type from the accesspoint ("premium",
	// "free", ...); empty until known.
	Product string
	// LastErrorCode is the protocol error code classifying LastError, if any.
	LastErrorCode string
}

// ConnectError is a session that could not be created. It is reported to
// protocol clients with the "unavailable" code, and it is never permanent:
// the manager keeps retrying in the background.
type ConnectError struct {
	Err error
}

func (e *ConnectError) Error() string { return "connecting to Spotify failed: " + e.Err.Error() }
func (e *ConnectError) Unwrap() error { return e.Err }

// IsConnectError reports whether err (or an error it wraps) means the Spotify
// session could not be established.
func IsConnectError(err error) bool {
	var ce *ConnectError
	return errors.As(err, &ce)
}

// sessionOpener creates one session generation. It is a field so tests can
// substitute a local stand-in for Spotify.
type sessionOpener func(ctx context.Context, c *creds.Credentials) (*Env, string, error)

// attempt is one session-creation round every waiting request shares.
type attempt struct {
	gen  uint64 // login generation the attempt belongs to
	done chan struct{}
	env  *Env
	err  error
}

// Manager owns the shared Spotify session generation.
type Manager struct {
	log *logging.Logger

	// fixedCreds, when set, is used instead of the on-disk credentials file.
	fixedCreds *creds.Credentials

	ctx    context.Context
	cancel context.CancelFunc

	mu       sync.Mutex
	started  bool
	closed   bool
	creds    *creds.Credentials
	loggedIn bool
	// loginGen counts logins (and logouts): the connect loop and its attempts
	// belong to one generation, and a stale one never installs its session.
	loginGen   uint64
	loopCancel context.CancelFunc
	// credsCheckedAt rate-limits re-reading the credentials file while not
	// logged in (a "login" run by another process writes it); credsLoad is
	// the read in flight, which later requests wait for (nil: none).
	credsCheckedAt time.Time
	credsLoad      chan struct{}
	// loggedOutAt is when the last logout began: a login saved before it is
	// logged out, also if its file could not be deleted.
	loggedOutAt time.Time
	// renewRead is freshCreds' read of the credentials file in flight (nil:
	// none): one at a time, however long a stalled one takes.
	renewRead *credsRead
	state    string
	lastErr  string
	// lastFailure is the last failed creation, returned to requests that arrive
	// while no new attempt is in flight; lastFailureAt is when it failed.
	lastFailure   error
	lastFailureAt time.Time
	// failures counts failed creations, so a request can tell a round it
	// started from the one before (the clock may not tick in between).
	failures    uint64
	kickedFor   uint64 // the failure a request last kicked the connector for
	user        string
	env         *Env
	current     *attempt
	kick        chan struct{}
	invalidate  chan struct{}
	lastCC      atomic.Value // string
	product     atomic.Value // string: account product type ("premium", "free", ...)
	cacheHits   atomic.Int64 // streams served from the audio cache
	cacheDir    string
	cacheMB     int
	audioCache  *cache.Cache
	lastErrCode string
	openSession sessionOpener

	// Cache changes run one at a time in cacheWorker. Sizes and clears are
	// numbered when requested; a request waits for the outcome of its own
	// number (or of a later one that replaced it). All under m.mu.
	cacheWake       chan struct{} // 1 slot: there is work
	cacheDone       chan struct{} // closed and replaced after each change
	cacheWorkerOn   bool
	cacheWantMB     int    // the latest size requested
	cacheWantGen    uint64 // its number
	cacheAppliedGen uint64 // the last size number handled
	cacheAppliedErr error  // and its outcome
	cacheClearGen   uint64 // the latest clear requested
	cacheClearedGen uint64 // the last clear number handled
	// cacheClears is the outcome of each recent clear batch (all clears
	// numbered up to upTo), oldest first; see clearOutcome.
	cacheClears []clearResult
	// cacheClearsFloor is the upTo of the last batch dropped from cacheClears.
	cacheClearsFloor uint64

	// retiring holds a channel per generation being closed in the
	// background, closed when that generation is (see retireWith).
	retireMu sync.Mutex
	retiring []chan struct{}
	// closeEnv closes a session generation; tests replace it.
	closeEnv func(*Env)

	// Metadata caches. Everything stored is immutable once built, so values
	// can be shared between requests.
	trackMeta   *lru[string, *trackMeta]
	trackInfos  *lru[trackInfoKey, TrackInfo]
	items       *lru[string, Item]
	artistPages *ttlLRU[string, *ArtistPage]

	libMu       sync.Mutex
	libSections []Section
	libAt       time.Time
	libGen      uint64
}

// NewManager returns a manager bound to ctx. Nothing is created until Start
// (or the first request), so constructing one is free.
func NewManager(ctx context.Context, log *logging.Logger) *Manager {
	ctx, cancel := context.WithCancel(ctx)
	m := &Manager{
		log:        log,
		ctx:        ctx,
		cancel:     cancel,
		state:      StateConnecting,
		kick:       make(chan struct{}, 1),
		cacheWake:  make(chan struct{}, 1),
		cacheDone:  make(chan struct{}),
		invalidate: make(chan struct{}),

		trackMeta:   newLRU[string, *trackMeta](20000),
		trackInfos:  newLRU[trackInfoKey, TrackInfo](20000),
		items:       newLRU[string, Item](5000),
		artistPages: newTTLLRU[string, *ArtistPage](artistCacheSize, artistCacheTTL),
	}
	m.openSession = m.openSessionFromSpotify
	return m
}

// NewManagerWithCredentials returns a manager that always uses c instead of
// reading the credentials file, which keeps the phase-0 spike on the same code
// path without changing where it stores its login.
func NewManagerWithCredentials(ctx context.Context, log *logging.Logger, c *creds.Credentials) *Manager {
	m := NewManager(ctx, log)
	m.fixedCreds = c
	return m
}

// NewManagerForTest returns a manager that creates its session with open.
// It exists so the bridge package can test status and request behaviour
// without a Spotify account.
func NewManagerForTest(ctx context.Context, log *logging.Logger, c *creds.Credentials,
	open func(context.Context, *creds.Credentials) (*Env, string, error)) *Manager {
	m := NewManagerWithCredentials(ctx, log, c)
	m.openSession = open
	return m
}

// Start begins creating the Spotify session in the background. It is
// idempotent, and requests call it too, so a manager is usable without an
// explicit Start.
func (m *Manager) Start() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.startLocked()
}

func (m *Manager) startLocked() {
	if m.started || m.closed {
		return
	}
	m.started = true

	c := m.fixedCreds
	if c == nil {
		var err error
		m.credsCheckedAt = time.Now()
		c, err = creds.Load()
		if err != nil {
			m.loggedIn = false
			m.state = StateError
			m.lastErr = "not logged in"
			m.log.Errorf("not logged in: %v", err)
			return
		}
	}
	m.loginLocked(c)
}

// loginLocked starts a new login generation with c: a connect loop of its own
// that a logout can stop.
func (m *Manager) loginLocked(c *creds.Credentials) {
	m.creds = c
	m.loggedIn = true
	m.user = c.Username
	m.state = StateConnecting
	m.lastErr = ""
	m.lastErrCode = ""
	m.lastFailure = nil
	m.loginGen++
	loopCtx, cancel := context.WithCancel(m.ctx)
	m.loopCancel = cancel
	m.log.Infof("starting Spotify session in the background as %s", c.Username)
	go m.connectLoop(loopCtx, m.loginGen, c)
}

// credsRecheckInterval bounds how often a not-logged-in manager looks for a
// credentials file again.
const credsRecheckInterval = time.Second

// reloadCreds picks up a login completed by another process ("login" writes
// the credentials file while this bridge runs): without it, a bridge started
// before the login would stay "not logged in" until restarted. The file is
// read in the background (a slow disk must not hold up a logout or Close),
// once for every request that asks meanwhile; each waits for that read until
// ctx ends.
func (m *Manager) reloadCreds(ctx context.Context) {
	m.mu.Lock()
	if !m.started || m.closed || m.loggedIn || m.fixedCreds != nil {
		m.mu.Unlock()
		return
	}
	load := m.credsLoad
	if load == nil {
		if time.Since(m.credsCheckedAt) < credsRecheckInterval {
			m.mu.Unlock()
			return
		}
		load = make(chan struct{})
		m.credsLoad = load
		go m.loadCreds(load, m.loginGen)
	}
	m.mu.Unlock()
	select {
	case <-load:
	case <-ctx.Done():
	case <-m.ctx.Done():
	}
}

// loadCredsFile reads the credentials file; tests replace it.
var loadCredsFile = creds.Load

func (m *Manager) loadCreds(done chan struct{}, gen uint64) {
	c, err := loadCredsFile()
	m.mu.Lock()
	defer m.mu.Unlock()
	defer close(done)
	m.credsLoad = nil
	m.credsCheckedAt = time.Now()
	if err != nil || m.closed || m.loggedIn || m.loginGen != gen {
		return // no login, or logged in, out or closed meanwhile
	}
	if !m.loggedOutAt.IsZero() && !c.SavedAt.After(m.loggedOutAt) {
		return // the login a logout ended (its file could not be deleted)
	}
	m.log.Infof("credentials appeared; logging in")
	m.loginLocked(c)
}

// Logout stops the session, forgets the account and deletes the credentials
// file, so the bridge answers not_logged_in until "login" runs again (which it
// then picks up by itself). Streams already open keep their decoder, and
// requests already running finish on the old session, which is closed after
// them; a request that was waiting fails instead of moving to another login.
//
// The login ends in memory at once, and every login saved before this moment
// counts as logged out from then on, also if its file cannot be deleted. The
// file is deleted only if it holds such a login (one saved later by "login"
// is kept); on a slow disk that is waited for at most logoutWait and finishes
// in the background, logging its outcome.
func (m *Manager) Logout() error {
	fixed := m.fixedCreds != nil

	m.mu.Lock()
	if m.loopCancel != nil {
		m.loopCancel()
		m.loopCancel = nil
	}
	m.loginGen++
	env := m.env
	m.env = nil
	m.current = nil
	m.creds = nil
	m.loggedIn = false
	m.user = ""
	m.state = StateError
	m.lastErr = "not logged in"
	m.lastErrCode = ""
	m.lastFailure = nil
	m.started = true
	began := time.Now()
	m.loggedOutAt = began
	close(m.invalidate)
	m.invalidate = make(chan struct{})
	m.lastCC.Store("")
	m.product.Store("")
	m.retireLocked(env)
	m.mu.Unlock()
	m.invalidateLibrary()
	m.artistPages.clear()

	if fixed {
		// The spike's fixed credentials are not the bridge's file.
		m.log.Infof("logged out (fixed credentials kept)")
		return nil
	}
	done := make(chan error, 1)
	go func() {
		removed, err := removeCredsSavedBefore(began)
		switch {
		case errors.Is(err, creds.ErrSavedLater):
			m.log.Infof("logged out; a newer login was saved meanwhile and is kept")
			err = nil
		case err != nil:
			m.log.Warnf("logged out, but deleting the stored credentials failed: %v", err)
		case removed:
			m.log.Infof("logged out; stored credentials deleted")
		default:
			m.log.Infof("logged out; there were no stored credentials")
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			return fmt.Errorf("logged out, but deleting the stored credentials failed: %w", err)
		}
		return nil
	case <-time.After(logoutWait):
		m.log.Warnf("logged out; deleting the stored credentials is taking long and goes on in the background")
		return errors.New("logged out, but deleting the stored credentials has not finished yet")
	}
}

// logoutWait bounds how long Logout waits for the credentials file to be
// deleted (the component waits 15 s for the reply).
var logoutWait = 10 * time.Second

// removeCredsSavedBefore deletes the credentials file for Logout; tests
// replace it.
var removeCredsSavedBefore = creds.RemoveSavedBefore

// statusReloadWait bounds how long Status waits for a credentials file read
// in flight (one just saved by "login" is then reported as logged in).
const statusReloadWait = time.Second

// Status returns the current snapshot; it never waits for a session, and
// waits at most statusReloadWait for the credentials file.
func (m *Manager) Status() Status {
	ctx, cancel := context.WithTimeout(m.ctx, statusReloadWait)
	m.reloadCreds(ctx)
	cancel()
	m.mu.Lock()
	defer m.mu.Unlock()
	state, lastErr := m.state, m.lastErr
	if !m.loggedIn && m.credsLoad != nil {
		// The stored login is still being read (a slow disk): not known to
		// be logged out yet, so the client asks again.
		state, lastErr = StateConnecting, "reading the stored login"
	}
	return Status{
		LoggedIn:  m.loggedIn,
		State:     state,
		LastError: lastErr,
		Username:  m.user,
		Country:   m.Country(),

		Product:       m.Product(),
		LastErrorCode: m.lastErrCode,
	}
}

// putArtistPage caches an artist page built for login generation gen, unless
// that login ended: checked and stored under m.mu, so a Logout (which bumps
// the generation under m.mu, then empties the cache) cannot fall in between.
func (m *Manager) putArtistPage(uri string, page *ArtistPage, gen uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.loginGen == gen {
		m.artistPages.put(uri, page)
	}
}

// currentLoginGen returns the login generation.
func (m *Manager) currentLoginGen() uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.loginGen
}

// Product is the account's product type, or "" until the accesspoint said.
func (m *Manager) Product() string {
	if v, ok := m.product.Load().(string); ok {
		return v
	}
	return ""
}

// Country is the account's country code, or "" until the accesspoint said.
func (m *Manager) Country() string {
	if v, ok := m.lastCC.Load().(string); ok {
		return v
	}
	return ""
}

// Close releases the current session and stops creating new ones. Requests
// still running finish on it first; Close waits for that at most closeWait.
func (m *Manager) Close() {
	m.cancel()

	m.mu.Lock()
	m.closed = true
	env := m.env
	m.env = nil
	m.current = nil
	m.state = StateError
	m.lastErr = "bridge is shutting down"
	m.retireLocked(env)
	m.mu.Unlock()

	m.waitRetired(closeWait)
}

// connectLoop keeps one session generation alive: create it, wait until it is
// invalidated, then create the next one. Failed rounds retry with backoff.
func (m *Manager) connectLoop(ctx context.Context, gen uint64, c *creds.Credentials) {
	backoff := retryBase
	for round := 0; ; round++ {
		if ctx.Err() != nil {
			return
		}
		if round > 0 {
			c = m.freshCreds(ctx, gen, c)
		}

		m.mu.Lock()
		invalidate := m.invalidate
		m.mu.Unlock()

		a := m.beginAttempt(gen)
		if a == nil {
			// Close or a logout raced with the start of this round.
			return
		}
		env, user, err := m.openSession(ctx, c)
		m.finishAttempt(a, env, user, err)

		if err == nil {
			backoff = retryBase
			select {
			case <-ctx.Done():
				return
			case <-invalidate:
				m.log.Infof("Spotify session was invalidated; reconnecting")
			}
			continue
		}

		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		case <-m.kick:
		}
		backoff *= 2
		if backoff > retryMax {
			backoff = retryMax
		}
	}
}

// credsRereadWait bounds the wait for the credentials file before a new
// session: a stalled profile folder leaves the login in use.
const credsRereadWait = 2 * time.Second

// credsRead is one read of the credentials file; c and err are set before
// done is closed.
type credsRead struct {
	done chan struct{}
	c    *creds.Credentials
	err  error
}

// sharedCredsRead returns the read of the credentials file in flight, or
// starts one: a read that stalls (a profile folder that stopped answering)
// is waited for by every later round instead of being joined by more.
func (m *Manager) sharedCredsRead() *credsRead {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r := m.renewRead; r != nil {
		return r
	}
	r := &credsRead{done: make(chan struct{})}
	m.renewRead = r
	go func() {
		c, err := loadCredsFile()
		r.c, r.err = c, err
		m.mu.Lock()
		if m.renewRead == r {
			m.renewRead = nil
		}
		m.mu.Unlock()
		close(r.done)
	}()
	return r
}

// freshCreds returns the login the next session of generation gen uses: the
// credentials file's when it holds a newer login of the same account, else c.
// A user who logs in again as the same account (a replaced or rejected login)
// gets no bridge restart from the component; this is how the new login
// reaches the running bridge, at its next session.
func (m *Manager) freshCreds(ctx context.Context, gen uint64, c *creds.Credentials) *creds.Credentials {
	m.mu.Lock()
	fixed := m.fixedCreds != nil
	loggedOutAt := m.loggedOutAt
	m.mu.Unlock()
	if fixed {
		return c
	}
	read := m.sharedCredsRead()
	select {
	case <-read.done:
	case <-ctx.Done():
		return c
	case <-time.After(credsRereadWait):
		m.log.Warnf("reading the credentials file takes too long; reconnecting with the login in use")
		return c
	}
	n := read.c
	if read.err != nil || n == nil || !strings.EqualFold(n.Username, c.Username) || !n.SavedAt.After(c.SavedAt) {
		return c
	}
	if !loggedOutAt.IsZero() && !n.SavedAt.After(loggedOutAt) {
		return c // the login a logout ended
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || gen != m.loginGen {
		return c // the loop ends at its next check
	}
	m.creds = n
	m.log.Infof("the stored login was renewed; reconnecting with it")
	return n
}

func (m *Manager) beginAttempt(gen uint64) *attempt {
	a := &attempt{gen: gen, done: make(chan struct{})}
	m.mu.Lock()
	if m.closed || gen != m.loginGen {
		m.mu.Unlock()
		return nil
	}
	m.current = a
	m.state = StateConnecting
	// A kick sent before this round started was for it: left in the
	// channel, it would skip the backoff after this round.
	select {
	case <-m.kick:
	default:
	}
	m.mu.Unlock()
	return a
}

func (m *Manager) finishAttempt(a *attempt, env *Env, user string, err error) {
	var failure error
	if err != nil {
		failure = err
		if !IsConnectError(failure) {
			failure = &ConnectError{Err: failure}
		}
	}
	if env != nil {
		env.prepare()
	}

	m.mu.Lock()
	// The cache may have been changed while the session was being created:
	// give it a player with the current one before anyone can use it.
	for failure == nil && env.Session != nil && a.gen == m.loginGen && !m.closed && env.cache != m.audioCache {
		c := m.audioCache
		m.mu.Unlock()
		p, perr := m.newPlayer(env.Session, c, env.life)
		m.mu.Lock()
		if perr != nil {
			m.log.WithError(perr).Warnf("could not apply the cache setting to the new session; it applies after the next reconnect")
			break
		}
		if env.Player != nil {
			env.Player.Close()
		}
		env.Player, env.cache = p, c
	}

	if m.current == a {
		m.current = nil
	}
	stale := a.gen != m.loginGen
	switch {
	case stale:
		// Logged out (or in again) meanwhile: this attempt's outcome belongs
		// to nobody, and its waiters belong to the login that ended. Its
		// session is closed below; the state is left alone.
		failure = errLoginChanged
	case failure == nil && !m.closed:
		env.gen = a.gen
		m.env = env
		if user != "" {
			m.user = user
		}
		m.state = StateConnected
		m.lastErr = ""
		m.lastErrCode = ""
		m.lastFailure = nil
	default:
		if failure == nil {
			failure = &ConnectError{Err: errors.New("bridge is shutting down")}
		}
		m.state = StateError
		m.lastErr = failure.Error()
		m.lastErrCode = ""
		if coded := Classify(failure, m.Country(), m.Product()); coded != nil {
			m.lastErrCode = coded.Code
		}
		m.lastFailure = failure
		m.lastFailureAt = time.Now()
		m.failures++
	}
	if failure != nil {
		m.retireLocked(env)
	}
	m.mu.Unlock()

	if env != nil && env.account != nil {
		// Drained even for a session that is not used, until it closes.
		go m.trackAccount(env.account, a.gen, env.life)
	}
	a.err = failure
	a.env = nil
	if failure == nil {
		a.env = env
		m.log.Infof("Spotify session ready as %s", user)
	} else {
		m.log.WithError(failure).Warnf("Spotify session creation failed")
	}
	close(a.done)
}

func (m *Manager) kickConnector() {
	select {
	case m.kick <- struct{}{}:
	default:
	}
}

// wait returns the connected session, waiting for the in-flight creation (or
// the next retry) at most as long as the caller's ctx allows. Creation itself
// runs on the manager's own context, so a client giving up never cancels it.
func (m *Manager) wait(ctx context.Context) (*Env, error) {
	return m.waitGen(ctx, 0)
}

// waitGen is wait for a request that belongs to login generation gen (0: any
// login): it fails with errLoginChanged as soon as that login has ended,
// instead of waiting for the next login's session.
func (m *Manager) waitGen(ctx context.Context, gen uint64) (*Env, error) {
	m.mu.Lock()
	started := m.started
	m.mu.Unlock()
	if !started {
		m.Start()
	}

	// kicked is set when this request started the next creation round
	// itself, after failure number kickedAfter.
	var (
		kicked      bool
		kickedAfter uint64
	)
	for {
		if gen == 0 {
			// Without m.mu; nothing to do while logged in. A request pinned
			// to a login cannot take another one: it does not wait for it.
			m.reloadCreds(ctx)
			if err := ctx.Err(); err != nil {
				return nil, err // ended while the credentials file was read
			}
		}
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return nil, errShuttingDown()
		}
		if gen != 0 && m.loginGen != gen {
			m.mu.Unlock()
			return nil, errLoginChanged
		}
		if m.env != nil {
			env := m.env
			m.mu.Unlock()
			return env, nil
		}
		if !m.loggedIn {
			msg := m.lastErr
			m.mu.Unlock()
			if msg == "" {
				msg = "no stored credentials"
			}
			return nil, fmt.Errorf("%w (%s)", ErrNotLoggedIn, msg)
		}
		if gen == 0 {
			// The request belongs to this login from here on: a logout and
			// another login while it waits must not hand it the next
			// account's session.
			gen = m.loginGen
		}
		a := m.current
		if a == nil && m.lastFailure != nil {
			failure := m.lastFailure
			switch {
			case kicked && m.failures > kickedAfter:
				// The round this request started failed too.
				m.mu.Unlock()
				return nil, failure
			case !kicked:
				// No creation is in flight. A recent failure, or a refused
				// login (bad credentials, no Premium), is reported instead of
				// silently waiting out the retry backoff. An older one starts
				// the next round now and the request waits for it: after a
				// long outage the backoff (up to retryMax) would otherwise
				// keep the bridge offline after the network is back.
				if m.lastErrCode != "" || time.Since(m.lastFailureAt) < retryBase {
					m.mu.Unlock()
					return nil, failure
				}
				kicked, kickedAfter = true, m.failures
				// One kick per failure, however many requests wait: sent
				// under m.mu, and beginAttempt drops a token still left
				// when a round starts, so none skips a later backoff.
				if m.kickedFor != m.failures {
					m.kickedFor = m.failures
					m.kickConnector()
				}
			}
		}
		// With no failure, the connector is already about to start a round
		// (after a login or a reset): nothing to kick.

		// Closed by a logout (and by a session reset): a waiting request
		// then looks again instead of waiting for an attempt that belongs to
		// nobody.
		invalidate := m.invalidate
		m.mu.Unlock()

		if a == nil {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-m.ctx.Done():
				return nil, errShuttingDown()
			case <-invalidate:
			case <-time.After(20 * time.Millisecond):
			}
			continue
		}

		select {
		case <-a.done:
			if a.err != nil {
				return nil, a.err
			}
			if a.env == nil {
				return nil, &ConnectError{Err: errors.New("session creation returned no session")}
			}
			return a.env, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-m.ctx.Done():
			return nil, errShuttingDown()
		case <-invalidate:
			// Logged out (or the session was reset) meanwhile: look again.
		}
	}
}

func errShuttingDown() error {
	return &ConnectError{Err: errors.New("bridge is shutting down")}
}

// Do runs fn with the current session and, when fn fails with something that
// looks like a dead session, recreates it once and retries.
//
// Failures that map to a specific protocol code (Premium needed, rate limited,
// region, unavailable track) come back as *CodedError. A failure after a write
// was applied (noteApplied) comes back as *PartialWriteError.
func (m *Manager) Do(ctx context.Context, fn func(*Env) error) error {
	// The session that produced a failure is the one whose account explains
	// it: a logout or another login meanwhile changes the manager's.
	var used atomic.Pointer[Env]
	err := m.do(ctx, func(env *Env) error {
		used.Store(env)
		return fn(env)
	})
	if err == nil {
		return nil
	}
	if scope := scopeOf(ctx); scope != nil {
		if applied := scope.appliedWrite(); applied != "" {
			return &PartialWriteError{Applied: applied, Err: err}
		}
	}
	country, product := m.Country(), m.Product()
	if env := used.Load(); env != nil && env.life != nil {
		country, product = env.life.Country(), env.life.Product()
	}
	if coded := Classify(err, country, product); coded != nil {
		m.log.Debugf("classified %q as %s", err.Error(), coded.Code)
		return coded
	}
	return err
}

// PartialWriteError is a request that failed after Spotify applied its write:
// the client must not send the write again.
type PartialWriteError struct {
	// Applied is what Spotify did, e.g. "the playlist was created" (the
	// component shows it after "Spotify: ").
	Applied string
	Err     error
}

func (e *PartialWriteError) Error() string {
	var reason string
	switch {
	case errors.Is(e.Err, context.DeadlineExceeded) || errors.Is(e.Err, context.Canceled):
		reason = "the request ran out of time"
	case e.Err != nil:
		reason = "the request failed: " + e.Err.Error()
	default:
		reason = "the request did not finish"
	}
	return fmt.Sprintf("%s, but then %s; reload the library before trying again", e.Applied, reason)
}

func (e *PartialWriteError) Unwrap() error { return e.Err }

// noteApplied records that Spotify applied one of the request's writes (what,
// e.g. "the playlist was created"), so a failure after this point is reported
// as partial and never retried, and the library is reloaded. Call it as soon
// as Spotify answers 200, before reading the reply's body.
func (m *Manager) noteApplied(ctx context.Context, what string) {
	if scope := scopeOf(ctx); scope != nil {
		scope.noteApplied(what)
	}
	m.invalidateLibrary()
}

// refineApplied replaces an applied write's description once more is known
// (the new playlist's URI).
func refineApplied(ctx context.Context, old, refined string) {
	if scope := scopeOf(ctx); scope != nil {
		scope.refineApplied(old, refined)
	}
}

func (m *Manager) do(ctx context.Context, fn func(*Env) error) error {
	// The request belongs to one login: it never moves to another account's
	// session, however long it waits, and neither do the later steps of the
	// same protocol request (WithRequestScope).
	scope := scopeOf(ctx)
	var gen uint64
	if scope != nil {
		gen = scope.pinned()
	}
	env, err := m.waitGen(ctx, gen)
	if err != nil {
		return err
	}
	if scope != nil {
		gen = scope.pin(env.gen)
	} else {
		gen = env.gen
	}

	used, err := m.runOnCurrent(ctx, gen, env, fn)
	if err == nil || IsPermanent(err) {
		return err
	}
	if scope != nil && scope.appliedWrite() != "" {
		// Spotify applied part of the request: sending it again could apply
		// that part twice.
		return err
	}
	if isKeyTimeout(err) {
		// go-librespot already asked again on a new accesspoint connection.
		// Retrying would not fit in the request's time; a fresh session lets
		// the next request start over.
		if m.reset(used) {
			m.log.WithError(err).Warnf("no audio key; replaced the Spotify session for the next request")
		}
		return err
	}
	if ctx.Err() != nil || IsConnectError(err) {
		return err
	}
	m.log.WithError(err).Warnf("request failed, recreating the Spotify session and retrying")
	m.reset(used)

	env, err = m.waitGen(ctx, gen)
	if err != nil {
		return err
	}
	used, err = m.runOnCurrent(ctx, gen, env, fn)
	if isKeyTimeout(err) && m.reset(used) {
		m.log.WithError(err).Warnf("no audio key; replaced the Spotify session for the next request")
	}
	return err
}

// runOnCurrent is run, moved to the current player when fn gave up waiting
// for a player that was replaced (errPlayerReplaced) before it used it.
func (m *Manager) runOnCurrent(ctx context.Context, gen uint64, env *Env, fn func(*Env) error) (*Env, error) {
	used, err := m.run(ctx, gen, env, fn)
	for errors.Is(err, errPlayerReplaced) && ctx.Err() == nil {
		next, werr := m.waitGen(ctx, gen)
		if werr != nil {
			return used, werr
		}
		used, err = m.run(ctx, gen, next, fn)
	}
	if errors.Is(err, errPlayerReplaced) {
		err = ctx.Err()
	}
	return used, err
}

// errPlayerReplaced is a stream that was waiting for a player the session
// no longer uses (renewPlayer, swapPlayer): it starts over on the current one.
var errPlayerReplaced = errors.New("the player was replaced while the request waited for it")

// requestScope is one protocol request, whose steps run as separate Do
// calls: the login they belong to, and the writes Spotify applied.
type requestScope struct {
	mu      sync.Mutex
	set     bool
	gen     uint64
	applied []string
}

type requestScopeKey struct{}

func scopeOf(ctx context.Context) *requestScope {
	scope, _ := ctx.Value(requestScopeKey{}).(*requestScope)
	return scope
}

// pinned returns the request's login generation, or 0 before its first step.
func (r *requestScope) pinned() uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.gen
}

// pin returns the pinned generation, pinning gen if there is none yet.
func (r *requestScope) pin(gen uint64) uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.set {
		r.set, r.gen = true, gen
	}
	return r.gen
}

func (r *requestScope) noteApplied(what string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.applied = append(r.applied, what)
}

func (r *requestScope) refineApplied(old, refined string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, what := range r.applied {
		if what == old {
			r.applied[i] = refined
			return
		}
	}
}

// appliedWrite describes the applied writes ("" if none).
func (r *requestScope) appliedWrite() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.Join(r.applied, " and ")
}

// WithRequestScope marks ctx as one protocol request: every Do under it runs
// on the login its first Do ran on, or fails with errLoginChanged.
func WithRequestScope(ctx context.Context) context.Context {
	return context.WithValue(ctx, requestScopeKey{}, &requestScope{})
}

// errLoginChanged fails a request whose login ended (logout, or a login as
// someone else) while it waited for a session.
var errLoginChanged = errors.New("the Spotify login changed while the request was waiting")

// isKeyTimeout reports whether err is an audio key that did not come in time
// (go-librespot's player wraps every key failure in this message).
func isKeyTimeout(err error) bool {
	return err != nil && errors.Is(err, context.DeadlineExceeded) &&
		strings.Contains(err.Error(), "failed retrieving audio key")
}

// run calls fn on env, counting it as one of env's users so the generation is
// not closed under it. If another goroutine replaced the generation in the
// meantime, it moves to the new one of the same login; it returns the
// generation fn ran on.
//
// run returns when ctx ends even if fn does not: some of go-librespot's waits
// take no context (the login5 token refresh lock, a stream's first CDN chunk).
// fn then finishes in the background, still counted as a user. Callers must
// not read what fn writes once Do has failed.
func (m *Manager) run(ctx context.Context, gen uint64, env *Env, fn func(*Env) error) (*Env, error) {
	for {
		m.mu.Lock()
		if m.loginGen != gen {
			m.mu.Unlock()
			return env, errLoginChanged
		}
		if m.env != env {
			m.mu.Unlock()
			next, err := m.waitGen(ctx, gen)
			if err != nil {
				return env, err
			}
			env = next
			continue
		}
		env.acquire()
		m.mu.Unlock()

		done := make(chan error, 1)
		go func() {
			defer env.release()
			done <- fn(env)
		}()
		select {
		case err := <-done:
			return env, err
		case <-ctx.Done():
			// fn may have finished at the same moment (a write that was
			// applied): its answer wins over the deadline.
			select {
			case err := <-done:
				return env, err
			default:
			}
			return env, ctx.Err()
		}
	}
}

// IsPermanent reports whether err is a definitive answer that another session
// will not change (a refused or unplayable track), as opposed to a failure that
// may be caused by a dead session or connection.
func IsPermanent(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, librespot.ErrMediaRestricted) || errors.Is(err, librespot.ErrNoSupportedFormats) {
		return true
	}
	if errors.Is(err, ErrNotLoggedIn) || errors.Is(err, errLoginChanged) {
		return true
	}
	var coded *CodedError
	if errors.As(err, &coded) {
		return true
	}
	var limited *spclient.RateLimitedError
	if errors.As(err, &limited) {
		return true
	}
	var keyErr *audio.KeyProviderError
	if errors.As(err, &keyErr) {
		return true
	}
	if IsUnsupported(err) || IsBadInput(err) {
		return true
	}
	var fe *finalError
	if errors.As(err, &fe) {
		return true
	}
	var cre *spclient.ContextResolveError
	if errors.As(err, &cre) && cre.IsAccessDenied() {
		return true
	}
	// A 4xx from the backend is the backend's final answer (a missing playlist,
	// a refused collection set); recreating the session would not change it.
	var statusErr *spclient.StatusError
	if errors.As(err, &statusErr) && isClientStatus(statusErr.StatusCode) {
		return true
	}
	var httpErr *librespot.HTTPStatusError
	if errors.As(err, &httpErr) && isClientStatus(httpErr.StatusCode) {
		return true
	}
	return false
}

func isClientStatus(status int) bool {
	return status >= 400 && status < 500
}

// reset retires the generation using env's session so the connector builds
// the next one; after a cache change that is a later Env sharing the session.
// It does not wait: requests still using it finish on it first. It reports
// whether it replaced anything (another request may have done it already).
func (m *Manager) reset(env *Env) bool {
	m.mu.Lock()
	cur := m.env
	if !sameSession(cur, env) {
		m.mu.Unlock()
		return false
	}
	m.env = nil
	m.state = StateConnecting
	m.lastErr = ""
	m.lastFailure = nil
	close(m.invalidate)
	m.invalidate = make(chan struct{})
	m.retireLocked(cur)
	m.mu.Unlock()
	m.log.Infof("Spotify session closed")
	return true
}

// openSessionFromSpotify creates one session generation from stored
// credentials, trying a few accesspoints with a short deadline each.
func (m *Manager) openSessionFromSpotify(ctx context.Context, c *creds.Credentials) (*Env, string, error) {
	client := librespot.NewHttpClient()
	// Prefer the ports a restrictive network can be expected to allow; the
	// dedicated 4070 accesspoints come last, and a dead one costs one short
	// attempt instead of the library's full handshake timeout.
	resolver := apresolve.NewApResolver(m.log, client, apresolve.AccesspointPorts(nil, true))

	opts := &session.Options{
		Log:         m.log,
		DeviceType:  devicespb.DeviceType(c.DeviceType),
		DeviceId:    c.DeviceID,
		Client:      client,
		Resolver:    resolver,
		Credentials: session.StoredCredentials{Username: c.Username, Data: c.Data},
	}

	var lastErr error
	for attempt := 1; attempt <= sessionAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, "", err
		}

		start := time.Now()
		actx, cancel := context.WithTimeout(ctx, sessionAttemptTimeout)
		sess, err := session.NewSessionFromOptions(actx, opts)
		cancel()
		if err != nil {
			lastErr = err
			m.log.WithError(err).Warnf("accesspoint attempt %d/%d failed after %s",
				attempt, sessionAttempts, time.Since(start).Round(time.Millisecond))
			continue
		}

		// Before anything starts the accesspoint's receive loop: once it runs,
		// a reconnection can hold the lock Username takes.
		username := sess.Username()

		life := &sessionLife{}
		ac := m.currentCache()
		p, err := m.newPlayer(sess, ac, life)
		if err != nil {
			sess.Close()
			return nil, "", fmt.Errorf("creating player: %w", err)
		}

		// Registered before any request can start the receive loop, which
		// drops packets nobody has registered for: the country and product
		// come right after authentication.
		account := sess.Accesspoint().Receive(ap.PacketTypeCountryCode, ap.PacketTypeProductInfo)

		m.log.Infof("Spotify session created in %s (username %s)",
			time.Since(start).Round(time.Millisecond), username)
		return &Env{Session: sess, Player: p, Username: username, DeviceID: c.DeviceID,
			cache: ac, life: life, account: account}, username, nil
	}

	if lastErr == nil {
		lastErr = errors.New("no accesspoint answered")
	}
	return nil, "", lastErr
}

// trackAccount keeps the account country and product type up to date from
// the accesspoint's packets (ch, Env.account) until the session closes. The
// player needs the country to apply media restrictions and alternative-track
// relinking. Values from a login that has ended are dropped. It keeps
// draining so a reconnect's packet cannot block the reader.
func (m *Manager) trackAccount(ch <-chan ap.Packet, gen uint64, life *sessionLife) {
	for pkt := range ch {
		var product string
		if pkt.Type == ap.PacketTypeCountryCode && life != nil {
			if code := string(pkt.Payload); code != "" {
				life.country.Store(code)
			}
		}
		if pkt.Type == ap.PacketTypeProductInfo && life != nil {
			if p := parseProduct(pkt.Payload); p != "" {
				life.product.Store(p)
			}
		}
		m.mu.Lock()
		if gen == m.loginGen && !m.closed {
			switch pkt.Type {
			case ap.PacketTypeCountryCode:
				if code := string(pkt.Payload); code != "" {
					m.lastCC.Store(code)
				}
			case ap.PacketTypeProductInfo:
				if product = parseProduct(pkt.Payload); product != "" {
					m.product.Store(product)
				}
			}
		}
		m.mu.Unlock()
		if product != "" {
			m.log.Infof("account product: %s", product)
		}
	}
}

// NewStream opens a decoded stream, serialising the player call because the
// library's CDN bookkeeping is not concurrency safe. A request whose context
// ends stops waiting for the player.
func (m *Manager) NewStream(ctx context.Context, env *Env, id librespot.SpotifyId, bitrate int, posMs int64) (*player.Stream, error) {
	if env.stream != nil {
		select {
		case env.stream <- struct{}{}:
			defer func() { <-env.stream }()
		case <-env.replaced:
			// The session has another player (this one is stuck in another
			// open), or was reset or logged out: start over on the current
			// one, or fail with the login.
			return nil, errPlayerReplaced
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		select {
		case <-env.replaced: // both were ready: the slot does not count
			return nil, errPlayerReplaced
		default:
		}
	}
	if hold, ok := ctx.Value(streamHoldKey{}).(*atomic.Bool); ok {
		// The open holds the player's slot (see openBounded).
		hold.Store(true)
		defer hold.Store(false)
	}
	return env.Player.NewStream(ctx, librespot.NewHttpClient(), id, bitrate, posMs)
}

// streamHoldKey marks an open's context with a flag that is set while it
// holds its player's stream slot.
type streamHoldKey struct{}

// retireLocked closes env's player and session once the requests using them
// are done, in the background: closing can wait for go-librespot's
// reconnection to an unreachable accesspoint (Accesspoint.Close waits for the
// reconnect's lock). The caller holds m.mu, so a Close that follows sees it in
// waitRetired.
func (m *Manager) retireLocked(env *Env) {
	if env == nil {
		return
	}
	env.markReplaced()
	closeFn := m.closeEnv
	if closeFn == nil {
		closeFn = closeEnv
	}
	m.retireWith(func() {
		if env.life != nil {
			env.life.users.Wait()
		} else {
			env.users.Wait()
		}
		closeFn(env)
	})
}

// retirePlayerLocked closes only env's player once its requests are done; its
// session lives on in the Env that replaced it (swapPlayer).
func (m *Manager) retirePlayerLocked(env *Env) {
	if env == nil {
		return
	}
	env.markReplaced()
	m.retireWith(func() {
		env.users.Wait()
		if env.Player != nil {
			env.Player.Close()
		}
	})
}

func (m *Manager) retireWith(work func()) {
	done := make(chan struct{})
	m.retireMu.Lock()
	pending := m.retiring[:0]
	for _, ch := range m.retiring {
		select {
		case <-ch:
		default:
			pending = append(pending, ch)
		}
	}
	m.retiring = append(pending, done)
	m.retireMu.Unlock()

	go func() {
		defer close(done)
		work()
	}()
}

// waitRetired waits up to limit for the sessions retire is closing, and
// reports whether they all closed.
func (m *Manager) waitRetired(limit time.Duration) bool {
	m.retireMu.Lock()
	pending := append([]chan struct{}(nil), m.retiring...)
	m.retireMu.Unlock()

	timer := time.NewTimer(limit)
	defer timer.Stop()
	for _, done := range pending {
		select {
		case <-done:
		case <-timer.C:
			m.log.Warnf("a Spotify session is still closing after %s; not waiting for it", limit)
			return false
		}
	}
	return true
}

// closeEnv releases a session generation. Nil parts are tolerated so tests can
// use an empty Env.
func closeEnv(env *Env) {
	if env == nil {
		return
	}
	if env.Player != nil {
		env.Player.Close()
	}
	if env.Session != nil {
		env.Session.Close()
	}
}
