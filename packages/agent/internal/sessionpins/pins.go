// Package sessionpins stores pinned sessions in pins.json under the zut
// state root, beside sessions/ and the search index. Pins never change
// session files, so every zut version can still read pinned sessions.
//
// Keys are stored relative to the root, so pins survive a moved state root;
// Load and the write methods take and return absolute, cleaned paths.
package sessionpins

import (
	"bytes"
	"context"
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
	fileName      = "pins.json"
	formatVersion = 1
	// MaxReasonRunes caps a stored pin reason.
	MaxReasonRunes = 200
	// lockWait bounds how long a write waits for another zut process;
	// writes run on the UI loop.
	lockWait  = 200 * time.Millisecond
	lockRetry = 20 * time.Millisecond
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
	root string // absolute and cleaned
	path string
}

// Open returns the store for root, the directory that holds sessions/ (the
// same root the session index uses). It does not touch the disk.
func Open(root string) (*Store, error) {
	if strings.TrimSpace(root) == "" {
		return nil, errors.New("pins: empty root")
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("pins: resolve root: %w", err)
	}
	return &Store{root: abs, path: filepath.Join(abs, fileName)}, nil
}

// Key normalizes a session path for pin lookup: absolute and cleaned.
// It returns "" for an empty or unresolvable path.
func Key(path string) string {
	if strings.TrimSpace(path) == "" {
		return ""
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return ""
	}
	return abs
}

// Load returns pins keyed by Key. A missing or empty file is no pins.
// Pins whose session file is gone are still returned; callers join them
// against existing sessions, and the next write prunes them.
func (s *Store) Load() (map[string]Pin, error) {
	return s.read()
}

// Set pins path with reason, replacing an existing reason but keeping the
// original pin time. versions are other files of the same session: their pins
// are dropped, and the earliest one gives its time when path had no pin. It
// returns the stored pin.
func (s *Store) Set(ctx context.Context, path, reason string, versions ...string) (Pin, error) {
	key, err := s.inRoot(path)
	if err != nil {
		return Pin{}, err
	}
	others, err := s.allInRoot(versions)
	if err != nil {
		return Pin{}, err
	}
	var out Pin
	err = s.update(ctx, func(pins map[string]Pin) {
		pin, ok := pins[key]
		for _, other := range others {
			if old, pinned := pins[other]; pinned && other != key {
				if !ok && (pin.PinnedAt.IsZero() || old.PinnedAt.Before(pin.PinnedAt)) {
					pin.PinnedAt = old.PinnedAt
				}
				delete(pins, other)
			}
		}
		if !ok && pin.PinnedAt.IsZero() {
			pin.PinnedAt = time.Now().UTC()
		}
		pin.Reason = NormalizeReason(reason)
		pins[key] = pin
		out = pin
	})
	return out, err
}

// Remove unpins paths in one write. Removing a path that is not pinned is not
// an error.
func (s *Store) Remove(ctx context.Context, paths ...string) error {
	keys, err := s.allInRoot(paths)
	if err != nil {
		return err
	}
	return s.update(ctx, func(pins map[string]Pin) {
		for _, key := range keys {
			delete(pins, key)
		}
	})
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

// inRoot returns the key of path, which must sit under the store root.
func (s *Store) inRoot(path string) (string, error) {
	key := Key(path)
	if key == "" {
		return "", errors.New("pin: session path is empty")
	}
	if _, ok := s.rel(key); !ok {
		return "", fmt.Errorf("pin: %s is not under the sessions root", path)
	}
	return key, nil
}

func (s *Store) allInRoot(paths []string) ([]string, error) {
	keys := make([]string, len(paths))
	for i, path := range paths {
		key, err := s.inRoot(path)
		if err != nil {
			return nil, err
		}
		keys[i] = key
	}
	return keys, nil
}

// rel converts an absolute key to its stored form, relative to the root.
func (s *Store) rel(key string) (string, bool) {
	rel, err := filepath.Rel(s.root, key)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", false
	}
	return filepath.ToSlash(rel), true
}

func (s *Store) read() (map[string]Pin, error) {
	b, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]Pin{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read pins: %w", err)
	}
	if len(bytes.TrimSpace(b)) == 0 {
		return map[string]Pin{}, nil
	}
	var f fileFormat
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("parse pins %s: %w", s.path, err)
	}
	if f.Version > formatVersion {
		return nil, fmt.Errorf("pins %s: format version %d is newer than this zut supports", s.path, f.Version)
	}
	pins := make(map[string]Pin, len(f.Pins))
	for rel, pin := range f.Pins {
		if rel == "" || strings.HasPrefix(rel, "/") || strings.HasPrefix(rel, `\`) {
			continue
		}
		rel = filepath.FromSlash(rel)
		if filepath.IsAbs(rel) || filepath.VolumeName(rel) != "" {
			continue
		}
		key := filepath.Join(s.root, rel)
		if _, ok := s.rel(key); ok {
			pins[key] = pin
		}
	}
	return pins, nil
}

// update runs fn on the current pins under the pins lock and writes the
// result atomically. Pins whose session file is gone are pruned.
func (s *Store) update(ctx context.Context, fn func(map[string]Pin)) error {
	lock, err := s.lock(ctx)
	if err != nil {
		return err
	}
	defer lock.Close()
	pins, err := s.read()
	if err != nil {
		return err
	}
	fn(pins)
	stored := make(map[string]Pin, len(pins))
	for key, pin := range pins {
		if _, err := os.Stat(key); errors.Is(err, os.ErrNotExist) {
			continue
		}
		if rel, ok := s.rel(key); ok {
			stored[rel] = pin
		}
	}
	b, err := json.MarshalIndent(fileFormat{Version: formatVersion, Pins: stored}, "", "  ")
	if err != nil {
		return fmt.Errorf("encode pins: %w", err)
	}
	return writeAtomic(s.path, append(b, '\n'))
}

// writeAtomic writes data to a 0600 temp file beside path, syncs it and
// renames it over path.
func writeAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".pins-*.json")
	if err != nil {
		return fmt.Errorf("write pins: %w", err)
	}
	name := tmp.Name()
	defer func() {
		if name != "" {
			_ = os.Remove(name)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write pins: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write pins: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("write pins: %w", err)
	}
	if err := os.Rename(name, path); err != nil {
		return fmt.Errorf("write pins: %w", err)
	}
	name = ""
	return nil
}

// lock takes the pins lock, waiting up to lockWait while another zut
// process holds it. It stops early when ctx ends.
func (s *Store) lock(ctx context.Context) (*flock.Lock, error) {
	if err := os.MkdirAll(s.root, 0o700); err != nil {
		return nil, fmt.Errorf("pins: create dir: %w", err)
	}
	deadline := time.NewTimer(lockWait)
	defer deadline.Stop()
	retry := time.NewTicker(lockRetry)
	defer retry.Stop()
	for {
		lock, err := flock.TryLock(s.path + ".lock")
		if err == nil {
			return lock, nil
		}
		if !errors.Is(err, flock.ErrBusy) {
			return nil, fmt.Errorf("pins: %w", err)
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("pins: %w", ctx.Err())
		case <-deadline.C:
			return nil, errors.New("pins: another zut process is updating pins; try again")
		case <-retry.C:
		}
	}
}
