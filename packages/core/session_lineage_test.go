package core

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
)

type lineageFixture struct {
	t           *testing.T
	home        string
	old, recent time.Time
}

func newLineageFixture(t *testing.T) lineageFixture {
	now := time.Now().Truncate(time.Second)
	return lineageFixture{t: t, home: t.TempDir(), old: now.Add(-8 * 24 * time.Hour), recent: now.Add(-time.Hour)}
}

func (f lineageFixture) do(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f lineageFixture) write(path, content string, at time.Time) string {
	f.t.Helper()
	f.do(os.MkdirAll(filepath.Dir(path), 0o700))
	f.do(os.WriteFile(path, []byte(content), 0o600))
	f.do(os.Chtimes(path, at, at))
	return path
}

func (f lineageFixture) bucket(store string) string {
	return SessionsDir(store, filepath.Join(f.home, "work"))
}

func (f lineageFixture) header(id, parent string, started time.Time) string {
	f.t.Helper()
	line, err := json.Marshal(sessionLine{Type: "meta", Meta: &SessionMeta{ID: id, Parent: parent, CWD: filepath.Join(f.home, "work"), Started: started}})
	f.do(err)
	return string(line) + "\n"
}

// session writes an old session header into store.
func (f lineageFixture) session(store, id, parent string, at time.Time) string {
	f.t.Helper()
	return f.write(filepath.Join(f.bucket(store), uuid.NewString()+".jsonl"), f.header(id, parent, f.old), at)
}

func (f lineageFixture) corrupt(at time.Time) string {
	f.t.Helper()
	return f.write(filepath.Join(f.bucket(f.home), uuid.NewString()+".jsonl"), "{broken", at)
}

func (f lineageFixture) symlink(target, path string) {
	f.t.Helper()
	f.do(os.MkdirAll(filepath.Dir(path), 0o700))
	if err := os.Symlink(target, path); err != nil {
		f.t.Skipf("cannot create symlink: %v", err)
	}
}

func (f lineageFixture) agents() string { return filepath.Join(f.home, "sessions", "agents") }

// countdownContext is cancelled once it has been asked left times.
type countdownContext struct {
	context.Context
	left *int
}

func (c countdownContext) Done() <-chan struct{} {
	if *c.left--; *c.left >= 0 {
		return nil
	}
	done := make(chan struct{})
	close(done)
	return done
}

func (c countdownContext) Err() error {
	if *c.left < 0 {
		return context.Canceled
	}
	return nil
}

func TestSessionLineageRefresh(t *testing.T) {
	missing := func(f lineageFixture) string { return filepath.Join(f.home, "nowhere") }
	tests := []struct {
		name    string
		setup   func(f lineageFixture)
		wantErr bool
	}{
		{name: "no sessions directory", setup: func(lineageFixture) {}},
		{name: "store without sessions", setup: func(f lineageFixture) {
			f.do(os.MkdirAll(filepath.Join(f.agents(), "empty"), 0o700))
		}},
		{name: "stray files", setup: func(f lineageFixture) {
			f.write(filepath.Join(f.agents(), "notes"), "x", f.old)
			f.write(filepath.Join(f.home, "sessions", "0123456789abcdef"), "x", f.old)
		}},
		{name: "sessions is a file", wantErr: true, setup: func(f lineageFixture) {
			f.write(filepath.Join(f.home, "sessions"), "x", f.old)
		}},
		{name: "agents is a file", wantErr: true, setup: func(f lineageFixture) { f.write(f.agents(), "x", f.old) }},
		{name: "dangling sessions link", wantErr: true, setup: func(f lineageFixture) {
			f.symlink(missing(f), filepath.Join(f.home, "sessions"))
		}},
		{name: "dangling agents link", wantErr: true, setup: func(f lineageFixture) { f.symlink(missing(f), f.agents()) }},
		{name: "dangling store link", wantErr: true, setup: func(f lineageFixture) {
			f.symlink(missing(f), filepath.Join(f.agents(), "gone"))
		}},
		{name: "dangling bucket link", wantErr: true, setup: func(f lineageFixture) {
			f.symlink(missing(f), f.bucket(f.home))
		}},
		{name: "dangling session link", wantErr: true, setup: func(f lineageFixture) {
			f.symlink(missing(f), filepath.Join(f.bucket(f.home), "gone.jsonl"))
		}},
		{name: "unlistable bucket", wantErr: true, setup: func(f lineageFixture) {
			if runtime.GOOS == "windows" || os.Geteuid() == 0 {
				f.t.Skip("permissions do not restrict this user")
			}
			f.session(f.home, "parent", "", f.old)
			f.do(os.Chmod(f.bucket(f.home), 0))
			f.t.Cleanup(func() { _ = os.Chmod(f.bucket(f.home), 0o700) })
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newLineageFixture(t)
			tt.setup(f)
			if err := NewSessionLineage(f.home).Refresh(t.Context()); (err != nil) != tt.wantErr {
				t.Fatalf("Refresh error = %v, wantErr %t", err, tt.wantErr)
			}
		})
	}
}

