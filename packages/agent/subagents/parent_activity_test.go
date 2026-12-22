package subagents

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/bnema/zut/packages/core"
	"github.com/google/uuid"
)

const parentTestAge = 8 * 24 * time.Hour

type parentFixture struct {
	t           *testing.T
	home        string
	cutoff      time.Time
	old, recent time.Time
}

func newParentFixture(t *testing.T) parentFixture {
	now := time.Now()
	return parentFixture{t: t, home: t.TempDir(), cutoff: now.Add(-7 * 24 * time.Hour), old: now.Add(-parentTestAge), recent: now.Add(-time.Hour)}
}

func (f parentFixture) file(path string, data []byte, at time.Time) string {
	f.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		f.t.Fatal(err)
	}
	if err := os.Chtimes(path, at, at); err != nil {
		f.t.Fatal(err)
	}
	return path
}

// session writes a session header into store and returns its path.
func (f parentFixture) session(store, id, parent string, at time.Time) string {
	f.t.Helper()
	cwd := filepath.Join(f.home, "work")
	line, err := json.Marshal(map[string]any{"type": "meta", "meta": core.SessionMeta{ID: id, Parent: parent, CWD: cwd}})
	if err != nil {
		f.t.Fatal(err)
	}
	return f.file(filepath.Join(core.SessionsDir(store, cwd), uuid.NewString()+".jsonl"), append(line, '\n'), at)
}

func (f parentFixture) corrupt(at time.Time) string {
	f.t.Helper()
	return f.file(filepath.Join(core.SessionsDir(f.home, "elsewhere"), uuid.NewString()+".jsonl"), []byte("{broken"), at)
}

func (f parentFixture) touch(path string, at time.Time) {
	f.t.Helper()
	if err := os.Chtimes(path, at, at); err != nil {
		f.t.Fatal(err)
	}
}

// pruner returns a pruner holding one old child of parent.
func (f parentFixture) pruner(parent string, sessionlessAbsent bool) ResidentPruner {
	f.t.Helper()
	root := filepath.Join(f.home, "subagents")
	oldResidentForPruneOf(f.t, root, parent)
	resolver := NewParentResolver(f.home, f.cutoff)
	resolver.SessionlessAbsent = sessionlessAbsent
	p := ResidentPruner{Root: root, Cutoff: f.cutoff}
	resolver.Bind(f.t.Context(), &p)
	return p
}

func TestParentActivityEligibility(t *testing.T) {
	agentStore := func(f parentFixture) string { return filepath.Join(f.home, "sessions", "agents", "helper") }
	tests := []struct {
		name string
		// setup prepares sessions; an empty result selects the "parent" ID.
		setup    func(f parentFixture) string
		eligible bool
	}{
		{name: "everything old", eligible: true, setup: func(f parentFixture) string {
			f.session(f.home, "parent", "", f.old)
			f.session(f.home, "fork", "parent", f.old)
			f.session(agentStore(f), "grandchild", "fork", f.old)
			return ""
		}},
		{name: "unrelated recent session", eligible: true, setup: func(f parentFixture) string {
			f.session(f.home, "root", "", f.recent)
			f.session(f.home, "parent", "root", f.old)
			f.session(f.home, "sibling", "root", f.recent)
			return ""
		}},
		{name: "recent parent", setup: func(f parentFixture) string {
			f.session(f.home, "parent", "", f.recent)
			return ""
		}},
		{name: "recent fork", setup: func(f parentFixture) string {
			f.session(f.home, "parent", "", f.old)
			f.session(f.home, "fork", "parent", f.recent)
			return ""
		}},
		{name: "recent grandchild", setup: func(f parentFixture) string {
			f.session(f.home, "parent", "", f.old)
			f.session(f.home, "fork", "parent", f.old)
			f.session(f.home, "grandchild", "fork", f.recent)
			return ""
		}},
		{name: "recent fork in another store", setup: func(f parentFixture) string {
			f.session(f.home, "parent", "", f.old)
			f.session(agentStore(f), "fork", "parent", f.recent)
			return ""
		}},
		{name: "recent fork in a foreign bucket", setup: func(f parentFixture) string {
			f.session(f.home, "parent", "", f.old)
			path := f.session(f.home, "fork", "parent", f.recent)
			moved := filepath.Join(core.SessionsDir(f.home, "moved"), "fork.jsonl")
			if err := os.MkdirAll(filepath.Dir(moved), 0o700); err != nil {
				f.t.Fatal(err)
			}
			if err := os.Rename(path, moved); err != nil {
				f.t.Fatal(err)
			}
			return ""
		}},
		{name: "missing parent", setup: func(parentFixture) string { return "" }},
		{name: "cycle", setup: func(f parentFixture) string {
			f.session(f.home, "parent", "fork", f.old)
			f.session(f.home, "fork", "parent", f.old)
			return ""
		}},
		{name: "self cycle", setup: func(f parentFixture) string {
			f.session(f.home, "parent", "parent", f.old)
			return ""
		}},
		{name: "duplicate parent", setup: func(f parentFixture) string {
			f.session(f.home, "parent", "", f.old)
			f.session(agentStore(f), "parent", "", f.old)
			return ""
		}},
		{name: "duplicate descendant", setup: func(f parentFixture) string {
			f.session(f.home, "parent", "", f.old)
			f.session(f.home, "fork", "parent", f.old)
			f.session(agentStore(f), "fork", "parent", f.old)
			return ""
		}},
		{name: "recent unreadable header", setup: func(f parentFixture) string {
			f.session(f.home, "parent", "", f.old)
			f.corrupt(f.recent)
			return ""
		}},
		{name: "old unreadable header", eligible: true, setup: func(f parentFixture) string {
			f.session(f.home, "parent", "", f.old)
			f.corrupt(f.old)
			return ""
		}},
		{name: "daemon alias parent", setup: func(f parentFixture) string {
			line := `{"type":"meta","meta":{"id":"parent","cwd":` + string(mustJSON(f.t, filepath.Join(f.home, "work"))) + `,"daemon_ids":["abcdefabcdef"]}}` + "\n"
			f.file(filepath.Join(core.SessionsDir(f.home, filepath.Join(f.home, "work")), "a.jsonl"), []byte(line), f.old)
			return "abcdefabcdef"
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newParentFixture(t)
			parent := tt.setup(f)
			if parent == "" {
				parent = "parent"
			}
			candidates, notices, err := f.pruner(parent, true).Scan(t.Context())
			if err != nil || len(notices) != 0 {
				t.Fatalf("scan: %v / %v", notices, err)
			}
			if got := len(candidates) == 1; got != tt.eligible {
				t.Fatalf("eligible = %t, want %t", got, tt.eligible)
			}
		})
	}
}

