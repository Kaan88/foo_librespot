package spotifyx

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"foo_librespot/bridge/internal/creds"
	"foo_librespot/bridge/internal/logging"

	librespot "github.com/devgianlu/go-librespot"
	"github.com/devgianlu/go-librespot/ap"
	"github.com/devgianlu/go-librespot/session"
)

func testCreds() *creds.Credentials {
	return &creds.Credentials{
		Version:  1,
		DeviceID: "0123456789abcdef0123456789abcdef01234567",
		Username: "tester",
		Data:     []byte{1},
		SavedAt:  time.Now(),
	}
}

func testLog() *logging.Logger { return logging.New(io.Discard, false) }

func TestStatusIsImmediateWhileConnecting(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	m := NewManagerForTest(context.Background(), testLog(), testCreds(),
		func(ctx context.Context, c *creds.Credentials) (*Env, string, error) {
			close(started)
			select {
			case <-release:
				return &Env{}, "tester", nil
			case <-ctx.Done():
				return nil, "", ctx.Err()
			}
		})
	defer m.Close()
	m.Start()
	<-started

	begin := time.Now()
	st := m.Status()
	if elapsed := time.Since(begin); elapsed > 50*time.Millisecond {
		t.Fatalf("status took %s", elapsed)
	}
	if !st.LoggedIn || st.State != StateConnecting || st.Username != "tester" {
		t.Fatalf("unexpected status %+v", st)
	}

	close(release)
	deadline := time.Now().Add(2 * time.Second)
	for m.Status().State != StateConnected {
		if time.Now().After(deadline) {
			t.Fatalf("never connected: %+v", m.Status())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestClientGivingUpDoesNotCancelCreation(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var mu sync.Mutex
	opens := 0
	m := NewManagerForTest(context.Background(), testLog(), testCreds(),
		func(ctx context.Context, c *creds.Credentials) (*Env, string, error) {
			mu.Lock()
			opens++
			mu.Unlock()
			close(started)
			select {
			case <-release:
				return &Env{}, "tester", nil
			case <-ctx.Done():
				return nil, "", ctx.Err() // must never happen: this is the manager's ctx
			}
		})
	defer m.Close()
	m.Start()
	<-started

	// A request that gives up immediately must not poison the shared creation.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := m.wait(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("wait error = %v, want deadline exceeded", err)
	}

	// A second request joins the same in-flight creation.
	got := make(chan error, 1)
	go func() {
		_, err := m.wait(context.Background())
		got <- err
	}()
	select {
	case err := <-got:
		t.Fatalf("second waiter returned early: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	if err := <-got; err != nil {
		t.Fatalf("second waiter failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if opens != 1 {
		t.Fatalf("session opened %d times, want 1 (single-flight)", opens)
	}
}

func TestConcurrentWaitersShareOneCreation(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var mu sync.Mutex
	opens := 0
	m := NewManagerForTest(context.Background(), testLog(), testCreds(),
		func(ctx context.Context, c *creds.Credentials) (*Env, string, error) {
			mu.Lock()
			opens++
			mu.Unlock()
			select {
			case <-started:
			default:
				close(started)
			}
			<-release
			return &Env{}, "tester", nil
		})
	defer m.Close()
	m.Start()
	<-started

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := m.wait(context.Background()); err != nil {
				t.Errorf("wait: %v", err)
			}
		}()
	}
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()

	mu.Lock()
	defer mu.Unlock()
	if opens != 1 {
		t.Fatalf("session opened %d times, want 1", opens)
	}
}

func TestFailedCreationFailsWaiters(t *testing.T) {
	var mu sync.Mutex
	opens := 0
	m := NewManagerForTest(context.Background(), testLog(), testCreds(),
		func(ctx context.Context, c *creds.Credentials) (*Env, string, error) {
			mu.Lock()
			opens++
			mu.Unlock()
			return nil, "", errors.New("no route to Spotify")
		})
	defer m.Close()
	m.Start()

	const want = "connecting to Spotify failed: no route to Spotify"

	// The first request may arrive while the first round is failing, or during
	// the pause before the retry; either way it must end in a clear failure.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := m.wait(ctx)
	if err == nil || !IsConnectError(err) {
		t.Fatalf("wait error = %v, want a ConnectError", err)
	}
	if err.Error() != want {
		t.Fatalf("error = %q, want %q", err, want)
	}
	st := m.Status()
	if st.State != StateError || st.LastError != want || !st.LoggedIn {
		t.Fatalf("status = %+v", st)
	}
}

func TestRetriesAfterFailure(t *testing.T) {
	var mu sync.Mutex
	opens := 0
	m := NewManagerForTest(context.Background(), testLog(), testCreds(),
		func(ctx context.Context, c *creds.Credentials) (*Env, string, error) {
			mu.Lock()
			opens++
			n := opens
			mu.Unlock()
			if n == 1 {
				return nil, "", errors.New("first round fails")
			}
			return &Env{}, "tester", nil
		})
	defer m.Close()
	m.Start()

	deadline := time.Now().Add(10 * time.Second)
	for {
		if st := m.Status(); st.State == StateConnected {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("never connected: %+v", m.Status())
		}
		time.Sleep(50 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if opens < 2 {
		t.Fatalf("opened %d times, want a retry", opens)
	}
}

func TestLibraryCacheNeedsASession(t *testing.T) {
	var opens atomic.Int32
	m := NewManagerForTest(context.Background(), testLog(), testCreds(),
		func(ctx context.Context, c *creds.Credentials) (*Env, string, error) {
			opens.Add(1)
			return nil, "", errors.New("offline")
		})
	defer m.Close()
	m.storeLibrary([]Section{{}}, m.libraryGen())
	m.Start()
	deadline := time.Now().Add(5 * time.Second)
	for opens.Load() == 0 || m.Status().State != StateError {
		if time.Now().After(deadline) {
			t.Fatalf("never failed: %+v", m.Status())
		}
		time.Sleep(5 * time.Millisecond)
	}

	// The request goes through Do (whose waitGen starts the next round after
	// an older failure), not to the 30 s cache.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if sections, err := m.Library(ctx); err == nil {
		t.Fatalf("library answered %d sections from the cache without a session", len(sections))
	}
}

func TestNoCredentialsIsNotLoggedIn(t *testing.T) {
	t.Setenv("APPDATA", t.TempDir())
	m := NewManager(context.Background(), testLog())
	m.fixedCreds = nil
	m.Start()
	if st := m.Status(); st.LoggedIn || st.State != StateError {
		t.Fatalf("status = %+v", st)
	}
	if _, err := m.wait(context.Background()); !errors.Is(err, ErrNotLoggedIn) {
		t.Fatalf("wait error = %v, want ErrNotLoggedIn", err)
	}
}

func TestCloseDuringCreationIsClean(t *testing.T) {
	started := make(chan struct{})
	var once sync.Once
	m := NewManagerForTest(context.Background(), testLog(), testCreds(),
		func(ctx context.Context, c *creds.Credentials) (*Env, string, error) {
			once.Do(func() { close(started) })
			<-ctx.Done()
			return nil, "", ctx.Err()
		})
	m.Start()
	<-started

	done := make(chan struct{})
	go func() {
		m.Close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Close blocked behind a session creation")
	}
	if st := m.Status(); st.State != StateError {
		t.Fatalf("status after Close = %+v", st)
	}
}

// newHangingCloseManager returns a connected manager whose sessions do not
// close until release is closed, as when go-librespot's Accesspoint.Close
// waits for a reconnection to an unreachable accesspoint.
func newHangingCloseManager(t *testing.T, release chan struct{}) *Manager {
	t.Helper()
	m := NewManagerForTest(context.Background(), testLog(), testCreds(),
		func(ctx context.Context, c *creds.Credentials) (*Env, string, error) {
			return &Env{}, "tester", nil
		})
	m.closeEnv = func(*Env) { <-release }
	m.Start()
	return m
}

func currentEnv(t *testing.T, m *Manager) *Env {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var env *Env
	if err := m.Do(ctx, func(e *Env) error { env = e; return nil }); err != nil {
		t.Fatalf("request: %v", err)
	}
	return env
}

func TestResetDoesNotWaitForTheOldSessionToClose(t *testing.T) {
	release := make(chan struct{})
	m := newHangingCloseManager(t, release)
	defer m.Close()
	defer close(release)

	first := currentEnv(t, m)
	done := make(chan struct{})
	go func() {
		m.reset(first)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("reset waited for the old session to close")
	}

	if second := currentEnv(t, m); second == first {
		t.Fatal("a request after the reset used the reset session")
	}
}

func TestCloseGivesUpOnASessionThatDoesNotClose(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	m := newHangingCloseManager(t, release)
	currentEnv(t, m)

	begin := time.Now()
	m.Close()
	if elapsed := time.Since(begin); elapsed > closeWait+2*time.Second {
		t.Fatalf("Close took %s with a session that does not close", elapsed)
	}
	if st := m.Status(); st.State != StateError {
		t.Fatalf("status after Close = %+v", st)
	}
}

// newRecordingManager returns a connected-on-demand manager that creates a new
// empty Env per session and reports each one it closes on closed.
func newRecordingManager(t *testing.T, creations *atomic.Int32) (*Manager, chan *Env) {
	t.Helper()
	closed := make(chan *Env, 16)
	m := NewManagerForTest(context.Background(), testLog(), testCreds(),
		func(ctx context.Context, c *creds.Credentials) (*Env, string, error) {
			if creations != nil {
				creations.Add(1)
			}
			return &Env{}, c.Username, nil
		})
	m.closeEnv = func(e *Env) { closed <- e }
	m.Start()
	return m, closed
}

func expectNotClosed(t *testing.T, closed chan *Env, within time.Duration, why string) {
	t.Helper()
	select {
	case e := <-closed:
		t.Fatalf("%s: session %p closed", why, e)
	case <-time.After(within):
	}
}

func expectClosed(t *testing.T, closed chan *Env, want *Env, why string) {
	t.Helper()
	select {
	case e := <-closed:
		if e != want {
			t.Fatalf("%s: closed %p, want %p", why, e, want)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("%s: session never closed", why)
	}
}

// A request still running at shutdown keeps its session open; Close returns
// after closeWait anyway, and the session is closed once the request ends.
func TestCloseNeverClosesASessionUnderARunningRequest(t *testing.T) {
	m, closed := newRecordingManager(t, nil)
	env := currentEnv(t, m)

	stuck := make(chan struct{})
	release := make(chan struct{})
	reqDone := make(chan error, 1)
	go func() {
		reqDone <- m.Do(context.Background(), func(*Env) error {
			close(stuck)
			<-release
			return nil
		})
	}()
	<-stuck

	closeDone := make(chan struct{})
	begin := time.Now()
	go func() {
		m.Close()
		close(closeDone)
	}()
	select {
	case <-closeDone:
	case <-time.After(closeWait + 2*time.Second):
		t.Fatal("Close waited for a running request")
	}
	if elapsed := time.Since(begin); elapsed < closeWait/2 {
		t.Fatalf("Close returned after %s without waiting for the session", elapsed)
	}
	expectNotClosed(t, closed, 50*time.Millisecond, "while a request used it")

	close(release)
	if err := <-reqDone; err != nil {
		t.Fatalf("request: %v", err)
	}
	expectClosed(t, closed, env, "after the request ended")
}

// Requests arriving after Close fail at once instead of waiting.
func TestRequestsAfterCloseFail(t *testing.T) {
	m, _ := newRecordingManager(t, nil)
	currentEnv(t, m)
	m.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	called := false
	err := m.Do(ctx, func(*Env) error { called = true; return nil })
	if called || !IsConnectError(err) || ctx.Err() != nil {
		t.Fatalf("Do after Close: called=%v err=%v", called, err)
	}
}

// Work a request leaves running (as openBounded does when its deadline passes
// first) keeps the generation open until it ends.
func TestRetireWaitsForWorkARequestLeftRunning(t *testing.T) {
	m, closed := newRecordingManager(t, nil)
	defer m.Close()

	release := make(chan struct{})
	var env *Env
	err := m.Do(context.Background(), func(e *Env) error {
		env = e
		e.acquire()
		go func() {
			defer e.release()
			<-release
		}()
		return nil
	})
	if err != nil {
		t.Fatalf("request: %v", err)
	}

	m.reset(env)
	expectNotClosed(t, closed, 100*time.Millisecond, "while left-over work used it")
	close(release)
	expectClosed(t, closed, env, "after the left-over work ended")
}

func TestLogoutDoesNotWaitForAHangingClose(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	m := newHangingCloseManager(t, release)
	defer m.Close()
	currentEnv(t, m)

	done := make(chan error, 1)
	go func() { done <- m.Logout() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Logout: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Logout waited for the old session to close")
	}
	if st := m.Status(); st.LoggedIn || st.State != StateError {
		t.Fatalf("status after Logout = %+v", st)
	}
}

// A request whose retry would land on another account's session fails
// instead of running as that account.
func TestRequestDoesNotMoveToAnotherLogin(t *testing.T) {
	m, _ := newRecordingManager(t, nil)
	defer m.Close()
	currentEnv(t, m)

	other := testCreds()
	other.Username = "someone-else"
	var users []string
	err := m.Do(context.Background(), func(e *Env) error {
		users = append(users, m.Status().Username)
		if len(users) == 1 {
			if err := m.Logout(); err != nil {
				t.Errorf("Logout: %v", err)
			}
			m.mu.Lock()
			m.loginLocked(other)
			m.mu.Unlock()
			return errors.New("connection reset")
		}
		return nil
	})
	if !errors.Is(err, errLoginChanged) {
		t.Fatalf("err = %v, want errLoginChanged", err)
	}
	if len(users) != 1 {
		t.Fatalf("request ran %d times (as %v), want once", len(users), users)
	}
	if !IsPermanent(err) {
		t.Fatal("errLoginChanged is not permanent")
	}
}

func TestIsKeyTimeout(t *testing.T) {
	// The chain go-librespot v0.10.8 builds: player.NewStream wraps the key
	// provider's error.
	chain := fmt.Errorf("failed retrieving audio key: %w",
		fmt.Errorf("aes key request timed out: %w", context.DeadlineExceeded))
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"key timeout", chain, true},
		{"key timeout wrapped again", fmt.Errorf("opening track: %w", chain), true},
		{"other deadline", fmt.Errorf("metadata: %w", context.DeadlineExceeded), false},
		{"key failure without deadline", errors.New("failed retrieving audio key: refused"), false},
		{"cancelled", fmt.Errorf("failed retrieving audio key: %w", context.Canceled), false},
		{"nil", nil, false},
	}
	for _, c := range cases {
		if got := isKeyTimeout(c.err); got != c.want {
			t.Errorf("%s: isKeyTimeout = %v, want %v", c.name, got, c.want)
		}
	}
}

// An audio key timeout is returned at once, without a retry (go-librespot
// already retried), and the session is replaced for the next request.
func TestKeyTimeoutReplacesTheSessionWithoutRetrying(t *testing.T) {
	var creations atomic.Int32
	m, _ := newRecordingManager(t, &creations)
	defer m.Close()
	first := currentEnv(t, m)

	keyTimeout := fmt.Errorf("failed retrieving audio key: %w",
		fmt.Errorf("aes key request timed out: %w", context.DeadlineExceeded))
	calls := 0
	err := m.Do(context.Background(), func(*Env) error {
		calls++
		return keyTimeout
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want the key timeout", err)
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want 1 (no retry)", calls)
	}
	if next := currentEnv(t, m); next == first {
		t.Fatal("the next request still used the session that timed out")
	}
	if n := creations.Load(); n != 2 {
		t.Fatalf("creations = %d, want 2", n)
	}
}

// Country and product packets count for the login they came with only.
func TestTrackAccountIgnoresAnEndedLogin(t *testing.T) {
	m := NewManagerForTest(context.Background(), testLog(), testCreds(), nil)
	product := []byte("<products><product><type>premium</type></product></products>")

	send := func(gen uint64, country string) {
		ch := make(chan ap.Packet, 2)
		ch <- ap.Packet{Type: ap.PacketTypeCountryCode, Payload: []byte(country)}
		ch <- ap.Packet{Type: ap.PacketTypeProductInfo, Payload: product}
		close(ch)
		m.trackAccount(ch, gen, nil)
	}

	m.mu.Lock()
	m.loginGen = 2
	m.mu.Unlock()
	send(1, "SE")
	if m.Country() != "" || m.Product() != "" {
		t.Fatalf("an ended login set country %q, product %q", m.Country(), m.Product())
	}
	send(2, "DE")
	if m.Country() != "DE" || m.Product() != "premium" {
		t.Fatalf("country %q, product %q; want DE, premium", m.Country(), m.Product())
	}
}

// newSessionManager is newRecordingManager with sessions that can carry a
// real player (an empty go-librespot session is enough to build one), so
// swapPlayer and the cache paths run for real.
func newSessionManager(t *testing.T, creations *atomic.Int32, gate chan struct{}) (*Manager, chan *Env) {
	t.Helper()
	closed := make(chan *Env, 16)
	m := NewManagerForTest(context.Background(), testLog(), testCreds(),
		func(ctx context.Context, c *creds.Credentials) (*Env, string, error) {
			if creations != nil {
				creations.Add(1)
			}
			if gate != nil {
				<-gate
			}
			return &Env{Session: &session.Session{}}, c.Username, nil
		})
	m.SetCacheDir(t.TempDir())
	m.closeEnv = func(e *Env) {
		// The session is an empty stand-in, but the player is real.
		if e.Player != nil {
			e.Player.Close()
		}
		closed <- e
	}
	m.Start()
	return m, closed
}

// A cache change gives the session a new player in a new Env. The session is
// closed only once requests on both are done, and a reset through the old Env
// (an audio key that timed out there) still replaces the session.
func TestSwapPlayerSharesTheSessionAndResetStillReplacesIt(t *testing.T) {
	var creations atomic.Int32
	m, closed := newSessionManager(t, &creations, nil)
	defer m.Close()
	first := currentEnv(t, m)

	stuck := make(chan struct{})
	release := make(chan struct{})
	reqDone := make(chan error, 1)
	go func() {
		reqDone <- m.Do(context.Background(), func(*Env) error {
			close(stuck)
			<-release
			return nil
		})
	}()
	<-stuck

	if err := m.ConfigureCache(context.Background(), 1); err != nil {
		t.Fatalf("ConfigureCache: %v", err)
	}
	swapped := currentEnv(t, m)
	if swapped == first || swapped.Session != first.Session || swapped.cache == nil {
		t.Fatalf("swap did not give the session a new player with the cache")
	}

	m.reset(first)
	expectNotClosed(t, closed, 100*time.Millisecond, "while a request on the old player ran")
	if next := currentEnv(t, m); next.Session == first.Session {
		t.Fatal("reset through the old Env left the session in place")
	}
	close(release)
	if err := <-reqDone; err != nil {
		t.Fatalf("request: %v", err)
	}
	expectClosed(t, closed, swapped, "after the request ended")
	if n := creations.Load(); n != 2 {
		t.Fatalf("creations = %d, want 2", n)
	}
}

// A cache change during session creation is applied before the session is
// published: no request sees a player with the old cache.
func TestCacheChangeDuringCreationIsAppliedBeforePublishing(t *testing.T) {
	gate := make(chan struct{})
	m, _ := newSessionManager(t, nil, gate)
	defer m.Close()

	if err := m.ConfigureCache(context.Background(), 1); err != nil {
		t.Fatalf("ConfigureCache: %v", err)
	}
	close(gate)
	env := currentEnv(t, m)
	if env.cache == nil || env.cache != m.currentCache() {
		t.Fatal("the new session was published with the old cache")
	}
}

// A request returns at its deadline even when the library ignores it (the
// login5 token lock, a stalled CDN chunk); the session stays open until the
// work ends.
func TestRequestReturnsAtItsDeadline(t *testing.T) {
	m, closed := newRecordingManager(t, nil)
	env := currentEnv(t, m)

	release := make(chan struct{})
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	begin := time.Now()
	err := m.Do(ctx, func(*Env) error {
		<-release // ignores ctx
		return nil
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want the deadline", err)
	}
	if elapsed := time.Since(begin); elapsed > time.Second {
		t.Fatalf("Do returned after %s", elapsed)
	}

	m.reset(env)
	expectNotClosed(t, closed, 100*time.Millisecond, "while the abandoned work ran")
	close(release)
	expectClosed(t, closed, env, "after the abandoned work ended")
	m.Close()
}

// The steps of one protocol request stay on one login.
func TestRequestScopeKeepsLaterStepsOnTheSameLogin(t *testing.T) {
	m, _ := newRecordingManager(t, nil)
	defer m.Close()
	ctx := WithRequestScope(context.Background())

	if err := m.Do(ctx, func(*Env) error { return nil }); err != nil {
		t.Fatalf("first step: %v", err)
	}
	if err := m.Logout(); err != nil {
		t.Fatalf("Logout: %v", err)
	}
	other := testCreds()
	other.Username = "someone-else"
	m.mu.Lock()
	m.loginLocked(other)
	m.mu.Unlock()
	currentEnv(t, m) // the new login is connected

	called := false
	err := m.Do(ctx, func(*Env) error { called = true; return nil })
	if called || !errors.Is(err, errLoginChanged) {
		t.Fatalf("second step: called=%v err=%v, want errLoginChanged", called, err)
	}
	// A new request is free to use the new login.
	if err := m.Do(WithRequestScope(context.Background()), func(*Env) error { return nil }); err != nil {
		t.Fatalf("new request: %v", err)
	}
}

// A key timeout on the retry also replaces the session.
func TestKeyTimeoutOnTheRetryReplacesTheSession(t *testing.T) {
	var creations atomic.Int32
	m, _ := newRecordingManager(t, &creations)
	defer m.Close()
	currentEnv(t, m)

	keyTimeout := fmt.Errorf("failed retrieving audio key: %w",
		fmt.Errorf("aes key request timed out: %w", context.DeadlineExceeded))
	var used []*Env
	err := m.Do(context.Background(), func(e *Env) error {
		used = append(used, e)
		if len(used) == 1 {
			return errors.New("connection reset")
		}
		return keyTimeout
	})
	if !isKeyTimeout(err) || len(used) != 2 {
		t.Fatalf("err = %v after %d calls, want the key timeout after 2", err, len(used))
	}
	if next := currentEnv(t, m); next == used[1] {
		t.Fatal("the session the retry timed out on is still current")
	}
	if n := creations.Load(); n != 3 {
		t.Fatalf("creations = %d, want 3", n)
	}
}

// An open waiting for a player busy with another open stops at its deadline.
func TestNewStreamStopsWaitingAtTheDeadline(t *testing.T) {
	m := NewManagerForTest(context.Background(), testLog(), testCreds(), nil)
	env := &Env{}
	env.prepare()
	env.stream <- struct{}{} // another open holds the player

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := m.NewStream(ctx, env, librespot.SpotifyId{}, 320, 0)
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want the deadline", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("NewStream kept waiting for the player")
	}
}

// Logout deletes the stored login, also one saved by a "login" since the
// bridge logged in, and the bridge does not log itself back in.
func TestLogoutDeletesTheCurrentLoginFile(t *testing.T) {
	t.Setenv("APPDATA", t.TempDir())
	first := testCreds()
	if err := first.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}
	m := NewManagerForTest(context.Background(), testLog(), nil,
		func(ctx context.Context, c *creds.Credentials) (*Env, string, error) {
			return &Env{}, c.Username, nil
		})
	m.closeEnv = func(*Env) {}
	defer m.Close()
	m.Start()
	currentEnv(t, m)

	again := testCreds()
	again.Data = []byte{2}
	if err := again.Save(); err != nil { // "Log in..." again while logged in
		t.Fatalf("Save: %v", err)
	}
	if err := m.Logout(); err != nil {
		t.Fatalf("Logout: %v", err)
	}
	if _, err := creds.Load(); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("credentials file after Logout: %v, want it deleted", err)
	}
	time.Sleep(credsRecheckInterval + 100*time.Millisecond)
	if st := m.Status(); st.LoggedIn {
		t.Fatalf("logged back in after Logout: %+v", st)
	}
}

// The logout deletes only a login saved before it began, and an already
// deleted file is no error.
func TestRemoveSavedBeforeKeepsANewerLogin(t *testing.T) {
	t.Setenv("APPDATA", t.TempDir())
	if err := testCreds().Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}
	time.Sleep(20 * time.Millisecond)
	began := time.Now()
	time.Sleep(20 * time.Millisecond)
	newer := testCreds()
	newer.Username = "someone-else"
	if err := newer.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}
	removed, err := creds.RemoveSavedBefore(began)
	if !errors.Is(err, creds.ErrSavedLater) || removed {
		t.Fatalf("RemoveSavedBefore = %v, %v; want the newer login kept", removed, err)
	}
	if c, err := creds.Load(); err != nil || c.Username != "someone-else" {
		t.Fatalf("after: %+v, %v", c, err)
	}
	if removed, err := creds.RemoveSavedBefore(time.Now()); err != nil || !removed {
		t.Fatalf("RemoveSavedBefore of an older login = %v, %v", removed, err)
	}
	if removed, err := creds.RemoveSavedBefore(time.Now()); err != nil || removed {
		t.Fatalf("RemoveSavedBefore without a file = %v, %v", removed, err)
	}
}