func TestSessionLineageRefreshCancelled(t *testing.T) {
	f := newLineageFixture(t)
	for range 10 {
		f.session(f.home, uuid.NewString(), "", f.old)
	}
	left := 3
	l := NewSessionLineage(f.home)
	if err := l.Refresh(countdownContext{t.Context(), &left}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Refresh error = %v", err)
	}
	if _, err := l.Activity("parent", false); err == nil {
		t.Fatal("a cancelled index answered")
	}
}

func TestSessionLineageRefreshChangedFiles(t *testing.T) {
	tests := []struct {
		name    string
		change  func(f lineageFixture, path string)
		wantErr bool // of Refresh
		refused bool // by Activity
	}{
		{name: "appended row", change: func(f lineageFixture, path string) {
			f.write(path, f.header("fork", "parent", f.old)+"{\"type\":\"message\"}\n", f.recent)
		}},
		{name: "parent rewritten in place", wantErr: true, change: func(f lineageFixture, path string) {
			f.write(path, f.header("fork", "other", f.old), f.recent)
		}},
		{name: "header broken in place", wantErr: true, change: func(f lineageFixture, path string) {
			f.write(path, "{broken", f.recent)
		}},
		{name: "replaced by the same content", refused: true, change: func(f lineageFixture, path string) {
			f.write(path+".new", f.header("fork", "parent", f.old), f.old)
			f.do(os.Rename(path+".new", path))
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newLineageFixture(t)
			f.session(f.home, "parent", "", f.old)
			path := f.session(f.home, "fork", "parent", f.old)
			l := NewSessionLineage(f.home)
			f.do(l.Refresh(t.Context()))
			tt.change(f, path)
			// A refused change stays refused.
			for range 2 {
				if err := l.Refresh(t.Context()); (err != nil) != tt.wantErr {
					t.Fatalf("Refresh error = %v, wantErr %t", err, tt.wantErr)
				}
				for _, verify := range []bool{false, true} {
					if _, err := l.Activity("parent", verify); (err != nil) != (tt.wantErr || tt.refused) {
						t.Fatalf("Activity error = %v", err)
					}
				}
			}
		})
	}
}

func TestSessionLineageUnchanged(t *testing.T) {
	type paths struct{ parent, unreadable, orphan string }
	tests := []struct {
		name      string
		change    func(f lineageFixture, p paths)
		unchanged bool
	}{
		{name: "nothing", unchanged: true, change: func(lineageFixture, paths) {}},
		{name: "append to a readable session", unchanged: true, change: func(f lineageFixture, p paths) {
			f.write(p.parent, f.header("parent", "", f.old)+"{}\n", f.recent)
		}},
		{name: "new file", change: func(f lineageFixture, _ paths) { f.session(f.home, "new", "", f.old) }},
		{name: "new bucket", change: func(f lineageFixture, _ paths) {
			f.do(os.Mkdir(SessionsDir(f.home, "/other"), 0o700))
		}},
		{name: "new store", change: func(f lineageFixture, _ paths) { f.session(filepath.Join(f.agents(), "new"), "new", "", f.old) }},
		{name: "removed file", change: func(f lineageFixture, p paths) { f.do(os.Remove(p.parent)) }},
		{name: "renamed file", change: func(f lineageFixture, p paths) { f.do(os.Rename(p.parent, p.parent+".moved.jsonl")) }},
		{name: "unreadable file rewritten", change: func(f lineageFixture, p paths) { f.write(p.unreadable, "{broken", f.recent) }},
		{name: "orphan written", change: func(f lineageFixture, p paths) {
			f.do(os.Chtimes(p.orphan, f.recent, f.recent))
		}},
	}
	for _, tt := range tests {
		// Directories that just changed are compared by name, older ones by
		// modification time.
		for _, aged := range []bool{false, true} {
			t.Run(tt.name+map[bool]string{false: " in fresh directories", true: " in old directories"}[aged], func(t *testing.T) {
				f := newLineageFixture(t)
				p := paths{
					parent:     f.session(f.home, "parent", "", f.old),
					unreadable: f.corrupt(f.old),
					orphan:     f.session(f.home, "orphan", "gone", f.old),
				}
				f.do(os.MkdirAll(f.agents(), 0o700))
				if aged {
					f.do(filepath.WalkDir(f.home, func(path string, entry os.DirEntry, err error) error {
						if err != nil || !entry.IsDir() {
							return err
						}
						return os.Chtimes(path, f.old, f.old)
					}))
				}
				l := NewSessionLineage(f.home)
				f.do(l.Refresh(t.Context()))
				tt.change(f, p)
				if got := l.Unchanged(); got != tt.unchanged {
					t.Fatalf("Unchanged = %t, want %t", got, tt.unchanged)
				}
			})
		}
	}
}

