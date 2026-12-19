package spotifyx

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"foo_librespot/bridge/internal/creds"

	librespot "github.com/devgianlu/go-librespot"
	"github.com/devgianlu/go-librespot/cache"
	"github.com/devgianlu/go-librespot/player"
	"github.com/devgianlu/go-librespot/session"
)

// MiB is one mebibyte.
const MiB = 1 << 20

// CacheInfo describes the audio cache for the config reply.
type CacheInfo struct {
	// MB is the configured size limit in MiB; 0 means the cache is off.
	MB int
	// Dir is the cache root; the cached files live in its "audio" folder.
	Dir string
	// Bytes is the size of the cached audio files currently on disk.
	Bytes int64
	// Measured tells whether Bytes was measured (CacheSettings withSize, and
	// the walk finished before its request ended).
	Measured bool
}

// CacheTimeoutError is a cache change that did not finish within its
// request. It is local disk work: no connection is involved.
type CacheTimeoutError struct{ Msg string }

func (e *CacheTimeoutError) Error() string { return e.Msg }

// SetCacheDir sets where the cache lives. It must be called before
// ConfigureCache; without it the cache stays off.
func (m *Manager) SetCacheDir(dir string) {
	m.mu.Lock()
	m.cacheDir = dir
	m.mu.Unlock()
}

// CacheSettings returns the current cache settings and, with withSize, its
// size on disk (a walk over the cached files that stops when ctx ends).
func (m *Manager) CacheSettings(ctx context.Context, withSize bool) CacheInfo {
	m.mu.Lock()
	dir, mb := m.cacheDir, m.cacheMB
	if m.cacheWantGen > m.cacheAppliedGen {
		mb = m.cacheWantMB // the limit being applied
	}
	m.mu.Unlock()
	info := CacheInfo{MB: mb, Dir: dir}
	if withSize {
		var err error
		info.Bytes, info.Measured, err = dirSize(ctx, dir)
		if err != nil {
			// A folder that became a link while the cache runs: turned off.
			m.dropUnusableCache(err)
			if m.cacheOff() {
				info.MB = 0
			}
		}
	}
	return info
}

// ConfigureCache turns the persistent audio cache on with a limit of mb MiB, or
// off for mb <= 0. A running session gets a new player with the new cache
// right away (streams already open keep decoding from what they hold); nothing
// reconnects.
//
// The size is handed to the cache worker, so the last size requested always
// wins and is applied even if this request ends first. Building the cache
// walks every cached file and prunes them to the new limit, without a
// context; a request that ends first fails with a CacheTimeoutError while the
// size is still applied.
func (m *Manager) ConfigureCache(ctx context.Context, mb int) error {
	return m.ChangeCache(ctx, &mb, false)
}

// ChangeCache applies a size (mb != nil) and a clear (clear) in one request
// (the config op): both are handed to the cache worker before waiting, so a
// size that takes longer than the request does not drop the clear. It returns
// the size's outcome if that failed, else the clear's.
func (m *Manager) ChangeCache(ctx context.Context, mb *int, clear bool) error {
	var sizeGen, clearGen uint64
	m.mu.Lock()
	if mb != nil {
		sizeGen = m.requestCacheSizeLocked(*mb)
	}
	if clear {
		m.cacheClearGen++
		clearGen = m.cacheClearGen
	}
	m.wakeCacheWorkerLocked()
	m.mu.Unlock()

	if mb != nil {
		if err := m.waitCache(ctx, func() (bool, error) {
			switch {
			case m.cacheAppliedGen < sizeGen:
				return false, nil
			case m.cacheAppliedGen == sizeGen:
				return true, m.cacheAppliedErr
			default:
				return true, nil // a later size replaced this one
			}
		}, "the cache is still being checked; the new setting applies when that is done"); err != nil {
			return err
		}
	}
	if clear {
		return m.waitCleared(ctx, clearGen)
	}
	return nil
}

// waitCleared waits for clear number clearGen and returns the outcome of the
// batch that carried it out.
func (m *Manager) waitCleared(ctx context.Context, clearGen uint64) error {
	return m.waitCache(ctx, func() (bool, error) {
		if m.cacheClearedGen < clearGen {
			return false, nil
		}
		return true, clearOutcome(m.cacheClears, m.cacheClearsFloor, clearGen)
	}, "clearing the cache did not finish in time; it goes on in the background")
}

