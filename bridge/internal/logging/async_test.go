package logging

import (
	"bytes"
	"strings"
	"sync"
	"testing"
	"time"
)

// blockingWriter stalls every write until released.
type blockingWriter struct {
	release chan struct{}
	mu      sync.Mutex
	buf     bytes.Buffer
}

func (w *blockingWriter) Write(p []byte) (int, error) {
	<-w.release
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

// A stalled log file never blocks the logger; what did not fit is counted,
// and the queued lines are written in order once the file is back.
func TestAsyncNeverBlocks(t *testing.T) {
	w := &blockingWriter{release: make(chan struct{})}
	a := NewAsync(w, 4, "pid=7")
	log := New(a, false)
	begin := time.Now()
	for i := 0; i < 50; i++ {
		log.Infof("line %d", i)
	}
	if took := time.Since(begin); took > time.Second {
		t.Fatalf("logging to a stalled file took %s", took)
	}
	if a.Close(50 * time.Millisecond) {
		t.Fatal("Close reported the queue written while the file is stalled")
	}
	close(w.release)
	if !a.Close(2 * time.Second) {
		t.Fatal("the queue was not written once the file was back")
	}
	out := w.buf.String()
	if !strings.Contains(out, "line 0\r\n") && !strings.Contains(out, "line 0\n") {
		t.Fatalf("the first line is missing:\n%s", out)
	}
	// Every line after the queue filled was dropped: the note is last.
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if last := lines[len(lines)-1]; !strings.Contains(last, "[pid=7] ") || !strings.Contains(last, "log lines dropped") {
		t.Fatalf("the dropped lines are not reported where they were:\n%s", out)
	}
	if strings.Contains(out, "line 49") {
		t.Fatalf("a line written while the queue was full was kept:\n%s", out)
	}
	log.Infof("after close") // dropped, no panic
}
