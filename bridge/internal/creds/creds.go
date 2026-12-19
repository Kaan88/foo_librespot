// Package creds stores the reusable Spotify credentials between CLI runs.
package creds

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// Version is bumped when the on-disk shape changes incompatibly.
const Version = 1

// Credentials is the persisted login. Data is the stored-credentials blob
// returned by go-librespot's accesspoint (encoding/json stores []byte as
// base64).
type Credentials struct {
	Version    int       `json:"version"`
	DeviceID   string    `json:"device_id"`
	DeviceType int32     `json:"device_type"`
	Username   string    `json:"username"`
	Data       []byte    `json:"data"`
	SavedAt    time.Time `json:"saved_at"`
}

// Dir returns %APPDATA%\foo_librespot (os.UserConfigDir on Windows).
func Dir() (string, error) {
	base, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("resolving user config dir: %w", err)
	}
	return filepath.Join(base, "foo_librespot"), nil
}

// Path returns the credentials file path.
func Path() (string, error) {
	dir, err := Dir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "credentials.json"), nil
}

// Load reads the credentials file. A missing file returns os.ErrNotExist
// wrapped so callers can tell "not logged in" from a damaged file.
func Load() (*Credentials, error) {
	path, err := Path()
	if err != nil {
		return nil, err
	}

	raw, err := readRetrying(path)
	if err != nil {
		if IsMissing(err) {
			return nil, fmt.Errorf("no stored credentials at %s: %w", path, os.ErrNotExist)
		}
		// %v: an unreachable network path must not read as a missing file.
		return nil, fmt.Errorf("reading credentials: %v", err)
	}

	var c Credentials
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", path, err)
	}
	if c.Version != Version {
		return nil, fmt.Errorf("%s has version %d, expected %d", path, c.Version, Version)
	}
	if len(c.DeviceID) == 0 || c.Username == "" || len(c.Data) == 0 {
		return nil, fmt.Errorf("%s is incomplete; run login again", path)
	}
	return &c, nil
}

// Save writes the credentials atomically (temp file + rename) with owner-only
// permissions where the platform supports them.
func (c *Credentials) Save() error {
	c.Version = Version

	dir, err := Dir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("creating %s: %w", dir, err)
	}

	path := filepath.Join(dir, "credentials.json")
	// Windows refuses to replace a file that is open: a reader (a running
	// bridge reading it before a new session, a scanner) holds it for a
	// moment. Each attempt stamps and writes the login again, so a retry
	// never publishes a stamp from before its wait: SavedAt is taken at the
	// start of the attempt whose rename publishes it (a logout that falls
	// inside that one attempt still sees the login as older than itself).
	for i := 0; ; i++ {
		err := c.saveOnce(dir, path)
		if err == nil {
			return nil
		}
		if i == 4 || !errors.Is(err, errReplace) {
			return err
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// errReplace marks a failed rename over credentials.json (worth retrying).
var errReplace = errors.New("replacing credentials.json")

func (c *Credentials) saveOnce(dir, path string) error {
	c.SavedAt = time.Now().UTC()
	raw, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return fmt.Errorf("encoding credentials: %w", err)
	}

	tmp, err := os.CreateTemp(dir, "credentials-*.tmp")
	if err != nil {
		return fmt.Errorf("creating temp file: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)

	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return fmt.Errorf("writing credentials: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("closing credentials: %w", err)
	}
	_ = os.Chmod(tmpName, 0o600)

	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("%w: %w", errReplace, err)
	}
	return nil
}

// RemoveSavedBefore deletes the credentials file if it holds a login saved
// before t (the moment a logout began), and reports whether it did. A login
// saved after t (by "login" in another process) is kept, and so is a file that
// is already gone. A file whose time cannot be read counts as saved before t.
// Reading and deleting are two steps: a login saved in the instant between
// them is deleted too (the user then logs in again).
func RemoveSavedBefore(t time.Time) (bool, error) {
	path, err := Path()
	if err != nil {
		return false, err
	}
	raw, err := readRetrying(path)
	if IsMissing(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var c Credentials
	if json.Unmarshal(raw, &c) == nil && c.SavedAt.After(t) {
		return false, ErrSavedLater
	}
	return removeRetrying(path)
}

// ErrSavedLater is RemoveSavedBefore keeping a login saved after the logout
// began.
var ErrSavedLater = errors.New("a newer login was saved meanwhile")

// readRetrying reads a file another process (a scanner, another logout
// deleting it) may hold open for a moment.
func readRetrying(path string) ([]byte, error) {
	var raw []byte
	var err error
	for i := 0; i < 5; i++ {
		if raw, err = os.ReadFile(path); err == nil || IsMissing(err) {
			return raw, err
		}
		time.Sleep(100 * time.Millisecond)
	}
	return raw, err
}

// removeRetrying deletes a file another process (a scanner, a backup) may
// hold open for a moment, and reports whether it deleted it (false: already
// gone). On Windows, several callers deleting one file at once may each be
// told they did.
func removeRetrying(path string) (bool, error) {
	var err error
	for i := 0; i < 5; i++ {
		if err = os.Remove(path); err == nil {
			return true, nil
		}
		if IsMissing(err) {
			return false, nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return false, err
}

// IsMissing reports whether err says the file is not there. On Windows, Go
// also counts an unreachable network path (ERROR_BAD_NETPATH and the like) as
// os.ErrNotExist: that is a failure here, not a missing file, so for a
// Windows error only "file not found" and "path not found" count.
func IsMissing(err error) bool {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		const fileNotFound, pathNotFound = 2, 3 // ERROR_FILE_NOT_FOUND, ERROR_PATH_NOT_FOUND
		return errno == fileNotFound || errno == pathNotFound
	}
	return errors.Is(err, os.ErrNotExist)
}

// NewDeviceID returns a fresh 20-byte Spotify device id as lowercase hex.
func NewDeviceID() (string, error) {
	b := make([]byte, 20)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generating device id: %w", err)
	}
	return hex.EncodeToString(b), nil
}