// A later step of a request whose login ended fails at once, instead of
// waiting for the next login's session (which may never come).
func TestRequestScopeFailsBeforeWaitingForTheNextLogin(t *testing.T) {
	gate := make(chan struct{})
	var creations atomic.Int32
	m := NewManagerForTest(context.Background(), testLog(), testCreds(),
		func(ctx context.Context, c *creds.Credentials) (*Env, string, error) {
			if creations.Add(1) > 1 {
				select { // the next login hangs
				case <-gate:
				case <-ctx.Done():
					return nil, "", ctx.Err()
				}
			}
			return &Env{}, c.Username, nil
		})
	m.closeEnv = func(*Env) {}
	defer m.Close()
	defer close(gate)
	m.Start()
	ctx := WithRequestScope(context.Background())
	if err := m.Do(ctx, func(*Env) error { return nil }); err != nil {
		t.Fatalf("first step: %v", err)
	}
	if err := m.Logout(); err != nil {
		t.Fatalf("Logout: %v", err)
	}
	other := testCreds()
	other.Username = "someone-else"
	m.mu.Lock()
	m.loginLocked(other)
	m.mu.Unlock()

	stepCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	begin := time.Now()
	err := m.Do(stepCtx, func(*Env) error { return nil })
	if !errors.Is(err, errLoginChanged) {
		t.Fatalf("second step: %v, want errLoginChanged", err)
	}
	if elapsed := time.Since(begin); elapsed > 500*time.Millisecond {
		t.Fatalf("second step waited %s for the next login", elapsed)
	}
}

