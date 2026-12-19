package bridge

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"

	"foo_librespot/bridge/internal/logging"
	"foo_librespot/bridge/internal/spotifyuri"
	"foo_librespot/bridge/internal/spotifyx"
)

const (
	// maxRequestBytes bounds one request line (info may carry 500 URIs).
	maxRequestBytes = 4 << 20
	// requestLineTimeout bounds reading the request line, and
	// replyWriteTimeout writing a JSON reply, so a client that stops halfway
	// cannot hold a handler. Streamed PCM has no write limit: a paused track
	// stops reading on purpose.
	requestLineTimeout = 10 * time.Second
	replyWriteTimeout  = 10 * time.Second
	// pcmChunkFloats is how many interleaved float32 samples are written per
	// pipe write (~93 ms of stereo audio).
	pcmChunkFloats = 16384
)

// Server answers requests on one named pipe.
type Server struct {
	log *logging.Logger
	mgr *spotifyx.Manager
	ctx context.Context

	// parentPID is the process the bridge belongs to (--parent-pid, 0 when
	// none); only that process may shut it down. shutdown stops the bridge.
	parentPID int
	shutdown  func()
	// clientPID returns the process id of the client on conn; tests replace it.
	clientPID func(conn net.Conn) (int, bool)

	wg sync.WaitGroup
}

// NewServer returns a server bound to ctx.
func NewServer(ctx context.Context, log *logging.Logger, mgr *spotifyx.Manager) *Server {
	return &Server{log: log, mgr: mgr, ctx: ctx, clientPID: pipeClientPID}
}

// SetOwner names the process the bridge belongs to and how to stop it, for the
// shutdown op. Without it, shutdown answers unsupported.
func (s *Server) SetOwner(parentPID int, shutdown func()) {
	s.parentPID = parentPID
	s.shutdown = shutdown
}

