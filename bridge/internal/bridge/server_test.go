package bridge

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"foo_librespot/bridge/internal/creds"
	"foo_librespot/bridge/internal/logging"
	"foo_librespot/bridge/internal/spotifyx"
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

type fakeSessions struct {
	mu      sync.Mutex
	opens   int
	started chan struct{}
	release chan struct{}
	err     error
}

func newFakeSessions() *fakeSessions {
	return &fakeSessions{started: make(chan struct{}), release: make(chan struct{})}
}

func (f *fakeSessions) open(ctx context.Context, c *creds.Credentials) (*spotifyx.Env, string, error) {
	f.mu.Lock()
	f.opens++
	if f.opens == 1 {
		close(f.started)
	}
	f.mu.Unlock()
	select {
	case <-f.release:
	case <-ctx.Done():
		return nil, "", ctx.Err()
	}
	if f.err != nil {
		return nil, "", f.err
	}
	return &spotifyx.Env{}, "tester", nil
}

func (f *fakeSessions) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.opens
}

// request sends one line to a fresh server connection and returns the reply.
func ask(t *testing.T, srv *Server, payload string) string {
	t.Helper()
	line, err := requestLine(srv, payload)
	if err != nil {
		t.Fatalf("request %s: %v", payload, err)
	}
	return line
}

func requestLine(srv *Server, payload string) (string, error) {
	client, server := net.Pipe()
	go srv.handle(server)
	defer client.Close()

	_ = client.SetDeadline(time.Now().Add(30 * time.Second))
	if _, err := client.Write([]byte(payload + "\n")); err != nil {
		return "", err
	}
	return bufio.NewReader(client).ReadString('\n')
}

func TestStatusAnswersImmediatelyWhileConnecting(t *testing.T) {
	fake := newFakeSessions()
	log := logging.New(io.Discard, false)
	mgr := spotifyx.NewManagerForTest(context.Background(), log, testCreds(), fake.open)
	defer mgr.Close()
	mgr.Start()
	<-fake.started

	srv := NewServer(context.Background(), log, mgr)

	begin := time.Now()
	line := ask(t, srv, `{"op":"status"}`)
	elapsed := time.Since(begin)
	if elapsed > 200*time.Millisecond {
		t.Fatalf("status took %s while connecting", elapsed)
	}

	var status statusResponse
	if err := json.Unmarshal([]byte(line), &status); err != nil {
		t.Fatalf("bad status reply %q: %v", line, err)
	}
	if !status.OK || !status.LoggedIn || status.State != spotifyx.StateConnecting ||
		status.Username != "tester" || status.Country != "" {
		t.Fatalf("unexpected status %+v", status)
	}
	close(fake.release)
}

func TestRequestsFailWithUnavailableWhenCreationFails(t *testing.T) {
	fake := newFakeSessions()
	fake.err = io.ErrUnexpectedEOF // stands in for a network failure
	log := logging.New(io.Discard, false)
	mgr := spotifyx.NewManagerForTest(context.Background(), log, testCreds(), fake.open)
	defer mgr.Close()
	mgr.Start()
	<-fake.started

	srv := NewServer(context.Background(), log, mgr)

	reply := make(chan string, 1)
	go func() {
		line, err := requestLine(srv, `{"op":"resolve","uri":"spotify:album:4yP0hdKOZPNshxUOjY0cZj"}`)
		if err != nil {
			line = "request error: " + err.Error()
		}
		reply <- line
	}()

	// Let a second request join the same in-flight creation.
	time.Sleep(50 * time.Millisecond)
	second := make(chan string, 1)
	go func() {
		line, err := requestLine(srv, `{"op":"info","uris":["spotify:track:0VjIjW4GlUZAMYd2vXMi3b"]}`)
		if err != nil {
			line = "request error: " + err.Error()
		}
		second <- line
	}()
	time.Sleep(50 * time.Millisecond)

	close(fake.release)

	for i := 0; i < 2; i++ {
		var line string
		select {
		case line = <-reply:
			reply = nil
		case line = <-second:
			second = nil
		case <-time.After(5 * time.Second):
			t.Fatal("no reply after the creation failed")
		}

		var errResp errorResponse
		if err := json.Unmarshal([]byte(line), &errResp); err != nil {
			t.Fatalf("bad reply %q: %v", line, err)
		}
		if errResp.OK || errResp.Code != CodeUnavailable {
			t.Fatalf("reply = %+v, want ok=false code=%s", errResp, CodeUnavailable)
		}
		const want = "connecting to Spotify failed: "
		if len(errResp.Error) < len(want) || errResp.Error[:len(want)] != want {
			t.Fatalf("error = %q, want prefix %q", errResp.Error, want)
		}
	}

	if got := fake.count(); got != 1 {
		t.Fatalf("session created %d times, want 1 (single-flight)", got)
	}
}

