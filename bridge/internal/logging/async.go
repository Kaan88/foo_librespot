package logging

import (
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"
)

// Async hands what is written to one background goroutine that writes it to
// the underlying writer in order, so a stalled disk never holds up the
// bridge (a logout, a reply, the shutdown). When its queue is full, lines are
// dropped and counted; a line saying how many takes their place in the order
// (written before the next line accepted, or at the end).
type Async struct {
	mu      sync.Mutex
	closed  bool
	queue   chan []byte
	dropped atomic.Int64
	done    chan struct{}
	prefix  string // the Logger prefix for its own note, e.g. "pid=123"
}

// NewAsync starts writing to w in the background, keeping at most queue
// writes waiting. If w is an io.Closer, it is closed (in the background) by
// Close. prefix is put in front of its own "lines dropped" note, as the
// Logger's WithPrefix does for every other line ("" for none).
func NewAsync(w io.Writer, queue int, prefix string) *Async {
	a := &Async{queue: make(chan []byte, queue), done: make(chan struct{}), prefix: prefix}
	go a.run(w)
	return a
}

// Write queues a copy of p and never blocks; it always reports success.
func (a *Async) Write(p []byte) (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return len(p), nil
	}
	if n := a.dropped.Load(); n > 0 {
		// The note goes where the dropped lines were, when there is room.
		select {
		case a.queue <- a.droppedNote(n):
			a.dropped.Add(-n)
		default:
			a.dropped.Add(1)
			return len(p), nil
		}
	}
	select {
	case a.queue <- append([]byte(nil), p...):
	default:
		a.dropped.Add(1)
	}
	return len(p), nil
}

func (a *Async) droppedNote(n int64) []byte {
	prefix := ""
	if a.prefix != "" {
		prefix = "[" + a.prefix + "] "
	}
	return []byte(fmt.Sprintf("%s WARN: %s%d log lines dropped (the log file was too slow)\n",
		time.Now().Format("2006-01-02 15:04:05.000"), prefix, n))
}

func (a *Async) run(w io.Writer) {
	defer close(a.done)
	for p := range a.queue {
		_, _ = w.Write(p)
	}
	// Closed: Write no longer runs, so the count is final.
	if n := a.dropped.Load(); n > 0 {
		_, _ = w.Write(a.droppedNote(n))
	}
	if c, ok := w.(io.Closer); ok {
		_ = c.Close()
	}
}

// Close stops taking writes and waits at most wait for the queued ones to be
// written and the writer closed; it reports whether that finished. Later
// writes are dropped.
func (a *Async) Close(wait time.Duration) bool {
	a.mu.Lock()
	if !a.closed {
		a.closed = true
		close(a.queue)
	}
	a.mu.Unlock()
	select {
	case <-a.done:
		return true
	case <-time.After(wait):
		return false
	}
}
