package subagents

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bnema/zut/packages/core"
)

// startedAt writes a session whose header is newer than its file time.
func (f parentFixture) startedAt(id, parent string, started time.Time) {
	f.t.Helper()
	cwd := filepath.Join(f.home, "work")
	line := mustJSON(f.t, map[string]any{"type": "meta", "meta": core.SessionMeta{ID: id, Parent: parent, CWD: cwd, Started: started}})
	f.file(filepath.Join(core.SessionsDir(f.home, cwd), id+".jsonl"), append(line, '\n'), f.old)
}

// The session "mid" between parent and leaf is the unreadable file.
func TestParentActivityUnreadableLineage(t *testing.T) {
	tests := []struct {
		name     string
		setup    func(f parentFixture)
		eligible bool
	}{
		{name: "recent leaf", setup: func(f parentFixture) {
			f.corrupt(f.old)
			f.session(f.home, "leaf", "mid", f.recent)
		}},
		{name: "recent descendant of the leaf", setup: func(f parentFixture) {
			f.corrupt(f.old)
			f.session(f.home, "leaf", "mid", f.old)
			f.session(f.home, "below", "leaf", f.recent)
		}},
		{name: "old leaf", eligible: true, setup: func(f parentFixture) {
			f.corrupt(f.old)
			f.session(f.home, "leaf", "mid", f.old)
		}},
		{name: "deleted parent without unreadable files", eligible: true, setup: func(f parentFixture) {
			f.session(f.home, "leaf", "mid", f.recent)
		}},
		{name: "restored fork", setup: func(f parentFixture) { f.startedAt("new", "parent", f.recent) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newParentFixture(t)
			f.session(f.home, "parent", "", f.old)
			tt.setup(f)
			candidates, _, err := f.pruner("parent", true).Scan(t.Context())
			if err != nil || (len(candidates) == 1) != tt.eligible {
				t.Fatalf("candidates %v, %v; want eligible %t", candidates, err, tt.eligible)
			}
		})
	}
}

// A quiet open session keeps everything when its ancestry cannot be followed.
func TestParentActivityOpenSessionWithUnreadableAncestor(t *testing.T) {
	f := newParentFixture(t)
	f.session(f.home, "parent", "", f.old)
	f.corrupt(f.old)
	leaf := f.session(f.home, "leaf", "mid", f.old)
	root := filepath.Join(f.home, "subagents")
	id := oldResidentForPruneOf(t, root, "parent")
	resolver := NewParentResolver(f.home, f.cutoff)
	p := ResidentPruner{Root: root, Cutoff: f.cutoff}
	resolver.Bind(t.Context(), &p)
	candidates, _, err := p.Scan(t.Context())
	if err != nil || len(candidates) != 1 {
		t.Fatalf("scan: %v, %v", candidates, err)
	}
	resolver.SetOpen([]string{leaf})
	if err := p.Delete(t.Context(), candidates[0]); !errors.Is(err, ErrPruneParentOpen) {
		t.Fatalf("delete error = %v", err)
	}
	if _, err := os.Lstat(filepath.Join(root, id)); err != nil {
		t.Fatal(err)
	}
}