// A request that fails after Spotify applied its write says so, so nobody
// sends it again, and the library is reloaded.
func TestFailureAfterAnAppliedWriteIsReportedAsPartial(t *testing.T) {
	m, _ := newRecordingManager(t, nil)
	defer m.Close()
	currentEnv(t, m)
	libBefore := m.libraryGen()

	ctx, cancel := context.WithTimeout(WithRequestScope(context.Background()), 100*time.Millisecond)
	defer cancel()
	release := make(chan struct{})
	defer close(release)
	err := m.Do(ctx, func(*Env) error {
		m.noteApplied(ctx, "the playlist was created")
		<-release // the follow-up step stalls past the deadline
		return nil
	})
	var partial *PartialWriteError
	if !errors.As(err, &partial) {
		t.Fatalf("err = %v, want a PartialWriteError", err)
	}
	if want := "the playlist was created, but then the request ran out of time; reload the library before trying again"; err.Error() != want {
		t.Fatalf("message %q, want %q", err.Error(), want)
	}
	if _, ok := TimeoutMessage(err); ok {
		t.Fatal("a partial write is reported as a plain timeout")
	}
	if m.libraryGen() == libBefore {
		t.Fatal("the library was not invalidated")
	}
}

// renewPlayer gives the current session a new player, and the session stays.
func TestRenewPlayerReplacesOnlyTheCurrentPlayer(t *testing.T) {
	var creations atomic.Int32
	m, closed := newSessionManager(t, &creations, nil)
	defer m.Close()
	if err := m.ConfigureCache(context.Background(), 1); err != nil {
		t.Fatalf("ConfigureCache: %v", err)
	}
	env := currentEnv(t, m)

	m.renewPlayer(env)
	next := currentEnv(t, m)
	if next == env || next.Session != env.Session || next.Player == env.Player || next.cache != env.cache {
		t.Fatal("renewPlayer did not install a new player on the same session and cache")
	}
	m.renewPlayer(env) // no longer current: nothing happens
	if currentEnv(t, m) != next {
		t.Fatal("renewPlayer replaced a player it was not asked about")
	}
	expectNotClosed(t, closed, 50*time.Millisecond, "the session after a player renewal")
	if n := creations.Load(); n != 1 {
		t.Fatalf("creations = %d, want 1", n)
	}
}

