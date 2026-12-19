package creds

import (
	"errors"
	"fmt"
	"os"
	"syscall"
	"testing"
	"time"
)

// Only "file not found" and "path not found" mean the file is gone: an
// unreachable network path (which Go also counts as os.ErrNotExist) is a
// failure.
func TestIsMissing(t *testing.T) {
	for _, c := range []struct {
		err  error
		want bool
	}{
		{&os.PathError{Op: "open", Path: "x", Err: syscall.Errno(2)}, true},   // ERROR_FILE_NOT_FOUND
		{&os.PathError{Op: "open", Path: "x", Err: syscall.Errno(3)}, true},   // ERROR_PATH_NOT_FOUND
		{&os.PathError{Op: "open", Path: "x", Err: syscall.Errno(53)}, false}, // ERROR_BAD_NETPATH
		{fmt.Errorf("wrapped: %w", os.ErrNotExist), true},
		{errors.New("other"), false},
		{nil, false},
	} {
		if got := IsMissing(c.err); got != c.want {
			t.Errorf("IsMissing(%v) = %v, want %v", c.err, got, c.want)
		}
	}
}

// A reader holding the file for a moment (a bridge reading it before a new
// session) does not make a new login fail to save.
func TestSaveWaitsForAReader(t *testing.T) {
	t.Setenv("APPDATA", t.TempDir())
	first := &Credentials{Username: "tester", DeviceID: "0123456789abcdef0123456789abcdef01234567", Data: []byte{1}}
	if err := first.Save(); err != nil {
		t.Fatal(err)
	}
	path, err := Path()
	if err != nil {
		t.Fatal(err)
	}
	held, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(200 * time.Millisecond)
		held.Close()
	}()
	renewed := &Credentials{Username: "tester", DeviceID: "0123456789abcdef0123456789abcdef01234567", Data: []byte{2}}
	start := time.Now()
	if err := renewed.Save(); err != nil {
		t.Fatalf("saving while the file was read: %v", err)
	}
	got, err := Load()
	if err != nil || len(got.Data) != 1 || got.Data[0] != 2 {
		t.Fatalf("after the save: %+v, %v (want the renewed login)", got, err)
	}
	// The first attempt failed while the file was held: the login on disk was
	// stamped by a retry, not before the wait (a logout meanwhile would
	// otherwise keep a login older than itself).
	if got.SavedAt.Before(start.Add(90 * time.Millisecond)) {
		t.Fatalf("SavedAt %v is %v after the save began; want the retry's stamp", got.SavedAt, got.SavedAt.Sub(start))
	}
}