// StartCache applies the cache size given on the command line in the
// background, so the bridge answers requests while the cache is checked; the
// session gets the cache's player when it is ready.
func (m *Manager) StartCache(mb int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.requestCacheSizeLocked(mb)
	m.wakeCacheWorkerLocked()
}

func (m *Manager) requestCacheSizeLocked(mb int) uint64 {
	if mb < 0 {
		mb = 0
	}
	m.cacheWantMB = mb
	m.cacheWantGen++
	return m.cacheWantGen
}

// waitCache waits until done (called with m.mu held) reports an outcome, or
// ctx ends.
func (m *Manager) waitCache(ctx context.Context, done func() (bool, error), timeout string) error {
	for {
		m.mu.Lock()
		finished, err := done()
		changed := m.cacheDone
		m.mu.Unlock()
		if finished {
			return err
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return &CacheTimeoutError{Msg: timeout}
		case <-m.ctx.Done():
			return errors.New("the bridge is shutting down; the cache change did not finish")
		}
	}
}

func (m *Manager) wakeCacheWorkerLocked() {
	if !m.cacheWorkerOn {
		m.cacheWorkerOn = true
		go m.cacheWorker()
	}
	select {
	case m.cacheWake <- struct{}{}:
	default:
	}
}

// cacheWorker carries out cache changes one at a time until the manager's
// context ends.
func (m *Manager) cacheWorker() {
	for {
		select {
		case <-m.ctx.Done():
			return
		case <-m.cacheWake:
		}
		for m.cacheStep() {
		}
	}
}

// cacheStep carries out one requested cache change, a clear first; it
// reports false when none is left.
func (m *Manager) cacheStep() bool {
	m.mu.Lock()
	clearGen := m.cacheClearGen
	wantGen, mb := m.cacheWantGen, m.cacheWantMB
	pending := wantGen > m.cacheAppliedGen
	if !pending {
		mb = m.cacheMB // a size already handled (also one that failed) stays as it is
	}
	switch {
	case clearGen > m.cacheClearedGen:
		m.mu.Unlock()
		err := m.clearCacheFiles()
		// Rebuilt so the limiter's accounting starts from what is left,
		// with the installed size or the one requested meanwhile.
		berr := m.configureCacheLocked(mb)
		if err != nil {
			m.log.Warnf("clearing the audio cache: %v", err)
		} else {
			err = berr
		}
		m.mu.Lock()
		m.cacheClearedGen = clearGen
		m.cacheClears = append(m.cacheClears, clearResult{upTo: clearGen, err: err})
		if drop := len(m.cacheClears) - maxClearResults; drop > 0 {
			m.cacheClearsFloor = m.cacheClears[drop-1].upTo
			m.cacheClears = append([]clearResult(nil), m.cacheClears[drop:]...)
		}
		if pending {
			m.cacheAppliedGen, m.cacheAppliedErr = wantGen, berr
		}
	case pending:
		m.mu.Unlock()
		err := m.configureCacheLocked(mb)
		m.mu.Lock()
		m.cacheAppliedGen, m.cacheAppliedErr = wantGen, err
	default:
		m.mu.Unlock()
		return false
	}
	close(m.cacheDone)
	m.cacheDone = make(chan struct{})
	m.mu.Unlock()
	return true
}

// configureCacheLocked builds a cache with limit mb and installs it. Only the
// cache worker calls it.
func (m *Manager) configureCacheLocked(mb int) error {
	if mb < 0 {
		mb = 0
	}
	m.mu.Lock()
	dir := m.cacheDir
	m.mu.Unlock()

	var c *cache.Cache
	if mb > 0 {
		if _, _, err := cacheAudioDir(dir); err != nil {
			// No dir, or an audio folder the cache cannot use (a link the
			// size limit cannot see through).
			m.dropUnusableCache(err)
			m.log.Warnf("audio cache of %d MiB not applied (it stays %s): %v", mb, m.describeInstalledCache(), err)
			return err
		}
		var err error
		c, err = cache.New(m.log, dir, int64(mb)*MiB)
		if err != nil {
			// Logged here: a size given at startup, or one whose request
			// ended first, has nobody else to report it.
			m.log.Warnf("audio cache of %d MiB not applied (it stays %s): %v", mb, m.describeInstalledCache(), err)
			return err
		}
	}

	m.mu.Lock()
	m.cacheMB = mb
	m.audioCache = c
	m.mu.Unlock()
	m.log.Infof("audio cache: %s", describeCache(dir, mb))
	m.swapPlayer()
	return nil
}