// Logout forgets artist pages: their top tracks follow the account's country.
func TestLogoutForgetsArtistPages(t *testing.T) {
	m, _ := newRecordingManager(t, nil)
	defer m.Close()
	m.artistPages.put("spotify:artist:x", &ArtistPage{})
	if err := m.Logout(); err != nil {
		t.Fatalf("Logout: %v", err)
	}
	if _, ok := m.artistPages.get("spotify:artist:x"); ok {
		t.Fatal("an artist page survived Logout")
	}
}

// Clearing deletes the files inside the cache's folders and the folders.
func TestClearCacheDeletesNestedFiles(t *testing.T) {
	m := NewManagerForTest(context.Background(), testLog(), testCreds(), nil)
	dir := t.TempDir()
	m.SetCacheDir(dir)
	if err := m.ConfigureCache(context.Background(), 1); err != nil {
		t.Fatalf("ConfigureCache: %v", err)
	}
	sub := dir + `\audio\ab`
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sub+`\cdef`, make([]byte, 1000), 0o600); err != nil {
		t.Fatal(err)
	}
	if info := m.CacheSettings(context.Background(), true); info.Bytes != 1000 {
		t.Fatalf("size before clearing = %d", info.Bytes)
	}
	if err := m.ClearCache(context.Background()); err != nil {
		t.Fatalf("ClearCache: %v", err)
	}
	if _, err := os.Stat(sub); !os.IsNotExist(err) {
		t.Fatal("a cache folder survived clearing")
	}
	if m.currentCache() == nil {
		t.Fatal("the cache was not rebuilt after clearing")
	}
}

// After an old failure, a request starts the next round at once instead of
// leaving it to the retry backoff, and waits for it.
func TestRequestAfterAFailureStartsTheNextRound(t *testing.T) {
	var creations atomic.Int32
	m := NewManagerForTest(context.Background(), testLog(), testCreds(),
		func(ctx context.Context, c *creds.Credentials) (*Env, string, error) {
			if creations.Add(1) == 1 {
				return nil, "", errors.New("no route to Spotify")
			}
			return &Env{}, c.Username, nil // the network is back
		})
	defer m.Close()
	m.Start()
	deadline := time.Now().Add(2 * time.Second)
	for m.Status().State != StateError {
		if time.Now().After(deadline) {
			t.Fatal("the first round never failed")
		}
		time.Sleep(5 * time.Millisecond)
	}
	// Pretend the failure is old and the backoff long, as after an outage
	// of several minutes.
	m.mu.Lock()
	m.lastFailureAt = time.Now().Add(-retryMax)
	m.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), retryBase/2)
	defer cancel()
	if env, err := m.wait(ctx); err != nil || env == nil {
		t.Fatalf("wait: %v, want the session of the round it started (backoff is %s)", err, retryBase)
	}
	if n := creations.Load(); n != 2 {
		t.Fatalf("creations = %d, want 2", n)
	}
}

// A round the request started that fails too is reported, not waited out;
// a refused login (bad credentials, no Premium) starts no round at all.
func TestRequestAfterAFailureReportsTheNextFailure(t *testing.T) {
	var creations atomic.Int32
	m := NewManagerForTest(context.Background(), testLog(), testCreds(),
		func(ctx context.Context, c *creds.Credentials) (*Env, string, error) {
			creations.Add(1)
			return nil, "", errors.New("no route to Spotify")
		})
	defer m.Close()
	m.Start()
	deadline := time.Now().Add(2 * time.Second)
	for m.Status().State != StateError {
		if time.Now().After(deadline) {
			t.Fatal("the first round never failed")
		}
		time.Sleep(5 * time.Millisecond)
	}
	m.mu.Lock()
	m.lastFailureAt = time.Now().Add(-retryMax)
	m.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), retryBase/2)
	defer cancel()
	if _, err := m.wait(ctx); !IsConnectError(err) {
		t.Fatalf("wait: %v, want the new round's failure", err)
	}
	if n := creations.Load(); n != 2 {
		t.Fatalf("creations = %d, want 2", n)
	}

	m.mu.Lock()
	m.lastFailureAt = time.Now().Add(-retryMax)
	m.lastErrCode = "premium_required"
	m.mu.Unlock()
	if _, err := m.wait(context.Background()); !IsConnectError(err) {
		t.Fatalf("wait: %v, want the refusal", err)
	}
	time.Sleep(200 * time.Millisecond)
	if n := creations.Load(); n != 2 {
		t.Fatalf("a refused login was tried again on a request (creations = %d)", n)
	}
}