func TestStatusReportsErrorAfterFailedCreation(t *testing.T) {
	fake := newFakeSessions()
	fake.err = io.ErrUnexpectedEOF
	log := logging.New(io.Discard, false)
	mgr := spotifyx.NewManagerForTest(context.Background(), log, testCreds(), fake.open)
	defer mgr.Close()
	mgr.Start()
	<-fake.started
	close(fake.release)

	deadline := time.Now().Add(5 * time.Second)
	for mgr.Status().State != spotifyx.StateError {
		if time.Now().After(deadline) {
			t.Fatalf("status never reported the error: %+v", mgr.Status())
		}
		time.Sleep(10 * time.Millisecond)
	}
	st := mgr.Status()
	if !st.LoggedIn || st.State != spotifyx.StateError || st.LastError == "" {
		t.Fatalf("status = %+v", st)
	}

	srv := NewServer(context.Background(), log, mgr)
	line := ask(t, srv, `{"op":"status"}`)
	var status statusResponse
	if err := json.Unmarshal([]byte(line), &status); err != nil {
		t.Fatalf("bad status reply %q: %v", line, err)
	}
	if status.State != spotifyx.StateError || status.LastError != st.LastError {
		t.Fatalf("status reply = %+v", status)
	}
}

// A client that closes its connection (it gave up, or the user seeked) stops
// the work for it: the handler does not wait for a session nobody needs.
func TestClientDisconnectCancelsTheRequest(t *testing.T) {
	fake := newFakeSessions()
	log := logging.New(io.Discard, false)
	mgr := spotifyx.NewManagerForTest(context.Background(), log, testCreds(), fake.open)
	defer func() {
		close(fake.release)
		mgr.Close()
	}()
	mgr.Start()
	<-fake.started

	srv := NewServer(context.Background(), log, mgr)
	client, server := net.Pipe()
	handled := make(chan struct{})
	go func() {
		srv.handle(server)
		close(handled)
	}()
	// Read what comes back: net.Pipe blocks a writer until it is read, so a
	// handler that answered at once would otherwise look like one waiting.
	replied := make(chan struct{}, 1)
	go func() {
		buf := make([]byte, 1)
		if n, _ := client.Read(buf); n > 0 {
			replied <- struct{}{}
		}
	}()
	if _, err := client.Write([]byte(`{"op":"library"}` + "\n")); err != nil {
		t.Fatalf("write: %v", err)
	}
	// The request is waiting for the session that never comes.
	select {
	case <-handled:
		t.Fatal("library returned without a session")
	case <-replied:
		t.Fatal("library answered without a session")
	case <-time.After(100 * time.Millisecond):
	}

	client.Close()
	select {
	case <-handled:
	case <-time.After(2 * time.Second):
		t.Fatal("the request kept running after its client left")
	}
}

// A request that ran out of time is reported as unavailable with a message
// fit to show, not as an internal error with Go's text.
func TestTimeoutsAreReportedAsUnavailable(t *testing.T) {
	srv := NewServer(context.Background(), logging.New(io.Discard, false), nil)
	cases := []struct {
		err  error
		want string
	}{
		{fmt.Errorf("spclient request failed: %w", context.DeadlineExceeded), "no answer in time; check the connection"},
		{&spotifyx.OpenTimeoutError{Limit: 25 * time.Second, Err: context.DeadlineExceeded}, "no answer within 25 s; check the connection"},
		{fmt.Errorf("failed retrieving audio key: %w", fmt.Errorf("aes key request timed out: %w", context.DeadlineExceeded)),
			"the track's decryption key did not arrive in time; try again"},
		// A session that could not be created keeps its own text.
		{&spotifyx.ConnectError{Err: fmt.Errorf("dial tcp: i/o timeout: %w", context.DeadlineExceeded)},
			"connecting to Spotify failed: dial tcp: i/o timeout: context deadline exceeded"},
		{&spotifyx.PartialWriteError{Applied: "the playlist was created", Err: context.DeadlineExceeded},
			"the playlist was created, but then the request ran out of time; reload the library before trying again"},
		// The write was applied: unavailable, even when the step that failed
		// after it was refused as bad input.
		{&spotifyx.PartialWriteError{Applied: "the tracks were added to the playlist",
			Err: fmt.Errorf("reading the new revision: %w", &spotifyx.ErrBadInput{Msg: "playlist not accessible (HTTP 403)"})},
			"the tracks were added to the playlist, but then the request failed: reading the new revision: playlist not accessible (HTTP 403); reload the library before trying again"},
		// Local disk work that ran out of time is not a connection problem.
		{&spotifyx.CacheTimeoutError{Msg: "the cache setting did not finish in time and was not applied"},
			"the cache setting did not finish in time and was not applied"},
	}
	for _, c := range cases {
		var buf bytes.Buffer
		srv.writeError(&buf, c.err)
		var reply errorResponse
		if err := json.Unmarshal(buf.Bytes(), &reply); err != nil {
			t.Fatalf("bad reply %q: %v", buf.String(), err)
		}
		if reply.Code != CodeUnavailable || reply.Error != c.want {
			t.Errorf("%v: got %s %q, want unavailable %q", c.err, reply.Code, reply.Error, c.want)
		}
	}
}