// ClearCache deletes every cached file and starts the cache over (when it is
// enabled). Files held open by a stream that is playing right now cannot be
// deleted on Windows; those are reported and left to the next clear.
//
// The cache worker does it, and finishes it also when the request ends first
// (the request then returns a CacheTimeoutError at ctx's end); only shutdown
// stops it between files. Clears requested while one waits are done once.
func (m *Manager) ClearCache(ctx context.Context) error {
	return m.ChangeCache(ctx, nil, true)
}

// clearCacheFiles deletes the cached files, stopping between files when the
// bridge shuts down.
func (m *Manager) clearCacheFiles() error {
	m.mu.Lock()
	dir := m.cacheDir
	m.mu.Unlock()
	audioDir, exists, err := cacheAudioDir(dir)
	if err != nil || !exists {
		m.dropUnusableCache(err)
		return err // nil: nothing cached
	}

	// Streams that were closed still hold their cached file open until the
	// garbage collector finalises it, and Windows cannot delete an open file:
	// collect first, and retry what is still busy.
	runtime.GC()
	// Retries share one budget, so a cache full of busy files cannot keep the
	// config request past the component's wait.
	retryUntil := time.Now().Add(clearRetryBudget)
	var firstErr error
	var dirs []string
	removed := 0
	werr := filepath.WalkDir(audioDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if creds.IsMissing(err) {
				return nil
			}
			if firstErr == nil {
				firstErr = err
			}
			return nil
		}
		if m.ctx.Err() != nil {
			// Shutting down; what is left is deleted by the next clear.
			if firstErr == nil {
				firstErr = errors.New("the bridge shut down")
			}
			return filepath.SkipAll
		}
		if d.IsDir() {
			if path != audioDir {
				dirs = append(dirs, path)
			}
			return nil
		}
		rerr := os.Remove(path)
		for retry := 0; rerr != nil && !creds.IsMissing(rerr) && retry < 3 && time.Now().Before(retryUntil); retry++ {
			runtime.GC()
			time.Sleep(100 * time.Millisecond)
			rerr = os.Remove(path)
		}
		if rerr != nil && !creds.IsMissing(rerr) {
			if firstErr == nil {
				firstErr = rerr
			}
			return nil
		}
		removed++
		return nil
	})
	if werr != nil && firstErr == nil {
		firstErr = werr
	}
	// Empty folders go too, deepest first; a folder still holding a busy file
	// stays.
	for i := len(dirs) - 1; i >= 0; i-- {
		_ = os.Remove(dirs[i])
	}
	m.log.Infof("audio cache cleared (%d files)", removed)
	if firstErr != nil {
		// %v: a cause of the disk's must not read as a request timeout.
		return fmt.Errorf("some cached files could not be deleted (in use?): %v", firstErr)
	}
	return nil
}

// cacheAudioDir returns the folder below dir that holds the cached files.
// exists is false when there is none yet; an error means it cannot be used:
// no dir, unreadable, or not a plain folder. A link or junction there (a cache
// moved elsewhere by hand) is not supported: go-librespot's size limit does
// not count what is behind it, and clearing through it could delete files the
// cache does not own, so nothing behind it is deleted or counted.
func cacheAudioDir(dir string) (path string, exists bool, err error) {
	if dir == "" {
		return "", false, errors.New("no cache directory configured")
	}
	audioDir := filepath.Join(dir, "audio")
	info, err := os.Lstat(audioDir)
	if err != nil {
		if creds.IsMissing(err) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("the cache folder cannot be read: %v", err)
	}
	if info.Mode()&(fs.ModeSymlink|fs.ModeIrregular) != 0 {
		// Go reports a junction as irregular.
		return "", false, &unusableCacheDirError{fmt.Sprintf("%s is a link or junction, which the cache does not support; nothing behind it is deleted", audioDir), true}
	}
	if !info.IsDir() {
		return "", false, &unusableCacheDirError{fmt.Sprintf("%s is not a folder", audioDir), false}
	}
	return audioDir, true, nil
}

// unusableCacheDirError is a cache folder whose layout the cache cannot use
// (see cacheAudioDir), as opposed to one that cannot be read right now.
type unusableCacheDirError struct {
	msg  string
	link bool // a link or junction: an installed cache would write through it
}

func (e *unusableCacheDirError) Error() string { return e.msg }