// Requests waiting together after an old failure start one round, not one
// each; and a request after a reset leaves no kick behind to skip the
// backoff of a failing reconnect.
func TestKicksDoNotSkipTheBackoff(t *testing.T) {
	var creations atomic.Int32
	m := NewManagerForTest(context.Background(), testLog(), testCreds(),
		func(ctx context.Context, c *creds.Credentials) (*Env, string, error) {
			creations.Add(1)
			return nil, "", errors.New("no route to Spotify")
		})
	defer m.Close()
	m.Start()
	deadline := time.Now().Add(2 * time.Second)
	for m.Status().State != StateError {
		if time.Now().After(deadline) {
			t.Fatal("the first round never failed")
		}
		time.Sleep(5 * time.Millisecond)
	}
	m.mu.Lock()
	m.lastFailureAt = time.Now().Add(-retryMax)
	m.mu.Unlock()
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), retryBase/2)
			defer cancel()
			_, _ = m.wait(ctx)
		}()
	}
	wg.Wait()
	time.Sleep(300 * time.Millisecond) // well inside the next backoff
	if n := creations.Load(); n != 2 {
		t.Fatalf("creations = %d, want 2 (one round for all the waiting requests)", n)
	}
}

func TestNoKickLeftAfterAReset(t *testing.T) {
	var creations atomic.Int32
	m := NewManagerForTest(context.Background(), testLog(), testCreds(),
		func(ctx context.Context, c *creds.Credentials) (*Env, string, error) {
			if creations.Add(1) == 1 {
				return &Env{}, c.Username, nil
			}
			return nil, "", errors.New("Spotify refused the login")
		})
	m.closeEnv = func(*Env) {}
	defer m.Close()
	env := currentEnv(t, m)
	m.reset(env)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := m.wait(ctx); !IsConnectError(err) {
		t.Fatalf("wait: %v, want the reconnect's failure", err)
	}
	time.Sleep(retryBase / 2)
	if n := creations.Load(); n != 2 {
		t.Fatalf("creations = %d within half a backoff of a failed reconnect, want 2", n)
	}
}

// A request waiting for its login's session creation fails as soon as that
// login ends, even when the creation itself ignores its context, and never
// runs on the next login's session: a first request, with and without a
// request scope (pinned while it waits).
func TestWaitingRequestFailsWhenItsLoginEnds(t *testing.T) {
	for _, scoped := range []bool{false, true} {
		gate := make(chan struct{})
		var creations atomic.Int32
		m := NewManagerForTest(context.Background(), testLog(), testCreds(),
			func(ctx context.Context, c *creds.Credentials) (*Env, string, error) {
				if creations.Add(1) == 1 {
					<-gate // the first login's creation hangs, deaf to ctx
				}
				return &Env{}, c.Username, nil
			})
		m.closeEnv = func(*Env) {}
		m.Start()

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		if scoped {
			ctx = WithRequestScope(ctx)
		}
		ran := make(chan struct{}, 1)
		result := make(chan error, 1)
		go func() {
			result <- m.Do(ctx, func(*Env) error { ran <- struct{}{}; return nil })
		}()
		deadline := time.Now().Add(2 * time.Second)
		for creations.Load() == 0 {
			if time.Now().After(deadline) {
				t.Fatal("no creation started")
			}
			time.Sleep(5 * time.Millisecond)
		}
		time.Sleep(30 * time.Millisecond) // the request is waiting now
		if err := m.Logout(); err != nil {
			t.Fatalf("Logout: %v", err)
		}
		other := testCreds()
		other.Username = "someone-else"
		m.mu.Lock()
		m.loginLocked(other)
		m.mu.Unlock()

		select {
		case err := <-result:
			if !errors.Is(err, errLoginChanged) {
				t.Fatalf("scoped=%v: %v, want errLoginChanged", scoped, err)
			}
		case <-time.After(500 * time.Millisecond):
			t.Fatalf("scoped=%v: the request kept waiting after its login ended", scoped)
		}
		select {
		case <-ran:
			t.Fatalf("scoped=%v: the request ran on the next login's session", scoped)
		default:
		}
		cancel()
		close(gate)
		m.Close()
	}
}