func TestParentActivitySessionless(t *testing.T) {
	for _, absent := range []bool{true, false} {
		f := newParentFixture(t)
		candidates, _, err := f.pruner(RuntimeScopePrefix+uuid.NewString(), absent).Scan(t.Context())
		if err != nil || (len(candidates) == 1) != absent {
			t.Fatalf("absent = %t: candidates %v, %v", absent, candidates, err)
		}
	}
}

func TestParentActivityChangesBeforeDeletion(t *testing.T) {
	tests := []struct {
		name string
		// change runs between the scan and the deletion.
		change  func(f parentFixture, parent, fork string)
		deleted bool
	}{
		{name: "nothing", deleted: true, change: func(parentFixture, string, string) {}},
		{name: "old new fork", deleted: true, change: func(f parentFixture, _, _ string) {
			f.session(f.home, "new", "parent", f.old)
		}},
		{name: "parent touched", change: func(f parentFixture, parent, _ string) { f.touch(parent, f.recent) }},
		{name: "fork touched", change: func(f parentFixture, _, fork string) { f.touch(fork, f.recent) }},
		{name: "new fork", change: func(f parentFixture, _, _ string) {
			f.session(f.home, "new", "parent", f.recent)
		}},
		{name: "new grandchild in a new store", change: func(f parentFixture, _, _ string) {
			f.session(filepath.Join(f.home, "sessions", "agents", "new"), "new", "fork", f.recent)
		}},
		{name: "new unreadable file", change: func(f parentFixture, _, _ string) { f.corrupt(f.recent) }},
		{name: "fork removed", change: func(f parentFixture, _, fork string) {
			if err := os.Remove(fork); err != nil {
				f.t.Fatal(err)
			}
		}},
		{name: "fork replaced", change: func(f parentFixture, _, fork string) {
			data, err := os.ReadFile(fork)
			if err != nil {
				f.t.Fatal(err)
			}
			f.file(fork+".new", data, f.old)
			if err := os.Rename(fork+".new", fork); err != nil {
				f.t.Fatal(err)
			}
		}},
		{name: "old unreadable file", deleted: true, change: func(f parentFixture, _, _ string) { f.corrupt(f.old) }},
		{name: "duplicate appears", change: func(f parentFixture, _, _ string) {
			f.session(f.home, "fork", "parent", f.old)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newParentFixture(t)
			parent := f.session(f.home, "parent", "", f.old)
			fork := f.session(f.home, "fork", "parent", f.old)
			p := f.pruner("parent", false)
			candidates, _, err := p.Scan(t.Context())
			if err != nil || len(candidates) != 1 {
				t.Fatalf("scan: %v, %v", candidates, err)
			}
			tt.change(f, parent, fork)
			err = p.Delete(t.Context(), candidates[0])
			if tt.deleted && runtime.GOOS == "windows" && err != nil {
				t.Skip("Windows keeps children while the lease is held")
			}
			if (err == nil) != tt.deleted {
				t.Fatalf("delete error = %v", err)
			}
			_, statErr := os.Lstat(filepath.Join(p.Root, candidates[0].ID))
			if errors.Is(statErr, os.ErrNotExist) != tt.deleted {
				t.Fatalf("child stat = %v", statErr)
			}
		})
	}
}

func mustJSON(t *testing.T, value any) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return data
}