// dropUnusableCache turns an installed cache off when err says its folder
// became a link (made while the bridge runs): the installed cache would keep
// writing through it, beyond its size limit's view. (A file in its place
// only makes the cache's writes fail.)
func (m *Manager) dropUnusableCache(err error) {
	var unusable *unusableCacheDirError
	if !errors.As(err, &unusable) || !unusable.link {
		return
	}
	m.mu.Lock()
	installed := m.audioCache != nil
	if installed {
		m.audioCache = nil
		m.cacheMB = 0
	}
	m.mu.Unlock()
	if installed {
		m.log.Warnf("audio cache turned off: %v", err)
		m.swapPlayer()
	}
}

// clearResult is the outcome of one clear batch: every clear numbered up to
// upTo (and after the batch before) was carried out by it.
type clearResult struct {
	upTo uint64
	err  error
}

// errClearOutcomeGone answers a waiter whose clear finished so long ago that
// its batch's outcome was dropped.
var errClearOutcomeGone = errors.New("the cache was cleared, but whether every file went is no longer known")

// maxClearResults bounds cacheClears; a waiter is woken by its batch's end,
// long before that many more batches can run.
const maxClearResults = 32

// clearOutcome is the outcome of the batch that carried out clear number gen:
// the first one up to or past it (a later clear's result does not replace an
// earlier one's). A batch up to floor is no longer kept.
func clearOutcome(results []clearResult, floor, gen uint64) error {
	if gen <= floor {
		return errClearOutcomeGone
	}
	for _, r := range results {
		if r.upTo >= gen {
			return r.err
		}
	}
	return nil
}

// cacheOff reports whether no cache is installed and none is being applied.
func (m *Manager) cacheOff() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.audioCache == nil && m.cacheWantGen <= m.cacheAppliedGen
}

// clearRetryBudget bounds the time ClearCache spends retrying busy files.
const clearRetryBudget = 2 * time.Second

// describeInstalledCache describes the cache in use.
func (m *Manager) describeInstalledCache() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return describeCache(m.cacheDir, m.cacheMB)
}

func describeCache(dir string, mb int) string {
	if mb <= 0 {
		return "off"
	}
	return fmt.Sprintf("on, limit %d MiB, dir %s", mb, dir)
}

// currentCache returns the active cache (nil when off).
func (m *Manager) currentCache() *cache.Cache {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.audioCache
}

// newPlayer builds the stream factory for sess with cache c (nil: no cache).
// The player takes the account country from life, the session's own.
func (m *Manager) newPlayer(sess *session.Session, c *cache.Cache, life *sessionLife) (*player.Player, error) {
	return player.NewPlayer(&player.Options{
		Spclient:             sess.Spclient(),
		AudioKey:             sess.AudioKey(),
		Events:               sess.Events(),
		Log:                  &hitLogger{Logger: m.log, hits: &m.cacheHits},
		Cache:                c,
		CountryCode:          life.Country,
		NormalisationEnabled: false,
	})
}

// swapPlayer gives the current session a player with the active cache. The
// new player goes into a new generation sharing the session, so requests on
// the old one finish with the old player, which is closed after them; nothing
// waits and nothing reconnects.
func (m *Manager) swapPlayer() {
	for {
		m.mu.Lock()
		env, c := m.env, m.audioCache
		m.mu.Unlock()
		if env == nil || env.Session == nil || env.cache == c {
			return
		}
		p, err := m.newPlayer(env.Session, c, env.life)
		if err != nil {
			m.log.WithError(err).Warnf("could not apply the cache setting to the running session; it applies after the next reconnect")
			return
		}

		m.mu.Lock()
		if m.env != env || m.audioCache != c {
			// Replaced, closed or configured again meanwhile: start over with
			// what is current now.
			m.mu.Unlock()
			p.Close()
			continue
		}
		m.installPlayerLocked(env, p, c)
		m.mu.Unlock()
		return
	}
}

// installPlayerLocked replaces the current Env, env, with one that shares its
// session and has player p with cache c. Requests on env finish with its
// player, which is closed after them. The caller holds m.mu.
func (m *Manager) installPlayerLocked(env *Env, p *player.Player, c *cache.Cache) {
	m.env = &Env{Session: env.Session, Player: p, Username: env.Username, DeviceID: env.DeviceID,
		gen: env.gen, cache: c, life: env.life, stream: make(chan struct{}, 1), replaced: make(chan struct{})}
	// Opens still waiting for env's player move to the new one.
	m.retirePlayerLocked(env)
}