// PipePath is the Windows path of a pipe name.
func PipePath(name string) string {
	return `\\.\pipe\` + name
}

// ListenAndServe serves until ctx is cancelled or the listener fails.
func (s *Server) ListenAndServe(name string) error {
	l, err := winio.ListenPipe(PipePath(name), &winio.PipeConfig{
		MessageMode:      false,
		InputBufferSize:  64 << 10,
		OutputBufferSize: 64 << 10,
	})
	if err != nil {
		return fmt.Errorf("listening on pipe %s: %w", name, err)
	}
	defer l.Close()

	s.log.Infof("listening on %s", PipePath(name))

	done := make(chan struct{})
	go func() {
		select {
		case <-s.ctx.Done():
			_ = l.Close()
		case <-done:
		}
	}()
	defer close(done)

	for {
		conn, err := l.Accept()
		if err != nil {
			if s.ctx.Err() != nil || errors.Is(err, winio.ErrPipeListenerClosed) {
				break
			}
			s.log.WithError(err).Warnf("accepting pipe connection")
			continue
		}

		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.handle(conn)
		}()
	}

	return nil
}

// Wait blocks until every connection handler has finished or the timeout
// expires.
func (s *Server) Wait(timeout time.Duration) {
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(timeout):
		s.log.Warnf("timed out waiting for connections to finish")
	}
}

// opDeadlines bound each request a little under the component's wait for its
// reply (component/src/bridge/protocol.h), so nothing keeps working, and
// holding a session, for a reply nobody waits for. open bounds itself
// (spotifyx.openTimeout): its context also carries the stream, which must not
// be cut.
var opDeadlines = map[string]time.Duration{
	// 60 s in the component
	"info": 55 * time.Second, "resolve": 55 * time.Second, "library": 55 * time.Second,
	"search": 55 * time.Second, "artist": 55 * time.Second, "radio": 55 * time.Second,
	"liked": 55 * time.Second,
	// 30 s in the component
	"saved": 25 * time.Second, "save": 25 * time.Second, "unsave": 25 * time.Second,
	"playlist_add": 25 * time.Second, "following": 25 * time.Second,
	"follow": 25 * time.Second, "unfollow": 25 * time.Second,
	"playlist_create": 25 * time.Second, "playlist_rename": 25 * time.Second,
	"playlist_delete": 25 * time.Second, "playlist_remove": 25 * time.Second,
	"playlist_remove_checked": 25 * time.Second, "report_play": 25 * time.Second,
	// 30 s in the component; cache work that is not done by then goes on in
	// the background
	"config": 25 * time.Second,
}

func (s *Server) handle(conn net.Conn) {
	defer conn.Close()

	ctx, cancel := context.WithCancel(s.ctx)
	defer cancel()
	// Every step of this request stays on one Spotify login.
	ctx = spotifyx.WithRequestScope(ctx)

	// The client's process, for shutdown, is read before anything can close
	// the connection: the pipe handle must not be read while it is closed.
	var clientPID int
	var clientPIDOK bool
	if s.parentPID != 0 && s.shutdown != nil {
		clientPID, clientPIDOK = s.clientPID(conn)
	}

	// Shutting down closes the connection, which ends reads and writes that
	// would otherwise wait for the client.
	finished := make(chan struct{})
	defer close(finished)
	go func() {
		select {
		case <-s.ctx.Done():
			conn.Close()
		case <-finished:
		}
	}()

	br := bufio.NewReaderSize(conn, 64<<10)
	_ = conn.SetReadDeadline(time.Now().Add(requestLineTimeout))
	line, err := readLine(br, maxRequestBytes)
	_ = conn.SetReadDeadline(time.Time{})
	if err != nil {
		s.writeError(conn, badRequest("malformed request: "+err.Error()))
		return
	}

	var req request
	if err := json.Unmarshal(line, &req); err != nil {
		s.writeError(conn, badRequest("invalid JSON: "+err.Error()))
		return
	}
	if req.Op == "" {
		s.writeError(conn, badRequest("missing op"))
		return
	}

	// A client sends nothing after its request line, so a read that ends
	// means it closed the connection (it gave up, or seeked): the work for it
	// stops.
	go func() {
		buf := make([]byte, 512)
		for {
			if _, err := br.Read(buf); err != nil {
				cancel()
				return
			}
		}
	}()
	if d, ok := opDeadlines[req.Op]; ok {
		var cancelOp context.CancelFunc
		ctx, cancelOp = context.WithTimeout(ctx, d)
		defer cancelOp()
	}

	start := time.Now()
	s.log.Debugf("request: %s", describe(&req))
	defer func() {
		s.log.Infof("%s finished in %s", req.Op, time.Since(start).Round(time.Millisecond))
	}()

	switch req.Op {
	case "status":
		s.status(ctx, conn)
	case "resolve":
		s.resolve(ctx, conn, &req)
	case "info":
		s.info(ctx, conn, &req)
	case "open":
		s.open(ctx, conn, &req)
	case "library":
		s.library(ctx, conn)
	case "search":
		s.search(ctx, conn, &req)
	case "artist":
		s.artist(ctx, conn, &req)
	case "saved":
		s.saved(ctx, conn, &req)
	case "save", "unsave":
		s.setSaved(ctx, conn, &req)
	case "playlist_add":
		s.playlistAdd(ctx, conn, &req)
	case "follow", "unfollow":
		s.setFollow(ctx, conn, &req)
	case "following":
		s.following(ctx, conn, &req)
	case "playlist_create":
		s.playlistCreate(ctx, conn, &req)
	case "playlist_rename":
		s.playlistRename(ctx, conn, &req)
	case "playlist_delete":
		s.playlistDelete(ctx, conn, &req)
	case "playlist_remove":
		s.playlistRemove(ctx, conn, &req, false)
	case "playlist_remove_checked":
		s.playlistRemove(ctx, conn, &req, true)
	case "radio":
		s.radio(ctx, conn, &req)
	case "config":
		s.config(ctx, conn, &req)
	case "shutdown":
		s.shutdownOp(conn, clientPID, clientPIDOK)
	case "logout":
		s.logout(conn)
	case "liked":
		s.liked(ctx, conn)
	case "report_play":
		s.reportPlay(ctx, conn, &req)
	default:
		s.writeError(conn, badRequest(fmt.Sprintf("unknown op %q", req.Op)))
	}
}

func (s *Server) status(ctx context.Context, conn net.Conn) {
	// Status answers from the manager's snapshot, without waiting for the
	// session being created (which may be stuck on a slow network); it waits
	// at most 1 s for a credentials file read in flight.
	st := s.mgr.Status()
	s.writeJSON(conn, statusResponse{
		OK:        true,
		LoggedIn:  st.LoggedIn,
		Username:  st.Username,
		Country:   st.Country,
		State:     st.State,
		LastError: st.LastError,
		Version:   Version,

		Product:       st.Product,
		LastErrorCode: st.LastErrorCode,
		PID:           os.Getpid(),
		ParentPID:     s.parentPID,
		Debug:         s.log.DebugEnabled(),
	})
}

// shutdownOp stops the bridge, but only for the process it belongs to: with
// several foobar2000 instances on one pipe, an instance that did not start the
// bridge must not stop it under the one that did. The caller is identified by
// the pipe itself (GetNamedPipeClientProcessId), not by anything it claims.
func (s *Server) shutdownOp(conn net.Conn, pid int, ok bool) {
	if s.shutdown == nil {
		s.writeError(conn, &apiError{code: CodeUnsupported, msg: "this bridge cannot be shut down remotely"})
		return
	}
	if s.parentPID != 0 {
		if !ok || pid != s.parentPID {
			s.log.Infof("shutdown refused for process %d (the bridge belongs to %d)", pid, s.parentPID)
			s.writeError(conn, badRequest(fmt.Sprintf(
				"the bridge belongs to process %d; only it can shut the bridge down", s.parentPID)))
			return
		}
	}
	s.log.Infof("shutdown requested by the owning process")
	_ = s.writeJSON(conn, okResponse{OK: true})
	s.shutdown()
}

func (s *Server) logout(conn net.Conn) {
	if err := s.mgr.Logout(); err != nil {
		s.writeError(conn, err)
		return
	}
	s.writeJSON(conn, okResponse{OK: true})
}

func (s *Server) liked(ctx context.Context, conn net.Conn) {
	uris, err := s.mgr.Liked(ctx)
	if err != nil {
		s.writeError(conn, err)
		return
	}
	s.writeJSON(conn, likedResponse{OK: true, URIs: uris})
}

func (s *Server) reportPlay(ctx context.Context, conn net.Conn, req *request) {
	preview, err := s.mgr.ReportPlay(ctx, spotifyx.PlayReport{
		URI:         req.URI,
		ContextURI:  req.ContextURI,
		StartedAt:   req.StartedAt,
		MsPlayed:    req.MsPlayed,
		DurationMs:  req.DurationMs,
		ReasonStart: req.ReasonStart,
		ReasonEnd:   req.ReasonEnd,
		Shuffle:     req.Shuffle,
		AudioFormat: req.AudioFormat,
	}, req.DryRun)
	if err != nil {
		s.writeError(conn, err)
		return
	}
	resp := reportPlayResponse{OK: true, DryRun: req.DryRun}
	if req.DryRun {
		resp.Request = preview
	}
	s.writeJSON(conn, resp)
}

// pipeClientPID asks Windows which process is on the other end of conn.
func pipeClientPID(conn net.Conn) (int, bool) {
	f, ok := conn.(interface{ Fd() uintptr })
	if !ok {
		return 0, false
	}
	var pid uint32
	if err := windows.GetNamedPipeClientProcessId(windows.Handle(f.Fd()), &pid); err != nil {
		return 0, false
	}
	return int(pid), true
}

// config applies settings that can change while the bridge runs and reports
// the cache state. With no fields it only reports.
func (s *Server) config(ctx context.Context, conn net.Conn, req *request) {
	if req.CacheMB != nil {
		if *req.CacheMB < 0 || *req.CacheMB > 1<<20 {
			s.writeError(conn, badRequest("cache_mb must be between 0 and 1048576"))
			return
		}
	}
	// Debug first: it is applied even when the cache change fails or runs
	// out of time.
	if req.Debug != nil && *req.Debug != s.log.DebugEnabled() {
		s.log.SetDebug(*req.Debug)
		if *req.Debug {
			s.log.Infof("debug logging on")
		} else {
			s.log.Infof("debug logging off")
		}
	}
	if req.CacheMB != nil || req.ClearCache {
		// Both handed over before waiting: a size that takes long does not
		// drop the clear.
		if err := s.mgr.ChangeCache(ctx, req.CacheMB, req.ClearCache); err != nil {
			s.writeError(conn, err)
			return
		}
	}
	// A debug-only change (sent at startup, with a short wait) does not
	// need the cache's size, which takes a walk over its files.
	debugOnly := req.Debug != nil && req.CacheMB == nil && !req.ClearCache
	// The walk stops at the request's deadline; the size is then left out.
	info := s.mgr.CacheSettings(ctx, !debugOnly)
	reply := configResponse{OK: true, CacheMB: info.MB, CacheDir: info.Dir, Debug: s.log.DebugEnabled()}
	if info.Measured {
		reply.CacheBytes = &info.Bytes
	}
	s.writeJSON(conn, reply)
}

func (s *Server) resolve(ctx context.Context, conn net.Conn, req *request) {
	ref, err := spotifyuri.Parse(req.URI)
	if err != nil {
		s.writeError(conn, badRequest(err.Error()))
		return
	}
	if ref.Kind == spotifyuri.KindArtist {
		s.writeError(conn, badRequest("resolve does not expand artists; use the artist op"))
		return
	}

	tracks, info, err := s.mgr.Resolve(ctx, ref)
	if err != nil {
		s.writeError(conn, err)
		return
	}
	s.writeJSON(conn, resolveResponse{OK: true, Tracks: tracks, Context: info})
}

func (s *Server) saved(ctx context.Context, conn net.Conn, req *request) {
	found, err := s.mgr.Saved(ctx, req.URIs)
	if err != nil {
		s.writeError(conn, err)
		return
	}
	s.writeJSON(conn, savedResponse{OK: true, Saved: found})
}

func (s *Server) setSaved(ctx context.Context, conn net.Conn, req *request) {
	if err := s.mgr.SetSaved(ctx, req.URIs, req.Op == "save"); err != nil {
		s.writeError(conn, err)
		return
	}
	s.writeJSON(conn, okResponse{OK: true})
}

func (s *Server) playlistAdd(ctx context.Context, conn net.Conn, req *request) {
	res, err := s.mgr.PlaylistAdd(ctx, req.Playlist, req.URIs, req.DryRun)
	if err != nil {
		s.writeError(conn, err)
		return
	}
	s.writeJSON(conn, playlistAddResponse{OK: true, Revision: res.Revision, DryRun: req.DryRun, Request: res.Request})
}

func (s *Server) following(ctx context.Context, conn net.Conn, req *request) {
	if len(req.URIs) == 0 {
		s.writeError(conn, badRequest("following needs a non-empty uris array"))
		return
	}
	following, err := s.mgr.Following(ctx, req.URIs)
	if err != nil {
		s.writeError(conn, err)
		return
	}
	s.writeJSON(conn, followResponse{OK: true, Following: following})
}

func (s *Server) setFollow(ctx context.Context, conn net.Conn, req *request) {
	requests, err := s.mgr.SetFollow(ctx, req.URIs, req.Op == "follow", req.DryRun)
	if err != nil {
		s.writeError(conn, err)
		return
	}
	s.writeJSON(conn, followWriteResponse{OK: true, DryRun: req.DryRun, Requests: requests})
}

func (s *Server) playlistCreate(ctx context.Context, conn net.Conn, req *request) {
	res, err := s.mgr.PlaylistCreate(ctx, req.Name, req.DryRun)
	if err != nil {
		s.writeError(conn, err)
		return
	}
	resp := playlistCreateResponse{OK: true, DryRun: req.DryRun, Requests: res.Requests}
	if !req.DryRun {
		resp.Playlist = &res.Playlist
		resp.Revision = res.Revision
	}
	s.writeJSON(conn, resp)
}

func (s *Server) playlistRename(ctx context.Context, conn net.Conn, req *request) {
	res, err := s.mgr.PlaylistRename(ctx, req.Playlist, req.Name, req.DryRun)
	if err != nil {
		s.writeError(conn, err)
		return
	}
	s.writeJSON(conn, playlistChangeResponse{
		OK: true, Revision: res.Revision, DryRun: req.DryRun, Request: res.Request,
	})
}

func (s *Server) playlistDelete(ctx context.Context, conn net.Conn, req *request) {
	res, err := s.mgr.PlaylistDelete(ctx, req.Playlist, req.DryRun)
	if err != nil {
		s.writeError(conn, err)
		return
	}
	s.writeJSON(conn, playlistChangeResponse{
		OK: true, Revision: res.Revision, DryRun: req.DryRun, Request: res.Request,
	})
}

// playlistRemove serves playlist_remove and (checked) playlist_remove_checked,
// whose indices are positions in the client's copy named by tracks_md5. That
// one is an op of its own so that an older bridge refuses it ("unknown op")
// instead of reading those indices as positions in the playlist.
func (s *Server) playlistRemove(ctx context.Context, conn net.Conn, req *request, checked bool) {
	if len(req.Items) == 0 {
		s.writeError(conn, badRequest(req.Op+" needs a non-empty items array"))
		return
	}
	var copyMD5, copyRev *string
	if checked {
		if req.TracksMD5 == nil || *req.TracksMD5 == "" {
			s.writeError(conn, badRequest("playlist_remove_checked needs tracks_md5"))
			return
		}
		copyMD5, copyRev = req.TracksMD5, req.Revision
	}
	items := make([]spotifyx.PlaylistItemRef, len(req.Items))
	for i, item := range req.Items {
		if item.Index == nil {
			s.writeError(conn, badRequest(fmt.Sprintf("items[%d] needs an index", i)))
			return
		}
		items[i] = spotifyx.PlaylistItemRef{URI: item.URI, Index: *item.Index}
	}

	res, err := s.mgr.PlaylistRemove(ctx, req.Playlist, items, copyMD5, copyRev, req.DryRun)
	if err != nil {
		s.writeError(conn, err)
		return
	}
	s.writeJSON(conn, playlistChangeResponse{
		OK: true, Revision: res.Revision, DryRun: req.DryRun, Request: res.Request,
	})
}

func (s *Server) radio(ctx context.Context, conn net.Conn, req *request) {
	tracks, info, err := s.mgr.Radio(ctx, req.URI)
	if err != nil {
		s.writeError(conn, err)
		return
	}
	s.writeJSON(conn, resolveResponse{OK: true, Tracks: tracks, Context: info})
}

func (s *Server) info(ctx context.Context, conn net.Conn, req *request) {
	if len(req.URIs) == 0 {
		s.writeError(conn, badRequest("info needs a non-empty uris array"))
		return
	}
	if len(req.URIs) > 1000 {
		s.writeError(conn, badRequest("info accepts at most 1000 uris"))
		return
	}

	bitrate := 320
	if req.Bitrate != nil {
		switch *req.Bitrate {
		case 96, 160, 320:
			bitrate = *req.Bitrate
		default:
			s.writeError(conn, badRequest("bitrate must be 96, 160 or 320"))
			return
		}
	}

	tracks, err := s.mgr.Info(ctx, req.URIs, bitrate)
	if err != nil {
		s.writeError(conn, err)
		return
	}
	s.writeJSON(conn, tracksResponse{OK: true, Tracks: tracks})
}

func (s *Server) library(ctx context.Context, conn net.Conn) {
	sections, err := s.mgr.Library(ctx)
	if err != nil {
		s.writeError(conn, err)
		return
	}
	s.writeJSON(conn, libraryResponse{OK: true, Sections: sections})
}

func (s *Server) search(ctx context.Context, conn net.Conn, req *request) {
	if strings.TrimSpace(req.Query) == "" {
		s.writeError(conn, badRequest("search needs a non-empty query"))
		return
	}
	limit := 20
	if req.Limit != nil {
		if *req.Limit <= 0 {
			s.writeError(conn, badRequest("limit must be positive"))
			return
		}
		limit = *req.Limit
		if limit > 50 {
			limit = 50
		}
	}

	result, err := s.mgr.Search(ctx, req.Query, limit)
	if err != nil {
		s.writeError(conn, err)
		return
	}
	s.writeJSON(conn, searchResponse{
		OK:        true,
		Tracks:    result.Tracks,
		Albums:    result.Albums,
		Artists:   result.Artists,
		Playlists: result.Playlists,
	})
}

func (s *Server) artist(ctx context.Context, conn net.Conn, req *request) {
	ref, err := spotifyuri.Parse(req.URI)
	if err != nil {
		s.writeError(conn, badRequest(err.Error()))
		return
	}
	if ref.Kind != spotifyuri.KindArtist {
		s.writeError(conn, badRequest(fmt.Sprintf("%s is not an artist", ref.URI)))
		return
	}

	page, err := s.mgr.Artist(ctx, ref.URI)
	if err != nil {
		s.writeError(conn, err)
		return
	}
	s.writeJSON(conn, artistResponse{
		OK:        true,
		Artist:    page.Artist,
		TopTracks: page.TopTracks,
		Albums:    page.Albums,
		Singles:   page.Singles,
	})
}

func (s *Server) open(ctx context.Context, conn net.Conn, req *request) {
	ref, err := spotifyuri.Parse(req.URI)
	if err != nil {
		s.writeError(conn, badRequest(err.Error()))
		return
	}
	if ref.Kind != spotifyuri.KindTrack {
		s.writeError(conn, badRequest(fmt.Sprintf("%s is not a track", ref.URI)))
		return
	}

	startMs := int64(0)
	if req.StartMs != nil {
		if *req.StartMs < 0 {
			s.writeError(conn, badRequest("start_ms must not be negative"))
			return
		}
		startMs = *req.StartMs
	}
	bitrate := 320
	if req.Bitrate != nil {
		switch *req.Bitrate {
		case 96, 160, 320:
			bitrate = *req.Bitrate
		default:
			s.writeError(conn, badRequest("bitrate must be 96, 160 or 320"))
			return
		}
	}

	result, err := s.mgr.Open(ctx, ref, startMs, bitrate)
	if err != nil {
		s.writeError(conn, err)
		return
	}
	defer result.Close()

	if err := s.writeJSON(conn, openHeader{
		OK:         true,
		Track:      result.Info,
		SampleRate: result.SampleRate,
		Channels:   channels,
		StartFrame: result.StartFrame,
		FromCache:  result.FromCache,
	}); err != nil {
		return
	}

	if result.EndOfTrack || result.Source == nil {
		return
	}

	s.stream(ctx, conn, result)
}

const (
	// channels is the interleaved channel count of every decoded stream.
	channels = 2
)

// stream copies decoded float32 PCM to the client until the track ends or the
// connection breaks.
func (s *Server) stream(ctx context.Context, conn net.Conn, result *spotifyx.OpenResult) {
	samples := make([]float32, pcmChunkFloats)
	pcm := make([]byte, pcmChunkFloats*4)

	var frames int64
	start := time.Now()

	for {
		n, err := result.Source.Read(samples)
		if n > 0 {
			for i, v := range samples[:n] {
				binary.LittleEndian.PutUint32(pcm[i*4:], math.Float32bits(v))
			}
			if _, werr := conn.Write(pcm[:n*4]); werr != nil {
				s.log.Debugf("client disconnected after %d frames: %v", frames, werr)
				return
			}
			frames += int64(n) / channels
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				s.log.WithError(err).Warnf("streaming %s", result.Info.URI)
			}
			break
		}
		select {
		case <-ctx.Done():
			return
		default:
		}
	}

	s.log.Infof("streamed %d frames (%.3f s) in %s", frames, float64(frames)/44100, time.Since(start).Round(time.Millisecond))

	// Wait until the client has read everything before the handler closes
	// the pipe: closing a server pipe handle can discard data the client
	// hasn't read yet, which would cut off the end of the track.
	// CloseWrite flushes (FlushFileBuffers) and then signals end of stream.
	if cw, ok := conn.(interface{ CloseWrite() error }); ok {
		if err := cw.CloseWrite(); err != nil {
			s.log.Debugf("flushing end of stream: %v", err)
		}
	}
}

func (s *Server) writeJSON(w io.Writer, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		s.log.WithError(err).Errorf("encoding response")
		return err
	}
	raw = append(raw, '\n')
	if c, ok := w.(interface{ SetWriteDeadline(time.Time) error }); ok {
		_ = c.SetWriteDeadline(time.Now().Add(replyWriteTimeout))
		defer c.SetWriteDeadline(time.Time{})
	}
	_, err = w.Write(raw)
	return err
}

func (s *Server) writeError(w io.Writer, err error) {
	code := codeFor(err)
	s.log.Debugf("error (%s): %v", code, err)
	msg := err.Error()
	// A session that could not be created keeps its own text (the component
	// shows it as "connecting failed"), even when its attempts timed out.
	if timeout, ok := spotifyx.TimeoutMessage(err); ok && !spotifyx.IsConnectError(err) &&
		(code == CodeInternal || code == CodeUnavailable) {
		code, msg = CodeUnavailable, timeout
	}
	resp := errorResponse{OK: false, Error: msg, Code: code}
	var ce *spotifyx.CodedError
	if errors.As(err, &ce) {
		resp.RetryAfter = ce.RetryAfter
	}
	_ = s.writeJSON(w, resp)
}

// readLine reads one newline-terminated line of at most max bytes.
func readLine(r *bufio.Reader, max int) ([]byte, error) {
	var buf []byte
	for {
		chunk, err := r.ReadSlice('\n')
		if len(buf)+len(chunk) > max {
			return nil, fmt.Errorf("request larger than %d bytes", max)
		}
		buf = append(buf, chunk...)
		switch {
		case err == nil:
			return bytes.TrimSpace(buf), nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case err == io.EOF && len(buf) > 0:
			return bytes.TrimSpace(buf), nil
		default:
			return nil, err
		}
	}
}

func describe(req *request) string {
	uri := req.URI
	if len(uri) > 120 {
		uri = uri[:120] + "..."
	}
	switch req.Op {
	case "info":
		return fmt.Sprintf("info with %d uris at %d kbps", len(req.URIs), requestedBitrate(req))
	case "open":
		start := int64(0)
		if req.StartMs != nil {
			start = *req.StartMs
		}
		return fmt.Sprintf("open %s at %d ms", uri, start)
	case "saved", "save", "unsave":
		return fmt.Sprintf("%s with %d uris", req.Op, len(req.URIs))
	case "follow", "unfollow", "following":
		return fmt.Sprintf("%s with %d uris (dry_run=%v)", req.Op, len(req.URIs), req.DryRun)
	case "playlist_add":
		return fmt.Sprintf("playlist_add %s with %d uris (dry_run=%v)", req.Playlist, len(req.URIs), req.DryRun)
	case "playlist_create":
		return fmt.Sprintf("playlist_create %q (dry_run=%v)", req.Name, req.DryRun)
	case "playlist_rename":
		return fmt.Sprintf("playlist_rename %s to %q (dry_run=%v)", req.Playlist, req.Name, req.DryRun)
	case "playlist_delete":
		return fmt.Sprintf("playlist_delete %s (dry_run=%v)", req.Playlist, req.DryRun)
	case "playlist_remove", "playlist_remove_checked":
		return fmt.Sprintf("%s %s with %d items (dry_run=%v)", req.Op, req.Playlist, len(req.Items), req.DryRun)
	case "search":
		return fmt.Sprintf("search %q (limit %d)", req.Query, requestedLimit(req))
	case "report_play":
		return fmt.Sprintf("report_play %s (%d ms, %s/%s, dry_run=%v)", uri, req.MsPlayed, req.ReasonStart, req.ReasonEnd, req.DryRun)
	default:
		return fmt.Sprintf("%s %s", req.Op, uri)
	}
}

func requestedBitrate(req *request) int {
	if req.Bitrate == nil {
		return 320
	}
	return *req.Bitrate
}

func requestedLimit(req *request) int {
	if req.Limit == nil {
		return 20
	}
	return *req.Limit
}
