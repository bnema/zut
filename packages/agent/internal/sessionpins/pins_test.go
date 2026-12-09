package sessionpins

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func sessionFile(t *testing.T, dir, name string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestSetLoadRemove(t *testing.T) {
	root := t.TempDir()
	s := Open(root)
	first := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	s.now = func() time.Time { return first }
	path := sessionFile(t, root, "a.jsonl")

	pins, err := s.Load()
	if err != nil || len(pins) != 0 {
		t.Fatalf("Load on missing file = %v, %v", pins, err)
	}
	if _, err := s.Set(path, "  fix\nscroll  bug "); err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return first.Add(time.Hour) }
	pin, err := s.Set(path+"/../a.jsonl", "new reason")
	if err != nil {
		t.Fatal(err)
	}
	if pin.Reason != "new reason" || !pin.PinnedAt.Equal(first) {
		t.Fatalf("Set update = %+v, want reason replaced and pin time kept", pin)
	}
	pins, err = s.Load()
	if err != nil || len(pins) != 1 || pins[path].Reason != "new reason" {
		t.Fatalf("Load = %v, %v", pins, err)
	}
	info, err := os.Stat(s.Path())
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("pins file mode = %o, want 600", perm)
	}
	if err := s.Remove(path); err != nil {
		t.Fatal(err)
	}
	if pins, _ := s.Load(); len(pins) != 0 {
		t.Fatalf("after Remove = %v", pins)
	}
}

func TestLoadSkipsMissingSessions(t *testing.T) {
	root := t.TempDir()
	s := Open(root)
	keep := sessionFile(t, root, "keep.jsonl")
	gone := sessionFile(t, root, "gone.jsonl")
	if _, err := s.Set(keep, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Set(gone, "x"); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(gone); err != nil {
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

func TestNormalizeReasonCaps(t *testing.T) {
	long := strings.Repeat("é", MaxReasonRunes+10)
	if got := []rune(NormalizeReason(long)); len(got) != MaxReasonRunes {
		t.Fatalf("len = %d", len(got))
	}
	if got := NormalizeReason("a\tb\x00c"); got != "a b c" {
		t.Fatalf("NormalizeReason = %q", got)
	}
}

func TestLoadRejectsCorruptFile(t *testing.T) {
	root := t.TempDir()
	s := Open(root)
	if err := os.WriteFile(s.Path(), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Load(); err == nil {
		t.Fatal("Load accepted a corrupt pins file")
	}
	if _, err := s.Set(sessionFile(t, root, "a.jsonl"), ""); err == nil {
		t.Fatal("Set overwrote a corrupt pins file")
	}
}