// The directory of a linked session file says nothing about its target.
func TestSessionLineageUnchangedLinkedSession(t *testing.T) {
	for _, tt := range []struct {
		name   string
		change func(f lineageFixture, target string)
	}{
		{name: "target replaced", change: func(f lineageFixture, target string) {
			f.write(target+".new", f.header("other", "", f.old), f.old)
			f.do(os.Rename(target+".new", target))
		}},
		{name: "target written", change: func(f lineageFixture, target string) { f.do(os.Chtimes(target, f.recent, f.recent)) }},
		{name: "target removed", change: func(f lineageFixture, target string) { f.do(os.Remove(target)) }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newLineageFixture(t)
			target := f.write(filepath.Join(f.t.TempDir(), "s.jsonl"), f.header("linked", "", f.old), f.old)
			f.symlink(target, filepath.Join(f.bucket(f.home), "linked.jsonl"))
			l := NewSessionLineage(f.home)
			f.do(l.Refresh(t.Context()))
			if !l.Unchanged() {
				t.Fatal("changed before any change")
			}
			tt.change(f, target)
			if l.Unchanged() {
				t.Fatal("change of a link target not noticed")
			}
		})
	}
}

func TestSessionLineageActivity(t *testing.T) {
	future := time.Now().Truncate(time.Second).Add(24 * time.Hour)
	tests := []struct {
		name string
		// setup returns the expected activity; zero expects an error.
		setup func(f lineageFixture) time.Time
	}{
		{name: "newest descendant", setup: func(f lineageFixture) time.Time {
			f.session(f.home, "parent", "", f.old)
			f.session(f.home, "fork", "parent", f.old)
			f.session(filepath.Join(f.agents(), "a"), "leaf", "fork", f.recent)
			return f.recent
		}},
		{name: "parent started after its mtime", setup: func(f lineageFixture) time.Time {
			f.write(filepath.Join(f.bucket(f.home), "p.jsonl"), f.header("parent", "", f.recent), f.old)
			return f.recent
		}},
		{name: "fork started after its mtime", setup: func(f lineageFixture) time.Time {
			f.session(f.home, "parent", "", f.old)
			f.write(filepath.Join(f.bucket(f.home), "f.jsonl"), f.header("fork", "parent", f.recent), f.old)
			return f.recent
		}},
		{name: "future mtime", setup: func(f lineageFixture) time.Time {
			f.session(f.home, "parent", "", future)
			return future
		}},
		{name: "linked store", setup: func(f lineageFixture) time.Time {
			f.session(f.home, "parent", "", f.old)
			store := f.t.TempDir()
			f.session(store, "fork", "parent", f.recent)
			f.symlink(store, filepath.Join(f.agents(), "linked"))
			return f.recent
		}},
		{name: "missing", setup: func(lineageFixture) time.Time { return time.Time{} }},
		{name: "duplicate", setup: func(f lineageFixture) time.Time {
			f.session(f.home, "parent", "", f.old)
			f.session(f.home, "parent", "", f.old)
			return time.Time{}
		}},
		{name: "cycle", setup: func(f lineageFixture) time.Time {
			f.session(f.home, "parent", "fork", f.old)
			f.session(f.home, "fork", "parent", f.old)
			return time.Time{}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newLineageFixture(t)
			want := tt.setup(f)
			l := NewSessionLineage(f.home)
			f.do(l.Refresh(t.Context()))
			for _, verify := range []bool{false, true} {
				got, err := l.Activity("parent", verify)
				if (err != nil) != want.IsZero() || !got.Equal(want) {
					t.Fatalf("Activity(verify %t) = %v, %v; want %v", verify, got, err, want)
				}
			}
		})
	}
}

func TestSessionLineageAncestors(t *testing.T) {
	tests := []struct {
		name string
		// setup returns the open transcript; nil want expects an error.
		setup func(f lineageFixture) string
		want  []string
	}{
		{name: "chain", want: []string{"leaf", "mid", "root"}, setup: func(f lineageFixture) string {
			f.session(f.home, "root", "", f.old)
			f.session(f.home, "mid", "root", f.old)
			return f.session(f.home, "leaf", "mid", f.old)
		}},
		{name: "outside the stores", want: []string{"leaf", "root"}, setup: func(f lineageFixture) string {
			f.session(f.home, "root", "", f.old)
			return f.write(filepath.Join(f.t.TempDir(), "leaf.jsonl"), f.header("leaf", "root", f.old), f.old)
		}},
		{name: "deleted ancestor", want: []string{"leaf", "mid"}, setup: func(f lineageFixture) string {
			return f.session(f.home, "leaf", "mid", f.old)
		}},
		{name: "ancestor that may be unreadable", setup: func(f lineageFixture) string {
			f.corrupt(f.old)
			return f.session(f.home, "leaf", "mid", f.old)
		}},
		{name: "unreadable transcript", setup: func(f lineageFixture) string { return f.corrupt(f.old) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newLineageFixture(t)
			path := tt.setup(f)
			l := NewSessionLineage(f.home)
			f.do(l.Refresh(t.Context()))
			got, err := l.Ancestors(path)
			if (err != nil) != (tt.want == nil) || !slices.Equal(got, tt.want) {
				t.Fatalf("Ancestors = %v, %v; want %v", got, err, tt.want)
			}
		})
	}
}