// A request pinned by a successful first step, whose next step waits for a
// reconnect (deaf to its context) when its login ends, fails at once and
// never runs on the next login's session.
func TestPinnedRequestFailsWhenItsLoginEndsDuringAReconnect(t *testing.T) {
	gate := make(chan struct{})
	reconnecting := make(chan struct{})
	var creations atomic.Int32
	m := NewManagerForTest(context.Background(), testLog(), testCreds(),
		func(ctx context.Context, c *creds.Credentials) (*Env, string, error) {
			if creations.Add(1) == 2 {
				close(reconnecting)
				<-gate // the reconnect hangs, deaf to ctx
			}
			return &Env{}, c.Username, nil
		})
	m.closeEnv = func(*Env) {}
	defer m.Close()
	defer close(gate)
	ctx, cancel := context.WithTimeout(WithRequestScope(context.Background()), 2*time.Second)
	defer cancel()
	var first *Env
	if err := m.Do(ctx, func(e *Env) error { first = e; return nil }); err != nil {
		t.Fatalf("first step: %v", err)
	}
	m.reset(first)
	<-reconnecting

	ran := make(chan struct{}, 1)
	result := make(chan error, 1)
	go func() { result <- m.Do(ctx, func(*Env) error { ran <- struct{}{}; return nil }) }()
	time.Sleep(30 * time.Millisecond) // the second step waits for the reconnect
	if err := m.Logout(); err != nil {
		t.Fatalf("Logout: %v", err)
	}
	other := testCreds()
	other.Username = "someone-else"
	m.mu.Lock()
	m.loginLocked(other)
	m.mu.Unlock()
	select {
	case err := <-result:
		if !errors.Is(err, errLoginChanged) {
			t.Fatalf("second step: %v, want errLoginChanged", err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("the second step kept waiting after its login ended")
	}
	select {
	case <-ran:
		t.Fatal("the second step ran on the next login's session")
	default:
	}
}

// A request that fails after one of its writes was applied is not sent again
// (that would apply the write twice), and says what was applied.
func TestFailureAfterAnAppliedWriteIsNotRetried(t *testing.T) {
	var creations atomic.Int32
	m, _ := newRecordingManager(t, &creations)
	defer m.Close()
	currentEnv(t, m)
	var calls atomic.Int32
	err := m.Do(WithRequestScope(context.Background()), func(*Env) error {
		calls.Add(1)
		m.noteApplied(context.Background(), "ignored") // no scope: only invalidates
		return errors.New("connection reset by peer")
	})
	if err == nil || calls.Load() != 2 {
		t.Fatalf("without an applied write: err %v, calls %d, want a retry", err, calls.Load())
	}

	calls.Store(0)
	ctx := WithRequestScope(context.Background())
	err = m.Do(ctx, func(*Env) error {
		calls.Add(1)
		m.noteApplied(ctx, "the artists were followed")
		m.noteApplied(ctx, appliedCreate)
		refineApplied(ctx, appliedCreate, "the playlist spotify:playlist:x was created")
		return errors.New("connection reset by peer")
	})
	if calls.Load() != 1 {
		t.Fatalf("calls = %d: a partly applied request was sent again", calls.Load())
	}
	want := "the artists were followed and the playlist spotify:playlist:x was created, but then the request failed: connection reset by peer; reload the library before trying again"
	if err == nil || err.Error() != want {
		t.Fatalf("message %v, want %q", err, want)
	}
}

// An open waiting for a player that renewPlayer replaced moves to the new
// player, instead of waiting behind the stalled open until its deadline.
func TestQueuedOpenMovesToTheRenewedPlayer(t *testing.T) {
	var creations atomic.Int32
	m, _ := newSessionManager(t, &creations, nil)
	defer m.Close()
	env := currentEnv(t, m)
	env.stream <- struct{}{} // a stalled open holds the slot
	defer func() { <-env.stream }()

	waited := make(chan error, 1)
	go func() {
		_, err := m.NewStream(context.Background(), env, librespot.SpotifyId{}, 320, 0)
		waited <- err
	}()
	time.Sleep(30 * time.Millisecond)
	m.renewPlayer(env)
	select {
	case err := <-waited:
		if !errors.Is(err, errPlayerReplaced) {
			t.Fatalf("NewStream: %v, want errPlayerReplaced", err)
		}
	case <-time.After(time.Second):
		t.Fatal("a queued open kept waiting for the replaced player")
	}

	if n := creations.Load(); n != 1 {
		t.Fatalf("creations = %d: the session was replaced", n)
	}
}

// One request across a replacement: queued on a player's slot when the
// player is renewed or the session reset, it runs again on the current Env.
func TestQueuedRequestRunsAgainOnTheCurrentEnv(t *testing.T) {
	for _, how := range []string{"renew", "reset"} {
		var creations atomic.Int32
		m, _ := newSessionManager(t, &creations, nil)
		old := currentEnv(t, m)
		old.stream <- struct{}{} // a stalled open holds the slot

		waiting := make(chan struct{})
		var envs []*Env
		result := make(chan error, 1)
		go func() {
			result <- m.Do(context.Background(), func(e *Env) error {
				envs = append(envs, e)
				if len(envs) > 1 {
					return nil // the real player has no session to stream from
				}
				close(waiting)
				_, err := m.NewStream(context.Background(), e, librespot.SpotifyId{}, 320, 0)
				return err
			})
		}()
		<-waiting
		time.Sleep(20 * time.Millisecond) // into NewStream's wait
		if how == "renew" {
			m.renewPlayer(old)
		} else {
			m.reset(old)
		}
		select {
		case err := <-result:
			if err != nil {
				t.Fatalf("%s: Do: %v", how, err)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("%s: the queued request kept waiting for the old player", how)
		}
		current := currentEnv(t, m)
		if len(envs) != 2 || envs[0] != old || envs[1] != current || current == old {
			t.Fatalf("%s: ran on %d Envs; want the old one, then the current one", how, len(envs))
		}
		want := int32(1)
		if how == "reset" {
			want = 2
		}
		if n := creations.Load(); n != want {
			t.Fatalf("%s: creations = %d, want %d", how, n, want)
		}
		<-old.stream
		m.Close()
	}
}

// An artist page built for a login that ended is not cached.
func TestArtistPageOfAnEndedLoginIsNotCached(t *testing.T) {
	m, _ := newRecordingManager(t, nil)
	defer m.Close()
	gen := m.currentLoginGen()
	m.putArtistPage("spotify:artist:a", &ArtistPage{}, gen)
	if _, ok := m.artistPages.get("spotify:artist:a"); !ok {
		t.Fatal("a current login's page was not cached")
	}
	m.putArtistPage("spotify:artist:b", &ArtistPage{}, gen+1)
	if _, ok := m.artistPages.get("spotify:artist:b"); ok {
		t.Fatal("another login's page was cached")
	}
}

// Each cache request gets its own outcome: a size that fails reports the
// failure, a request that ends first still has its size applied, and the
// reported limit is the requested one meanwhile.
func TestCacheRequestsGetTheirOwnOutcome(t *testing.T) {
	m := NewManagerForTest(context.Background(), testLog(), testCreds(), nil)
	defer m.Close()
	m.SetCacheDir(t.TempDir())

	gone, cancel := context.WithCancel(context.Background())
	cancel() // the client disconnected before the request was handled
	var timeout *CacheTimeoutError
	if err := m.ConfigureCache(gone, 2); err != nil && !errors.As(err, &timeout) {
		t.Fatalf("err = %v, want nil or a CacheTimeoutError", err)
	}
	if mb := m.CacheSettings(context.Background(), false).MB; mb != 2 {
		t.Fatalf("cache_mb = %d right after the request, want the requested 2", mb)
	}
	deadline := time.Now().Add(2 * time.Second)
	for m.currentCache() == nil {
		if time.Now().After(deadline) {
			t.Fatal("the size of a request that ended first was never applied")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, ok := TimeoutMessage(&CacheTimeoutError{Msg: "x"}); ok {
		t.Fatal("a cache timeout is reported as a connection timeout")
	}

	// A cache folder that cannot be created: the request that asked for
	// the size gets the error, and the limit stays what is installed.
	file := t.TempDir() + `\file`
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	m.SetCacheDir(file)
	if err := m.ConfigureCache(context.Background(), 4); err == nil {
		t.Fatal("a size whose cache could not be built reported success")
	}
	if mb := m.CacheSettings(context.Background(), false).MB; mb != 2 {
		t.Fatalf("cache_mb = %d after a failed change, want the installed 2", mb)
	}

	// The size walk stops with its request; the size is then unmeasured.
	walked := t.TempDir()
	if err := os.MkdirAll(walked+`\audio\ab`, 0o700); err != nil {
		t.Fatal(err)
	}
	m.SetCacheDir(walked)
	if info := m.CacheSettings(gone, true); info.Measured {
		t.Fatal("a size walk cut by its request reports a measured size")
	}
}

// Each clear gets the outcome of the batch that carried it out, also when a
// later batch has finished before its waiter looks.
func TestClearOutcomeIsItsOwnBatchs(t *testing.T) {
	busy := errors.New("a file is busy")
	results := []clearResult{{upTo: 2, err: busy}, {upTo: 3, err: nil}, {upTo: 5, err: busy}}
	for gen, want := range map[uint64]error{1: busy, 2: busy, 3: nil, 4: busy, 5: busy} {
		if got := clearOutcome(results, 0, gen); got != want {
			t.Errorf("clear %d: outcome %v, want %v", gen, got, want)
		}
	}
	// Batches dropped from the history: not someone else's outcome.
	if got := clearOutcome(results[1:], 2, 1); got != errClearOutcomeGone {
		t.Errorf("dropped clear: outcome %v, want errClearOutcomeGone", got)
	}

	// Through the manager: clear 1 fails on a busy file, clear 2 then
	// succeeds; clear 1's waiter, looking only now, still gets its failure.
	m := NewManagerForTest(context.Background(), testLog(), testCreds(), nil)
	defer m.Close()
	dir := t.TempDir()
	if err := os.MkdirAll(dir+`\audio\ab`, 0o700); err != nil {
		t.Fatal(err)
	}
	held := dir + `\audio\ab\cdef`
	if err := os.WriteFile(held, make([]byte, 100), 0o600); err != nil {
		t.Fatal(err)
	}
	m.SetCacheDir(dir)
	file, err := os.Open(held) // Windows: an open file cannot be deleted
	if err != nil {
		t.Fatal(err)
	}
	if err := m.ClearCache(context.Background()); err == nil {
		file.Close()
		t.Fatal("clearing a busy file reported success")
	}
	file.Close()
	if err := m.ClearCache(context.Background()); err != nil {
		t.Fatalf("second clear: %v", err)
	}
	if err := m.waitCleared(context.Background(), 1); err == nil {
		t.Fatal("clear 1 reports the success of clear 2")
	}
	if err := m.waitCleared(context.Background(), 2); err != nil {
		t.Fatalf("clear 2 reports %v", err)
	}
}

// fileLogin returns a manager logged in from the credentials file (saved
// first), with sessions that open at once.
func fileLogin(t *testing.T) *Manager {
	t.Helper()
	if err := testCreds().Save(); err != nil {
		t.Fatal(err)
	}
	m := NewManagerForTest(context.Background(), testLog(), nil,
		func(ctx context.Context, c *creds.Credentials) (*Env, string, error) {
			return &Env{}, c.Username, nil
		})
	m.closeEnv = func(*Env) {}
	m.Start()
	currentEnv(t, m)
	if !m.Status().LoggedIn {
		t.Fatal("not logged in before Logout")
	}
	return m
}

// Logout ends the login at once, even while deleting the credentials file
// has not even read it yet; a login saved after Logout returned is kept when
// the deletion goes on.
func TestLogoutDoesNotWaitForASlowCredentialsFile(t *testing.T) {
	t.Setenv("APPDATA", t.TempDir())
	savedWait, savedRemove := logoutWait, removeCredsSavedBefore
	defer func() { logoutWait, removeCredsSavedBefore = savedWait, savedRemove }()
	logoutWait = 100 * time.Millisecond
	release, finished := make(chan struct{}), make(chan error, 1)
	removeCredsSavedBefore = func(began time.Time) (bool, error) {
		<-release // a disk stalled before the file is even read
		removed, err := creds.RemoveSavedBefore(began)
		finished <- err
		return removed, err
	}
	m := fileLogin(t)
	defer m.Close()

	begin := time.Now()
	err := m.Logout()
	if err == nil || time.Since(begin) > time.Second {
		t.Fatalf("Logout = %v after %s; want an error at logoutWait", err, time.Since(begin))
	}
	if m.Status().LoggedIn {
		t.Fatal("still logged in after Logout returned")
	}
	if _, err := m.wait(context.Background()); !errors.Is(err, ErrNotLoggedIn) {
		t.Fatalf("a request after Logout: %v, want not logged in", err)
	}

	time.Sleep(20 * time.Millisecond)
	later := testCreds()
	later.Username = "someone-else"
	if err := later.Save(); err != nil { // logged in again meanwhile
		t.Fatal(err)
	}
	close(release)
	select {
	case err := <-finished:
		if !errors.Is(err, creds.ErrSavedLater) {
			t.Fatalf("the background deletion: %v, want the later login kept", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the background deletion did not finish")
	}
	if c, err := creds.Load(); err != nil || c.Username != "someone-else" {
		t.Fatalf("the login saved after Logout was deleted: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for !m.Status().LoggedIn { // and picked up
		if time.Now().After(deadline) {
			t.Fatal("the login saved after Logout was not picked up")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A login whose file could not be deleted stays logged out; a newer one is
// picked up.
func TestLogoutThatCannotDeleteStaysLoggedOut(t *testing.T) {
	t.Setenv("APPDATA", t.TempDir())
	saved := removeCredsSavedBefore
	defer func() { removeCredsSavedBefore = saved }()
	removeCredsSavedBefore = func(time.Time) (bool, error) {
		return false, errors.New("in use by another process")
	}
	m := fileLogin(t)
	defer m.Close()

	if err := m.Logout(); err == nil {
		t.Fatal("Logout reported success although the file was kept")
	}
	if _, err := creds.Load(); err != nil {
		t.Fatalf("the test's file is gone: %v", err)
	}
	time.Sleep(credsRecheckInterval + 200*time.Millisecond)
	if st := m.Status(); st.LoggedIn {
		t.Fatalf("logged back in from the file Logout could not delete: %+v", st)
	}

	newer := testCreds()
	newer.Username = "someone-else"
	if err := newer.Save(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(credsRecheckInterval + 200*time.Millisecond)
	if st := m.Status(); !st.LoggedIn || st.Username != "someone-else" {
		t.Fatalf("a login saved after the logout was not picked up: %+v", st)
	}
}

// A login of the same account saved while the bridge runs (the component
// then leaves the bridge alone) is used for the next session; one of another
// account is not.
func TestNextSessionUsesARenewedLogin(t *testing.T) {
	t.Setenv("APPDATA", t.TempDir())
	first := testCreds()
	first.Data = []byte{1}
	if err := first.Save(); err != nil {
		t.Fatal(err)
	}
	seen := make(chan byte, 16)
	m := NewManagerForTest(context.Background(), testLog(), nil,
		func(ctx context.Context, c *creds.Credentials) (*Env, string, error) {
			seen <- c.Data[0]
			if c.Data[0] != 2 {
				return nil, "", errors.New("rejected") // the old login
			}
			return &Env{}, c.Username, nil
		})
	m.closeEnv = func(*Env) {}
	defer m.Close()
	m.Start()
	next := func() byte {
		t.Helper()
		select {
		case d := <-seen:
			return d
		case <-time.After(5 * time.Second):
			t.Fatal("no session attempt")
			return 0
		}
	}
	if d := next(); d != 1 {
		t.Fatalf("first attempt used login %d, want 1", d)
	}

	time.Sleep(20 * time.Millisecond) // a later saved_at
	other := testCreds()
	other.Username = "someone-else"
	other.Data = []byte{3}
	if err := other.Save(); err != nil {
		t.Fatal(err)
	}
	m.kickConnector()
	if d := next(); d != 1 {
		t.Fatalf("another account's login was used for the next session (%d)", d)
	}

	time.Sleep(20 * time.Millisecond)
	renewed := testCreds()
	renewed.Username = "Tester" // the same account, other case
	renewed.Data = []byte{2}
	if err := renewed.Save(); err != nil {
		t.Fatal(err)
	}
	m.kickConnector()
	if d := next(); d != 2 {
		t.Fatalf("the renewed login was not used (%d)", d)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := m.wait(ctx); err != nil {
		t.Fatalf("no session with the renewed login: %v", err)
	}
}

// A credentials file that stalls is read once, however many rounds pass:
// each goes on with the login in use after credsRereadWait.
func TestStalledRereadIsNotRepeated(t *testing.T) {
	t.Setenv("APPDATA", t.TempDir())
	if err := testCreds().Save(); err != nil {
		t.Fatal(err)
	}
	saved := loadCredsFile
	defer func() { loadCredsFile = saved }()
	release := make(chan struct{})
	var reads atomic.Int32
	var stall atomic.Bool
	loadCredsFile = func() (*creds.Credentials, error) {
		if stall.Load() {
			reads.Add(1)
			<-release
		}
		return creds.Load()
	}
	attempts := make(chan struct{}, 16)
	m := NewManagerForTest(context.Background(), testLog(), nil,
		func(ctx context.Context, c *creds.Credentials) (*Env, string, error) {
			attempts <- struct{}{}
			return nil, "", errors.New("network down")
		})
	m.closeEnv = func(*Env) {}
	defer func() {
		close(release)
		m.Close()
	}()
	m.Start() // logged in from the file at once (not stalled yet)
	next := func() {
		t.Helper()
		select {
		case <-attempts:
		case <-time.After(10 * time.Second):
			t.Fatal("no session attempt")
		}
	}
	next()
	stall.Store(true)
	for i := 0; i < 2; i++ {
		m.kickConnector()
		next() // after the 2 s wait, with the login in use
	}
	if n := reads.Load(); n != 1 {
		t.Fatalf("%d reads of a stalled credentials file, want 1", n)
	}
}

// Requests arriving while the credentials file is read wait for that read
// (and see the login), and a request whose time ends meanwhile returns then.
func TestRequestsShareTheCredentialsRead(t *testing.T) {
	t.Setenv("APPDATA", t.TempDir())
	saved := loadCredsFile
	defer func() { loadCredsFile = saved }()
	release := make(chan struct{})
	var reads atomic.Int32
	loadCredsFile = func() (*creds.Credentials, error) {
		reads.Add(1)
		<-release // a slow disk
		return creds.Load()
	}
	m := NewManagerForTest(context.Background(), testLog(), nil,
		func(ctx context.Context, c *creds.Credentials) (*Env, string, error) {
			return &Env{}, c.Username, nil
		})
	m.closeEnv = func(*Env) {}
	defer m.Close()
	m.Start() // no file yet: not logged in
	// "login" in another process:
	if err := testCreds().Save(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(credsRecheckInterval + 100*time.Millisecond)

	short, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	begin := time.Now()
	if _, err := m.wait(short); !errors.Is(err, context.DeadlineExceeded) || time.Since(begin) > time.Second {
		t.Fatalf("a request during a stalled read: %v after %s, want its deadline", err, time.Since(begin))
	}
	// A request pinned to a login that has ended does not wait for the read.
	begin = time.Now()
	if _, err := m.waitGen(context.Background(), m.loginGen+1); !errors.Is(err, errLoginChanged) || time.Since(begin) > 500*time.Millisecond {
		t.Fatalf("a pinned request during a stalled read: %v after %s, want errLoginChanged at once", err, time.Since(begin))
	}
	// Status is bounded, and says the login is still being read.
	if st := m.Status(); st.LoggedIn || st.State != StateConnecting {
		t.Fatalf("status during a stalled read = %+v, want connecting", st)
	}

	var wg sync.WaitGroup
	var status Status
	var reqErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, reqErr = m.wait(ctx)
	}()
	go func() {
		defer wg.Done()
		status = m.Status()
	}()
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()
	if reqErr != nil || !status.LoggedIn {
		t.Fatalf("request: %v, status logged in: %v; want both to see the login", reqErr, status.LoggedIn)
	}
	if n := reads.Load(); n != 1 {
		t.Fatalf("%d reads of the credentials file, want one shared read", n)
	}
}

// A clear is carried out also when its request ended first (another waiting
// clear depends on it); one whose "audio" is not a folder deletes nothing;
// and the rebuild after a clear keeps the installed size, not one that failed.
func TestCacheClearIsNotTiedToItsRequest(t *testing.T) {
	m := NewManagerForTest(context.Background(), testLog(), testCreds(), nil)
	defer m.Close()
	dir := t.TempDir()
	m.SetCacheDir(dir)
	sub := dir + `\audio\ab`
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sub+`\cdef`, make([]byte, 1000), 0o600); err != nil {
		t.Fatal(err)
	}
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	var timeout *CacheTimeoutError
	if err := m.ClearCache(gone); err != nil && !errors.As(err, &timeout) {
		t.Fatalf("ClearCache of an ended request: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := os.Stat(sub + `\cdef`); os.IsNotExist(err) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the clear of a request that ended first was not carried out")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := m.ClearCache(context.Background()); err != nil {
		t.Fatalf("ClearCache: %v", err)
	}

	// "audio" is a file: the size fails, a clear does not delete it, and the
	// size of a file is not cached audio.
	if err := m.ConfigureCache(context.Background(), 2); err != nil {
		t.Fatalf("ConfigureCache: %v", err)
	}
	other := t.TempDir()
	if err := os.WriteFile(other+`\audio`, []byte("not the cache"), 0o600); err != nil {
		t.Fatal(err)
	}
	m.SetCacheDir(other)
	if err := m.ConfigureCache(context.Background(), 8); err == nil {
		t.Fatal("a cache under a file named audio was built")
	}
	if err := m.ClearCache(context.Background()); err == nil {
		t.Fatal("clearing a cache whose audio is a file reported success")
	}
	if b, err := os.ReadFile(other + `\audio`); err != nil || string(b) != "not the cache" {
		t.Fatalf("clearing touched a file that is not the cache: %v", err)
	}
	if info := m.CacheSettings(context.Background(), true); info.Measured {
		t.Fatalf("a file named audio was measured as the cache: %+v", info)
	}

	// Back on a usable folder, a clear rebuilds with the installed size: the
	// failed 8 stays off.
	m.SetCacheDir(dir)
	if err := m.ClearCache(context.Background()); err != nil {
		t.Fatalf("ClearCache: %v", err)
	}
	if mb := m.CacheSettings(context.Background(), false).MB; mb != 2 {
		t.Fatalf("cache_mb = %d after clearing, want the installed 2 (not the failed 8)", mb)
	}
}

// A size and a clear in one request are both carried out, also when the
// request ends before the size is applied.
func TestCombinedCacheRequestKeepsItsClear(t *testing.T) {
	m := NewManagerForTest(context.Background(), testLog(), testCreds(), nil)
	defer m.Close()
	dir := t.TempDir()
	m.SetCacheDir(dir)
	file := dir + `\audio\ab\cdef`
	if err := os.MkdirAll(dir+`\audio\ab`, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, make([]byte, 1000), 0o600); err != nil {
		t.Fatal(err)
	}
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	mb := 4
	var timeout *CacheTimeoutError
	if err := m.ChangeCache(gone, &mb, true); err != nil && !errors.As(err, &timeout) {
		t.Fatalf("ChangeCache: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		_, statErr := os.Stat(file)
		if os.IsNotExist(statErr) && m.CacheSettings(context.Background(), false).MB == 4 && m.currentCache() != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the size and the clear of a request that ended first were not both carried out")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A junction on the cache's audio folder (a cache moved by hand) is not
// supported: nothing behind it is counted or deleted, and no cache is built
// on it.
func TestCacheRefusesAJunction(t *testing.T) {
	m := NewManagerForTest(context.Background(), testLog(), testCreds(), nil)
	defer m.Close()
	dir, target := t.TempDir(), t.TempDir()
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", dir+`\audio`, target).CombinedOutput(); err != nil {
		t.Skipf("mklink /J: %v %s", err, out)
	}
	if err := os.WriteFile(target+`\cdef`, make([]byte, 1000), 0o600); err != nil {
		t.Fatal(err)
	}
	m.SetCacheDir(dir)
	if info := m.CacheSettings(context.Background(), true); info.Measured {
		t.Fatalf("a junctioned cache was measured: %+v", info)
	}
	if err := m.ConfigureCache(context.Background(), 4); err == nil {
		t.Fatal("a cache was built on a junction")
	}
	if err := m.ClearCache(context.Background()); err == nil {
		t.Fatal("clearing through a junction reported success")
	}
	if _, err := os.Stat(target + `\cdef`); err != nil {
		t.Fatalf("a file behind the junction was deleted: %v", err)
	}
}

// An installed cache whose audio folder becomes a junction while the bridge
// runs is turned off (it would write through it), by a clear or by a size
// check, and nothing behind the junction is deleted.
func TestInstalledCacheIsDroppedWhenItsFolderBecomesAJunction(t *testing.T) {
	t.Run("clear", func(t *testing.T) { testCacheDroppedOnJunction(t, true) })
	t.Run("size", func(t *testing.T) { testCacheDroppedOnJunction(t, false) })
}

func testCacheDroppedOnJunction(t *testing.T, clear bool) {
	m := NewManagerForTest(context.Background(), testLog(), testCreds(), nil)
	defer m.Close()
	dir, target := t.TempDir(), t.TempDir()
	m.SetCacheDir(dir)
	if err := m.ConfigureCache(context.Background(), 4); err != nil {
		t.Fatalf("ConfigureCache: %v", err)
	}
	m.mu.Lock()
	installed := m.audioCache != nil
	m.mu.Unlock()
	if !installed {
		t.Fatal("no cache was installed")
	}
	if err := os.RemoveAll(dir + `\audio`); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", dir+`\audio`, target).CombinedOutput(); err != nil {
		t.Skipf("mklink /J: %v %s", err, out)
	}
	if err := os.WriteFile(target+`\cdef`, make([]byte, 1000), 0o600); err != nil {
		t.Fatal(err)
	}
	if clear {
		if err := m.ClearCache(context.Background()); err == nil {
			t.Fatal("clearing through a junction reported success")
		}
	} else if info := m.CacheSettings(context.Background(), true); info.Measured || info.MB != 0 {
		t.Fatalf("size check through a junction: %+v, want unmeasured and 0 MiB", info)
	}
	m.mu.Lock()
	installed, mb := m.audioCache != nil, m.cacheMB
	m.mu.Unlock()
	if installed || mb != 0 {
		t.Fatalf("cache still installed (%v) with %d MiB after its folder became a junction", installed, mb)
	}
	if info := m.CacheSettings(context.Background(), false); info.MB != 0 {
		t.Fatalf("CacheSettings reports %d MiB, want 0", info.MB)
	}
	if _, err := os.Stat(target + `\cdef`); err != nil {
		t.Fatalf("a file behind the junction was deleted: %v", err)
	}
}

// A failure is classified with the account of the session that produced it,
// not the manager's (which a logout clears meanwhile).
func TestFailureIsClassifiedWithItsSessionsAccount(t *testing.T) {
	m := NewManagerForTest(context.Background(), testLog(), testCreds(),
		func(ctx context.Context, c *creds.Credentials) (*Env, string, error) {
			return &Env{}, c.Username, nil
		})
	m.closeEnv = func(*Env) {}
	defer m.Close()
	env := currentEnv(t, m)
	env.life.product.Store("free")
	m.product.Store("") // logged out meanwhile
	err := m.Do(context.Background(), func(*Env) error { return librespot.ErrNoSupportedFormats })
	var coded *CodedError
	if !errors.As(err, &coded) || coded.Code != CodePremiumRequired {
		t.Fatalf("err = %v, want premium_required from the session's free account", err)
	}
}

// A measurement waits for one of the same folder still running (one that
// stalled inside the file system) instead of starting another walk, and is
// unmeasured when its time ends first.
func TestOneMeasurementPerFolder(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(dir+`\audio`, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir+`\audio\x`, make([]byte, 1000), 0o600); err != nil {
		t.Fatal(err)
	}
	slot := measureSlot(dir)
	slot <- struct{}{} // a walk in progress
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, ok, err := dirSize(ctx, dir); ok || err != nil {
		t.Fatalf("measured (%v, %v) while another walk of the folder ran", ok, err)
	}
	<-slot // that walk ends
	if total, ok, err := dirSize(context.Background(), dir); !ok || err != nil || total != 1000 {
		t.Fatalf("after it: %d, %v, %v (want 1000)", total, ok, err)
	}
	// The walk frees the slot as it ends, just after its answer.
	for deadline := time.Now().Add(time.Second); len(slot) != 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the slot is still taken after the walk")
		}
	}
}
