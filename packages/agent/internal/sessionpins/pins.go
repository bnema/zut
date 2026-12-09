// Package sessionpins stores pinned sessions in a small JSON file next to
// the session index. Pins are keyed by session file path and never change
// session files, so every zut version can still read pinned sessions.
package sessionpins

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/bnema/zut/packages/agent/internal/flock"
)

const (
	fileName = "pins.json"
	// MaxReasonRunes caps a stored pin reason.
	MaxReasonRunes = 200
	lockAttempts   = 50
	lockRetry      = 20 * time.Millisecond
)

// Pin is one pinned session.
type Pin struct {
	Reason   string    `json:"reason,omitempty"`
	PinnedAt time.Time `json:"pinned_at"`
}

type fileFormat struct {
	Version int            `json:"version"`
	Pins    map[string]Pin `json:"pins"`
}

// Store reads and writes the pins file of one zut state root.
type Store struct {
	path string
	now  func() time.Time
}

// Open returns the store for root, the directory that holds sessions/ (the
// same root the session index uses). It does not touch the disk.
func Open(root string) *Store {
	return &Store{path: filepath.Join(root, fileName), now: time.Now}
}

// Path is the pins file path.
func (s *Store) Path() string { return s.path }

// Load returns pins keyed by cleaned session path. A missing file is no
// pins. Pins whose session file no longer exists are left out.
func (s *Store) Load() (map[string]Pin, error) {
	pins, err := s.read()
	if err != nil {
		return nil, err
	}
	for path := range pins {
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			delete(pins, path)
		}
	}
	return pins, nil
}

// Set pins path with reason, replacing an existing reason but keeping the
// original pin time. It returns the stored pin.
func (s *Store) Set(path, reason string) (Pin, error) {
	key := Key(path)
	if key == "" {
		return Pin{}, errors.New("pin: session path is empty")
	}
	var out Pin
	err := s.update(func(pins map[string]Pin) {
		pin, ok := pins[key]
		if !ok {
			pin.PinnedAt = s.now().UTC()
		}
		pin.Reason = NormalizeReason(reason)
		pins[key] = pin
		out = pin
	})
	return out, err
}

// Remove unpins path. Removing a path that is not pinned is not an error.
func (s *Store) Remove(path string) error {
	key := Key(path)
	if key == "" {
		return nil
	}
	return s.update(func(pins map[string]Pin) { delete(pins, key) })
}

// Key normalizes a session path for pin lookup.
func Key(path string) string {
	if strings.TrimSpace(path) == "" {
		return ""
	}
	return filepath.Clean(path)
}

// NormalizeReason drops control characters, collapses whitespace, and caps
// the reason at MaxReasonRunes.
func NormalizeReason(reason string) string {
	reason = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, reason)
	reason = strings.Join(strings.Fields(reason), " ")
	if runes := []rune(reason); len(runes) > MaxReasonRunes {
		reason = strings.TrimSpace(string(runes[:MaxReasonRunes]))
	}
	return reason
}

func (s *Store) read() (map[string]Pin, error) {
	b, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]Pin{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read pins: %w", err)
	}
	var f fileFormat
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("parse pins %s: %w", s.path, err)
	}
	pins := make(map[string]Pin, len(f.Pins))
	for path, pin := range f.Pins {
		if key := Key(path); key != "" {
			pins[key] = pin
		}
	}
	return pins, nil
}

// update runs fn on the current pins under the pins lock and writes the
// result atomically. Stale entries are pruned on every write.
func (s *Store) update(fn func(map[string]Pin)) error {
	lock, err := s.lock()
	if err != nil {
		return err
	}
	defer lock.Close()
	pins, err := s.read()
	if err != nil {
		return err
	}
	fn(pins)
	for path := range pins {
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			delete(pins, path)
		}
	}
	b, err := json.MarshalIndent(fileFormat{Version: 1, Pins: pins}, "", "  ")
	if err != nil {
		return fmt.Errorf("encode pins: %w", err)
	}
	b = append(b, '\n')
	tmp, err := os.CreateTemp(filepath.Dir(s.path), ".pins-*.json")
	if err != nil {
		return fmt.Errorf("write pins: %w", err)
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write pins: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("write pins: %w", err)
	}
	if err := os.Chmod(tmp.Name(), 0o600); err != nil {
		return fmt.Errorf("write pins: %w", err)
	}
	if err := os.Rename(tmp.Name(), s.path); err != nil {
		return fmt.Errorf("write pins: %w", err)
	}
	return nil
}

// lock takes the pins lock, waiting briefly when another zut process
// holds it.
func (s *Store) lock() (*flock.Lock, error) {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return nil, fmt.Errorf("pins: create dir: %w", err)
	}
	for attempt := 0; ; attempt++ {
		lock, err := flock.TryLock(s.path + ".lock")
		if err == nil {
			return lock, nil
		}
		if !errors.Is(err, flock.ErrBusy) || attempt+1 >= lockAttempts {
			return nil, fmt.Errorf("pins: %w", err)
		}
		time.Sleep(lockRetry)
	}
}