// renewPlayer gives the current session a new player if env is still the
// current Env: an open that ran out of time still holds env's player inside
// go-librespot (a stalled CDN chunk), and every later open would wait for it.
func (m *Manager) renewPlayer(env *Env) {
	m.mu.Lock()
	cur, c := m.env, m.audioCache
	m.mu.Unlock()
	if cur != env || env.Session == nil {
		return
	}
	p, err := m.newPlayer(env.Session, c, env.life)
	if err != nil {
		m.log.WithError(err).Warnf("could not replace a player that is stuck in an open")
		return
	}
	m.mu.Lock()
	if m.env != env {
		m.mu.Unlock()
		p.Close()
		return
	}
	m.installPlayerLocked(env, p, c)
	m.mu.Unlock()
	m.log.Infof("an open is still waiting for Spotify's CDN; later opens use a new player")
}

// hitLogger passes everything to the bridge log and counts the library's
// "using cached audio file" line, which is the only signal that a stream came
// from the cache. NewStream calls on one player are serialised (Env.stream),
// so the counter delta around one call belongs to it, except across a cache
// change, when two players can open at once.
type hitLogger struct {
	librespot.Logger
	hits *atomic.Int64
}

func (l *hitLogger) Debugf(format string, args ...interface{}) {
	if strings.HasPrefix(format, "using cached audio file") {
		l.hits.Add(1)
	}
	l.Logger.Debugf(format, args...)
}

func (l *hitLogger) WithField(key string, value interface{}) librespot.Logger {
	return &hitLogger{Logger: l.Logger.WithField(key, value), hits: l.hits}
}

func (l *hitLogger) WithError(err error) librespot.Logger {
	return &hitLogger{Logger: l.Logger.WithError(err), hits: l.hits}
}

// dirSize measures the cached files below the cache root dir; finding the
// folder and walking it both happen in the background, bounded by ctx. It is
// unmeasured when the folder cannot be used (cacheAudioDir), ctx ended first
// (the walk, which can stall inside the file system, then ends on its own),
// or a folder could not be read. err is cacheAudioDir's error, if it
// answered in time.
//
// One measurement per folder runs at a time: a later one waits for it (within
// ctx) instead of starting another, so a cache folder that stopped answering
// holds one stalled walk, not one per request.
func dirSize(ctx context.Context, dir string) (int64, bool, error) {
	type size struct {
		total int64
		ok    bool
		err   error
	}
	slot := measureSlot(dir)
	select {
	case slot <- struct{}{}:
	case <-ctx.Done():
		return 0, false, nil
	}
	result := make(chan size, 1)
	go func() {
		defer func() { <-slot }()
		audioDir, exists, err := cacheAudioDir(dir)
		switch {
		case err != nil:
			result <- size{0, false, err}
		case !exists:
			result <- size{0, true, nil} // nothing cached
		default:
			total, ok := walkSize(ctx, audioDir)
			result <- size{total, ok, nil}
		}
	}()
	select {
	case r := <-result:
		return r.total, r.ok, r.err
	case <-ctx.Done():
		return 0, false, nil
	}
}

var (
	measureMu    sync.Mutex
	measureSlots = make(map[string]chan struct{})
)

// measureSlot is the one-measurement slot of a cache folder.
func measureSlot(dir string) chan struct{} {
	measureMu.Lock()
	defer measureMu.Unlock()
	slot := measureSlots[dir]
	if slot == nil {
		slot = make(chan struct{}, 1)
		measureSlots[dir] = slot
	}
	return slot
}

func walkSize(ctx context.Context, dir string) (int64, bool) {
	var total int64
	finished := true
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			finished = false
			return filepath.SkipAll
		}
		if err != nil {
			if !(path == dir && creds.IsMissing(err)) {
				finished = false
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if strings.HasSuffix(d.Name(), ".tmp") {
			return nil
		}
		if info, ierr := d.Info(); ierr == nil {
			total += info.Size()
		} else if !creds.IsMissing(ierr) {
			finished = false // a file written or evicted meanwhile is fine
		}
		return nil
	})
	return total, finished
}

// parseProduct returns the first product type of a product-info payload.
func parseProduct(payload []byte) string {
	var info struct {
		Products []struct {
			Type string `xml:"type"`
		} `xml:"product"`
	}
	if err := xml.Unmarshal(payload, &info); err != nil || len(info.Products) == 0 {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(info.Products[0].Type))
}
