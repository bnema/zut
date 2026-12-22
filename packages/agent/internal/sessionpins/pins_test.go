package sessionpins

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/bnema/zut/packages/agent/internal/flock"
)

func openStore(t *testing.T, root string) *Store {
	t.Helper()
	s, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func sessionFile(t *testing.T, root, name string) string {
	t.Helper()
	dir := filepath.Join(root, "sessions", "bucket")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func writePins(t *testing.T, root, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, fileName), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestSetLoadRemove(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	s := openStore(t, root)
	path := sessionFile(t, root, "a.jsonl")

	pins, err := s.Load()
	if err != nil || len(pins) != 0 {
		t.Fatalf("Load on missing file = %v, %v", pins, err)
	}
	first, err := s.Set(ctx, path, "  fix\nscroll  bug ")
	if err != nil {
		t.Fatal(err)
	}
	if first.Reason != "fix scroll bug" {
		t.Fatalf("reason = %q", first.Reason)
	}
	second, err := s.Set(ctx, filepath.Join(filepath.Dir(path), "..", "bucket", "a.jsonl"), "new reason")
	if err != nil {
		t.Fatal(err)
	}
	if second.Reason != "new reason" || !second.PinnedAt.Equal(first.PinnedAt) {
		t.Fatalf("Set update = %+v, want reason replaced and pin time %v kept", second, first.PinnedAt)
	}
	pins, err = s.Load()
	if err != nil || len(pins) != 1 || pins[path].Reason != "new reason" {
		t.Fatalf("Load = %v, %v", pins, err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(filepath.Join(root, fileName))
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("pins file mode = %o, want 600", perm)
		}
	}
	if err := s.Remove(ctx, path); err != nil {
		t.Fatal(err)
	}
	if err := s.Remove(ctx, path); err != nil {
		t.Fatalf("Remove of an unpinned path: %v", err)
	}
	if pins, _ := s.Load(); len(pins) != 0 {
		t.Fatalf("after Remove = %v", pins)
	}
}

func TestSetAndRemoveAcrossVersions(t *testing.T) {
	root := t.TempDir()
	s, ctx := openStore(t, root), t.Context()
	first, second, current := sessionFile(t, root, "first"), sessionFile(t, root, "second"), sessionFile(t, root, "current")
	old, err := s.Set(ctx, first, "first")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Set(ctx, second, "second"); err != nil {
		t.Fatal(err)
	}
	moved, err := s.Set(ctx, current, "new", second, first)
	if err != nil || !moved.PinnedAt.Equal(old.PinnedAt) {
		t.Fatalf("moved pin = %+v, %v; want the time of the earliest version %v", moved, err, old.PinnedAt)
	}
	pins, err := s.Load()
	if err != nil || len(pins) != 1 || pins[Key(current)].Reason != "new" {
		t.Fatalf("pins = %+v, %v; want only the current version", pins, err)
	}
	if _, err := s.Set(ctx, first, "again"); err != nil {
		t.Fatal(err)
	}
	if err := s.Remove(ctx, first, filepath.Join(t.TempDir(), "outside.jsonl")); err == nil {
		t.Fatal("removed a path outside the root")
	}
	if pins, _ := s.Load(); len(pins) != 2 {
		t.Fatalf("pins = %+v; a refused removal must change nothing", pins)
	}
	if err := s.Remove(ctx, first, second, current); err != nil {
		t.Fatal(err)
	}
	if pins, _ := s.Load(); len(pins) != 0 {
		t.Fatalf("pins = %+v, want none", pins)
	}
}

func TestPinsSurviveMovedRoot(t *testing.T) {
	ctx := context.Background()
	parent := t.TempDir()
	oldRoot := filepath.Join(parent, "old")
	path := sessionFile(t, oldRoot, "a.jsonl")
	if _, err := openStore(t, oldRoot).Set(ctx, path, "kept"); err != nil {
		t.Fatal(err)
	}
	newRoot := filepath.Join(parent, "new")
	if err := os.Rename(oldRoot, newRoot); err != nil {
		t.Fatal(err)
	}
	pins, err := openStore(t, newRoot).Load()
	if err != nil {
		t.Fatal(err)
	}
	moved := filepath.Join(newRoot, "sessions", "bucket", "a.jsonl")
	if pins[moved].Reason != "kept" {
		t.Fatalf("Load after move = %v", pins)
	}
}

func TestWritePrunesMissingSessions(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	s := openStore(t, root)
	keep := sessionFile(t, root, "keep.jsonl")
	gone := sessionFile(t, root, "gone.jsonl")
	for _, p := range []string{keep, gone} {
		if _, err := s.Set(ctx, p, ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Set(ctx, keep, "again"); err != nil {
		t.Fatal(err)
	}
	pins, err := s.Load()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := pins[gone]; ok || len(pins) != 1 {
		t.Fatalf("Load = %v, want only %s", pins, keep)
	}
}

func TestSetRejectsPathOutsideRoot(t *testing.T) {
	root := t.TempDir()
	outside := sessionFile(t, t.TempDir(), "a.jsonl")
	if _, err := openStore(t, root).Set(context.Background(), outside, ""); err == nil {
		t.Fatal("Set accepted a session outside the root")
	}
}

func TestNormalizeReason(t *testing.T) {
	long := strings.Repeat("é", MaxReasonRunes+10)
	if got := []rune(NormalizeReason(long)); len(got) != MaxReasonRunes {
		t.Fatalf("len = %d", len(got))
	}
	if got := NormalizeReason("a\tb\x00c"); got != "a b c" {
		t.Fatalf("NormalizeReason = %q", got)
	}
}

func TestReadFileStates(t *testing.T) {
	cases := []struct {
		name, content string
		wantErr       bool
	}{
		{"empty", "", false},
		{"blank", " \n", false},
		{"corrupt", "{", true},
		{"newer version", `{"version": 2, "pins": {}}`, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			root := t.TempDir()
			s := openStore(t, root)
			writePins(t, root, c.content)
			pins, err := s.Load()
			if (err != nil) != c.wantErr {
				t.Fatalf("Load err = %v, wantErr %v", err, c.wantErr)
			}
			if err == nil && len(pins) != 0 {
				t.Fatalf("Load = %v", pins)
			}
			_, err = s.Set(context.Background(), sessionFile(t, root, "a.jsonl"), "")
			if (err != nil) != c.wantErr {
				t.Fatalf("Set err = %v, wantErr %v", err, c.wantErr)
			}
		})
	}
}

func TestLoadIgnoresEscapingKeys(t *testing.T) {
	root := t.TempDir()
	writePins(t, root, `{"version": 1, "pins": {"../outside.jsonl": {}, "/abs.jsonl": {}, "sessions/b/ok.jsonl": {"reason": "x"}}}`)
	pins, err := openStore(t, root).Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(pins) != 1 || pins[filepath.Join(root, "sessions", "b", "ok.jsonl")].Reason != "x" {
		t.Fatalf("Load = %v", pins)
	}
}

func TestWriteHonorsHeldLockAndContext(t *testing.T) {
	root := t.TempDir()
	s := openStore(t, root)
	path := sessionFile(t, root, "a.jsonl")
	held, err := flock.TryLock(filepath.Join(root, fileName) + ".lock")
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.Set(ctx, path, ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("Set while another owner held the lock = %v, want context.Canceled", err)
	}
}
