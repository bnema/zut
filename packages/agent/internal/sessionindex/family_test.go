package sessionindex

import (
	"context"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
)

func familyMessage(role provider.Role, text string, at time.Time) provider.Message {
	m := msg(role, text)
	m.Time = at
	return m
}

func familyRoot(t *testing.T, root, cwd string, messages ...provider.Message) string {
	t.Helper()
	return newRootSession(t, root, cwd, messages...)
}

func familyBranch(t *testing.T, parent, root, cwd string, forkPoint int, hidden bool, messages ...provider.Message) string {
	t.Helper()
	var path string
	var err error
	if hidden {
		path, err = core.BranchSessionHidden(parent, root, cwd, "v", forkPoint)
	} else {
		path, err = core.BranchSession(parent, root, cwd, "v", forkPoint)
	}
	if err != nil {
		t.Fatal(err)
	}
	if len(messages) > 0 {
		appendSession(t, path, messages...)
	}
	return path
}

func familyQuery(t *testing.T, x *Index, text string, mode Mode) Result {
	t.Helper()
	r, err := x.Query(context.Background(), Query{Text: text, Mode: mode})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// familyMatch returns the result row of path. Rows of files written in the
// same clock tick have no stable order, so tests look them up.
func familyMatch(t *testing.T, r Result, path string) SessionMatch {
	t.Helper()
	for _, m := range r.Sessions {
		if m.Doc.Path == path {
			return m
		}
	}
	t.Fatalf("no result row for %q in %+v", path, r.Sessions)
	return SessionMatch{}
}

func TestFamilyEditedMessageAndSessionsMode(t *testing.T) {
	root, cwd := t.TempDir(), t.TempDir()
	base := time.Unix(1_700_000_000, 0)
	x := openTestIndex(t, root)
	parent := familyRoot(t, root, cwd,
		familyMessage(provider.RoleUser, "u1 shared", base.Add(1*time.Second)),
		familyMessage(provider.RoleAssistant, "a1 shared", base.Add(2*time.Second)),
		familyMessage(provider.RoleUser, "u2-old obsolete", base.Add(3*time.Second)),
		familyMessage(provider.RoleAssistant, "a2-old obsolete", base.Add(4*time.Second)),
	)
	branch := familyBranch(t, parent, root, cwd, 2, true,
		familyMessage(provider.RoleUser, "u2-new replacement", base.Add(5*time.Second)),
	)
	mustUpdate(t, x)

	recent, err := x.Recent(context.Background(), "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(recent) != 1 || recent[0].Path != branch || !reflect.DeepEqual(recent[0].Versions, []string{parent}) || recent[0].Older {
		t.Fatalf("recent = %+v", recent)
	}
	for _, word := range []string{"u1", "replacement"} {
		r := familyQuery(t, x, word, ModeMessages)
		if len(r.Sessions) != 1 || r.Sessions[0].Doc.Path != branch || r.Sessions[0].Doc.Older {
			t.Fatalf("%q = %+v", word, r.Sessions)
		}
		if word == "u1" && r.Sessions[0].Count != 1 {
			t.Fatalf("copied shared row counted %d times", r.Sessions[0].Count)
		}
	}
	r := familyQuery(t, x, "obsolete", ModeMessages)
	if len(r.Sessions) != 1 || r.Sessions[0].Doc.Path != parent || !r.Sessions[0].Doc.Older || len(r.Sessions[0].Doc.Versions) != 0 {
		t.Fatalf("old-only query = %+v", r.Sessions)
	}

	// A word in both the edited and the replaced message: one row per
	// version, each with its own message only.
	r = familyQuery(t, x, "u2", ModeMessages)
	if len(r.Sessions) != 2 {
		t.Fatalf("edited rows = %+v", r.Sessions)
	}
	for path, older := range map[string]bool{branch: false, parent: true} {
		m := familyMatch(t, r, path)
		if m.Doc.Older != older || m.Count != 1 || !reflect.DeepEqual(seqs(m), []int{2}) || m.Hits[0].Path != path {
			t.Fatalf("edited row of %q = %+v", path, m)
		}
	}

	r = familyQuery(t, x, "u1 replacement", ModeSessions)
	if len(r.Sessions) != 1 || r.Sessions[0].Doc.Path != branch {
		t.Fatalf("shared+new session query = %+v", r.Sessions)
	}
	if r := familyQuery(t, x, "obsolete replacement", ModeSessions); len(r.Sessions) != 0 {
		t.Fatalf("old+new tokens should not match one version: %+v", r.Sessions)
	}
}

func TestFamilyCompactedParentHistoryAndSnippets(t *testing.T) {
	root, cwd := t.TempDir(), t.TempDir()
	base := time.Unix(1_700_000_200, 0)
	x := openTestIndex(t, root)
	parent := familyRoot(t, root, cwd,
		familyMessage(provider.RoleUser, "ancient unique", base.Add(time.Second)),
		familyMessage(provider.RoleAssistant, "ancient answer", base.Add(2*time.Second)),
	)
	s, _, err := core.OpenSession(parent)
	if err != nil {
		t.Fatal(err)
	}
	summary := familyMessage(provider.RoleUser, "generated summary", base.Add(3*time.Second))
	summary.Meta = map[string]string{"compaction": "true"}
	if err := s.AppendCompaction([]provider.Message{
		summary,
		familyMessage(provider.RoleUser, "tail question", base.Add(4*time.Second)),
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	branch := familyBranch(t, parent, root, cwd, 2, true,
		familyMessage(provider.RoleAssistant, "new answer", base.Add(5*time.Second)),
	)
	mustUpdate(t, x)

	r := familyQuery(t, x, "ancient", ModeMessages)
	if len(r.Sessions) != 1 || r.Sessions[0].Doc.Path != branch || r.Sessions[0].Count != 2 {
		t.Fatalf("ancient query = %+v", r.Sessions)
	}
	ref := r.Sessions[0].Hits[0]
	if ref.Path != parent {
		t.Fatalf("ancient hit path = %q, want parent %q", ref.Path, parent)
	}
	snips, err := x.Snippets(context.Background(), []HitRef{ref})
	if err != nil || len(snips) != 1 || snips[0].Text != "ancient unique" {
		t.Fatalf("snips = %+v, %v", snips, err)
	}
	if r := familyQuery(t, x, "generated", ModeMessages); len(r.Sessions) != 0 {
		t.Fatalf("compaction summary indexed: %+v", r.Sessions)
	}
	if doc := indexedDoc(t, x, branch); !doc.LastUserAt.Equal(base.Add(4 * time.Second)) {
		t.Fatalf("summary affected LastUserAt = %v", doc.LastUserAt)
	}
}

func TestFamilyBranchOfBranchSiblingsAndParentWrites(t *testing.T) {
	root, cwd := t.TempDir(), t.TempDir()
	base := time.Unix(1_700_000_300, 0)
	x := openTestIndex(t, root)
	parent := familyRoot(t, root, cwd, familyMessage(provider.RoleUser, "root message", base.Add(time.Second)))
	first := familyBranch(t, parent, root, cwd, 1, true,
		familyMessage(provider.RoleUser, "first write", base.Add(2*time.Second)),
	)
	familyBranch(t, first, root, cwd, 2, true,
		familyMessage(provider.RoleUser, "second write", base.Add(3*time.Second)),
	)
	sibling := familyBranch(t, parent, root, cwd, 1, true,
		familyMessage(provider.RoleUser, "sibling write", base.Add(4*time.Second)),
	)
	mustUpdate(t, x)
	recent, err := x.Recent(context.Background(), "", 0)
	if err != nil || len(recent) != 1 || recent[0].Path != sibling || len(recent[0].Versions) != 3 {
		t.Fatalf("siblings recent = %+v, %v", recent, err)
	}

	appendSession(t, parent, familyMessage(provider.RoleUser, "parent newer", base.Add(5*time.Second)))
	mustUpdate(t, x)
	recent, err = x.Recent(context.Background(), "", 0)
	if err != nil || len(recent) != 1 || recent[0].Path != parent {
		t.Fatalf("parent write did not win: %+v, %v", recent, err)
	}
}

// The last prompt of a branch may hold no searchable text.
func TestFamilyImagePromptMakesBranchCurrent(t *testing.T) {
	base := time.Unix(1_700_000_250, 0)
	for name, content := range map[string][]provider.Content{
		"image only":  {provider.ImageBlock{MimeType: "image/png", Data: []byte{1}}},
		"large image": {provider.TextBlock{Text: "look"}, provider.ImageBlock{MimeType: "image/png", Data: make([]byte, 1<<20)}},
	} {
		t.Run(name, func(t *testing.T) {
			root, cwd := t.TempDir(), t.TempDir()
			x := openTestIndex(t, root)
			parent := familyRoot(t, root, cwd,
				familyMessage(provider.RoleUser, "q1", base.Add(time.Second)),
				familyMessage(provider.RoleUser, "q2", base.Add(2*time.Second)),
			)
			branch := familyBranch(t, parent, root, cwd, 1, true)
			mustUpdate(t, x)
			appendSession(t, branch, provider.Message{Role: provider.RoleUser, Content: content, Time: base.Add(3 * time.Second)})
			mustUpdate(t, x)
			docs, err := x.Recent(context.Background(), "", 0)
			if err != nil || len(docs) != 1 || docs[0].Path != branch {
				t.Fatalf("recent = %+v, %v; want the branch", docs, err)
			}
			full := buildDoc(context.Background(), scanJob{path: branch, root: root}, Options{}).doc
			if got := indexedDoc(t, x, branch); !sameStoredDoc(got, full) {
				t.Fatalf("append doc = %+v\nfull doc = %+v", got, full)
			}
		})
	}
}

func TestFamilyUnwrittenBranchDoesNotReplaceParent(t *testing.T) {
	root, cwd := t.TempDir(), t.TempDir()
	base := time.Unix(1_700_000_400, 0)
	x := openTestIndex(t, root)
	parent := familyRoot(t, root, cwd, familyMessage(provider.RoleUser, "root message", base.Add(5*time.Second)))
	branch := familyBranch(t, parent, root, cwd, 1, true)
	// Opening a branch does not append a user row or change LastUserAt.
	s, _, err := core.OpenSession(branch)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	mustUpdate(t, x)
	recent, err := x.Recent(context.Background(), "", 0)
	if err != nil || len(recent) != 1 || recent[0].Path != parent {
		t.Fatalf("unwritten branch won: %+v, %v", recent, err)
	}
}

func TestFamilyVoluntaryForkStartsSeparateFamily(t *testing.T) {
	root, cwd := t.TempDir(), t.TempDir()
	base := time.Unix(1_700_000_500, 0)
	x := openTestIndex(t, root)
	parent := familyRoot(t, root, cwd, familyMessage(provider.RoleUser, "root message", base.Add(time.Second)))
	fork := familyBranch(t, parent, root, cwd, 1, false)
	hidden := familyBranch(t, fork, root, cwd, 1, true,
		familyMessage(provider.RoleUser, "hidden newer", base.Add(2*time.Second)),
	)
	mustUpdate(t, x)
	recent, err := x.Recent(context.Background(), "", 0)
	if err != nil || len(recent) != 2 {
		t.Fatalf("recent = %+v, %v", recent, err)
	}
	byPath := make(map[string]SessionDoc)
	for _, d := range recent {
		byPath[d.Path] = d
	}
	if _, ok := byPath[parent]; !ok {
		t.Fatalf("parent family missing: %+v", recent)
	}
	if d := byPath[hidden]; d.Path != hidden || !reflect.DeepEqual(d.Versions, []string{fork}) {
		t.Fatalf("fork family = %+v", recent)
	}
}

func TestNewFamilySet(t *testing.T) {
	doc := func(path, id, parent string, hidden bool) docEntry {
		return docEntry{SessionDoc: SessionDoc{Path: path, ID: id, Parent: parent, Hidden: hidden}}
	}
	excluded := doc("/parent", "parent", "", false)
	excluded.Excluded = true
	type want struct {
		members []int
		root    int // -1: the parent is not indexed
	}
	for _, tc := range []struct {
		name string
		docs []docEntry
		want []want
	}{
		{
			name: "orphans of one missing parent are siblings",
			docs: []docEntry{doc("/b", "b", "missing", true), doc("/a", "a", "missing", true), doc("/other", "other", "elsewhere", true)},
			want: []want{{[]int{1, 0}, -1}, {[]int{2}, -1}},
		},
		{
			name: "orphans do not borrow an indexed root",
			docs: []docEntry{doc("/root", "root", "", false), doc("/orphan-a", "a", "missing", true), doc("/orphan-b", "b", "missing", true)},
			want: []want{{[]int{1, 2}, -1}, {[]int{0}, 0}},
		},
		{
			name: "cycle and duplicate ID",
			docs: []docEntry{doc("/a", "a", "b", true), doc("/b", "b", "a", true), doc("/a-copy", "a", "", false)},
			want: []want{{[]int{0, 1}, 0}, {[]int{2}, 2}},
		},
		{
			name: "excluded parent is missing",
			docs: []docEntry{excluded, doc("/a", "a", "parent", true), doc("/b", "b", "parent", true)},
			want: []want{{[]int{1, 2}, -1}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := newFamilySet(tc.docs)
			var got []want
			for _, f := range fs.families {
				got = append(got, want{f.members, f.root})
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("families = %+v, want %+v", got, tc.want)
			}
			for i, d := range tc.docs {
				if d.Excluded && fs.byDoc[i] != -1 {
					t.Fatalf("excluded doc %d is in family %d", i, fs.byDoc[i])
				}
			}
		})
	}
}

func TestFamilyTitles(t *testing.T) {
	base := time.Unix(1_700_000_600, 0)
	newFamily := func(t *testing.T) (*Index, string, string) {
		root, cwd := t.TempDir(), t.TempDir()
		x := openTestIndex(t, root)
		parent := familyRoot(t, root, cwd, familyMessage(provider.RoleUser, "root message", base.Add(time.Second)))
		branch := familyBranch(t, parent, root, cwd, 1, true,
			familyMessage(provider.RoleUser, "branch message", base.Add(2*time.Second)),
		)
		mustUpdate(t, x)
		return x, parent, branch
	}

	t.Run("root title", func(t *testing.T) {
		x, parent, branch := newFamily(t)
		if err := core.RenameSession(parent, "Root title"); err != nil {
			t.Fatal(err)
		}
		mustUpdate(t, x)
		docs, err := x.Recent(context.Background(), "", 0)
		if err != nil || len(docs) != 1 || docs[0].Path != branch || docs[0].Title != "Root title" || !docs[0].Renamed {
			t.Fatalf("root title = %+v, %v", docs, err)
		}
	})
	t.Run("renamed branch", func(t *testing.T) {
		x, _, branch := newFamily(t)
		if err := core.RenameSession(branch, "Branch title"); err != nil {
			t.Fatal(err)
		}
		mustUpdate(t, x)
		docs, err := x.Recent(context.Background(), "", 0)
		if err != nil || len(docs) != 1 || docs[0].Title != "Branch title" || !docs[0].Renamed {
			t.Fatalf("branch title = %+v, %v", docs, err)
		}
	})
	t.Run("current branch title beats renamed root", func(t *testing.T) {
		x, parent, branch := newFamily(t)
		if err := core.RenameSession(branch, "Branch title"); err != nil {
			t.Fatal(err)
		}
		if err := core.RenameSession(parent, "Root title"); err != nil {
			t.Fatal(err)
		}
		mustUpdate(t, x)
		docs, err := x.Recent(context.Background(), "", 0)
		if err != nil || len(docs) != 1 || docs[0].Path != branch || docs[0].Title != "Branch title" || !docs[0].Renamed {
			t.Fatalf("current branch title = %+v, %v", docs, err)
		}
	})
	t.Run("renamed root beats older branch", func(t *testing.T) {
		x, parent, branch := newFamily(t)
		if err := core.RenameSession(branch, "Branch title"); err != nil {
			t.Fatal(err)
		}
		mustUpdate(t, x)
		appendSession(t, parent, familyMessage(provider.RoleUser, "root rewritten", base.Add(3*time.Second)))
		if err := core.RenameSession(parent, "New root title"); err != nil {
			t.Fatal(err)
		}
		mustUpdate(t, x)
		docs, err := x.Recent(context.Background(), "", 0)
		if err != nil || len(docs) != 1 || docs[0].Path != parent || docs[0].Title != "New root title" || !docs[0].Renamed {
			t.Fatalf("renamed root = %+v, %v", docs, err)
		}
	})
}

func TestFamilyLimitCWDAndOverview(t *testing.T) {
	root, cwdA, cwdB := t.TempDir(), t.TempDir(), t.TempDir()
	base := time.Unix(1_700_000_700, 0)
	x := openTestIndex(t, root)
	parent := familyRoot(t, root, cwdA,
		familyMessage(provider.RoleUser, "ancient first", base.Add(time.Second)),
		familyMessage(provider.RoleAssistant, "ancient reply", base.Add(2*time.Second)),
	)
	s, _, err := core.OpenSession(parent)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AppendCompaction([]provider.Message{familyMessage(provider.RoleUser, "tail user", base.Add(3*time.Second))}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	branch := familyBranch(t, parent, root, cwdA, 1, true,
		familyMessage(provider.RoleAssistant, "new reply", base.Add(4*time.Second)),
	)
	other := familyRoot(t, root, cwdB, familyMessage(provider.RoleUser, "other project", base.Add(5*time.Second)))
	mustUpdate(t, x)

	if docs, err := x.Recent(context.Background(), cwdA, 1); err != nil || len(docs) != 1 || docs[0].Path != branch {
		t.Fatalf("family cwd/limit = %+v, %v", docs, err)
	}
	if docs, err := x.Recent(context.Background(), cwdB, 0); err != nil || len(docs) != 1 || docs[0].Path != other {
		t.Fatalf("other cwd = %+v, %v", docs, err)
	}
	ov, ok, err := x.Overview(context.Background(), branch)
	if err != nil || !ok {
		t.Fatalf("overview = %+v, %v, %v", ov, ok, err)
	}
	if ov.UserMsgs != 2 || ov.AgentMsgs != 2 || ov.First == nil || ov.First.Text != "ancient first" || ov.First.Ref.Path != parent || ov.Last == nil || ov.Last.Text != "new reply" || !reflect.DeepEqual(ov.Doc.Versions, []string{parent}) {
		t.Fatalf("timeline overview = %+v", ov)
	}
}

func TestFamilyHitOrderingAndLimit(t *testing.T) {
	root, cwd := t.TempDir(), t.TempDir()
	base := time.Unix(1_700_000_900, 0)
	x := openTestIndex(t, root)
	parent := familyRoot(t, root, cwd,
		familyMessage(provider.RoleUser, "word root", base.Add(time.Second)),
		familyMessage(provider.RoleUser, "word middle", base.Add(2*time.Second)),
		familyMessage(provider.RoleAssistant, "word answer", base.Add(2500*time.Millisecond)),
	)
	branch := familyBranch(t, parent, root, cwd, 2, true,
		familyMessage(provider.RoleUser, "word branch", base.Add(3*time.Second)),
	)
	other := familyRoot(t, root, cwd, familyMessage(provider.RoleUser, "word other", base.Add(4*time.Second)))
	for i, path := range []string{parent, branch, other} {
		mtime := base.Add(time.Duration(i) * time.Minute)
		if err := os.Chtimes(path, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}
	mustUpdate(t, x)
	r, err := x.Query(context.Background(), Query{Text: "word", Mode: ModeMessages, Limit: 1})
	if err != nil || len(r.Sessions) != 1 || r.Sessions[0].Doc.Path != other {
		t.Fatalf("limit = %+v, %v", r.Sessions, err)
	}
	r = familyQuery(t, x, "word", ModeMessages)
	var got []string
	for _, m := range r.Sessions {
		got = append(got, m.Doc.Path)
	}
	if want := []string{other, branch, parent}; !reflect.DeepEqual(got, want) {
		t.Fatalf("result order = %v, want %v", got, want)
	}
	if main := r.Sessions[1]; main.Count != 3 || !reflect.DeepEqual(seqs(main), []int{0, 1, 2}) {
		t.Fatalf("main hits = %+v", main.Hits)
	}
}

func TestFamilyCurrentVersionZeroTimeTie(t *testing.T) {
	updated := time.Unix(100, 0)
	docs := []docEntry{
		{SessionDoc: SessionDoc{Path: "/root", ID: "root", Title: "root", Updated: updated}},
		{SessionDoc: SessionDoc{Path: "/branch", ID: "branch", Parent: "root", Hidden: true, Updated: updated.Add(time.Second)}},
	}
	fs := newFamilySet(docs)
	if len(fs.families) != 1 || fs.families[0].current != 0 {
		t.Fatalf("zero LastUserAt should choose the root on depth tie: %+v", fs.families)
	}
	docs[1].LastUserAt = time.Unix(1, 0)
	fs = newFamilySet(docs)
	if fs.families[0].current != 1 {
		t.Fatalf("newer LastUserAt did not win: %+v", fs.families[0])
	}
}

func TestFamilyQueryHonorsCancellation(t *testing.T) {
	root, cwd := t.TempDir(), t.TempDir()
	base := time.Unix(1_700_001_400, 0)
	x := openTestIndex(t, root)
	parent := familyRoot(t, root, cwd, familyMessage(provider.RoleUser, "root", base.Add(time.Second)))
	familyBranch(t, parent, root, cwd, 1, true, familyMessage(provider.RoleUser, "branch", base.Add(2*time.Second)))
	mustUpdate(t, x)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := x.Query(ctx, Query{Text: "root"}); err == nil {
		t.Fatal("expected cancellation")
	}
	if _, err := x.Recent(ctx, "", 0); err == nil {
		t.Fatal("expected recent cancellation")
	}
}

func TestFamilyNestedTimelineStopsAtLastCopiedRow(t *testing.T) {
	root, cwd := t.TempDir(), t.TempDir()
	base := time.Unix(1_700_001_500, 0)
	x := openTestIndex(t, root)
	parent := familyRoot(t, root, cwd,
		familyMessage(provider.RoleUser, "root early", base.Add(time.Second)),
		familyMessage(provider.RoleUser, "root middle", base.Add(2*time.Second)),
		familyMessage(provider.RoleUser, "root late", base.Add(3*time.Second)),
		familyMessage(provider.RoleUser, "root latest", base.Add(4*time.Second)),
	)
	first := familyBranch(t, parent, root, cwd, 3, true,
		familyMessage(provider.RoleUser, "first new", base.Add(5*time.Second)),
	)
	// The second branch continues only through first's copied root rows,
	// not first's new row. Its own new row is still included.
	second := familyBranch(t, first, root, cwd, 3, true,
		familyMessage(provider.RoleUser, "second new", base.Add(6*time.Second)),
	)
	mustUpdate(t, x)
	r := familyQuery(t, x, "root", ModeMessages)
	if main := familyMatch(t, r, second); !reflect.DeepEqual(seqs(main), []int{0, 1, 2}) {
		t.Fatalf("rows past the copied ones included: %+v", main.Hits)
	}
	r = familyQuery(t, x, "first", ModeMessages)
	for _, s := range r.Sessions {
		if s.Doc.Path == second {
			t.Fatalf("second timeline included first-only row: %+v", s.Hits)
		}
	}
}

// A message queued while the agent replies is stored after the reply but is
// older than it, so message times alone cannot tell where a branch was cut.
func TestFamilyDroppedQueuedMessageStaysInOlderVersion(t *testing.T) {
	root, cwd := t.TempDir(), t.TempDir()
	base := time.Unix(1_700_001_550, 0)
	x := openTestIndex(t, root)
	parent := familyRoot(t, root, cwd,
		familyMessage(provider.RoleUser, "question", base.Add(1*time.Second)),
		familyMessage(provider.RoleAssistant, "reply", base.Add(5*time.Second)),
		familyMessage(provider.RoleUser, "queued", base.Add(3*time.Second)),
	)
	branch := familyBranch(t, parent, root, cwd, 2, true,
		familyMessage(provider.RoleUser, "edited", base.Add(9*time.Second)),
	)
	mustUpdate(t, x)
	r := familyQuery(t, x, "queued", ModeMessages)
	if len(r.Sessions) != 1 || r.Sessions[0].Doc.Path != parent || !r.Sessions[0].Doc.Older {
		t.Fatalf("dropped message = %+v, want an older row for the parent", r.Sessions)
	}
	r = familyQuery(t, x, "question", ModeMessages)
	if len(r.Sessions) != 1 || r.Sessions[0].Doc.Path != branch || r.Sessions[0].Count != 1 {
		t.Fatalf("shared message = %+v", r.Sessions)
	}
}

// ModeSessions returns the current version alone when it has every token, and
// otherwise the older versions that do, without repeating a hit.
func TestFamilySessionModeOlderRows(t *testing.T) {
	root, cwd := t.TempDir(), t.TempDir()
	base := time.Unix(1_700_001_600, 0)
	x := openTestIndex(t, root)
	parent := familyRoot(t, root, cwd,
		familyMessage(provider.RoleUser, "common", base.Add(time.Second)),
		familyMessage(provider.RoleUser, "ancient topic", base.Add(2*time.Second)),
	)
	middle := familyBranch(t, parent, root, cwd, 2, true,
		familyMessage(provider.RoleUser, "middle", base.Add(3*time.Second)),
	)
	current := familyBranch(t, middle, root, cwd, 1, true,
		familyMessage(provider.RoleUser, "current topic", base.Add(4*time.Second)),
	)
	mustUpdate(t, x)
	for _, tc := range []struct {
		name, text string
		path       string
		older      bool
		seqs       []int
	}{
		// The parent matches too but has nothing left to show.
		{"only older versions match", "common ancient", middle, true, []int{0, 1}},
		{"current matches", "common current", current, false, []int{0, 1}},
		// Older versions have their own "topic" message.
		{"current match hides older hits", "topic", current, false, []int{1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := familyQuery(t, x, tc.text, ModeSessions)
			if len(r.Sessions) != 1 {
				t.Fatalf("rows = %+v", r.Sessions)
			}
			if m := r.Sessions[0]; m.Doc.Path != tc.path || m.Doc.Older != tc.older || !reflect.DeepEqual(seqs(m), tc.seqs) {
				t.Fatalf("row = %+v, want %q older=%v seqs=%v", m, tc.path, tc.older, tc.seqs)
			}
		})
	}
}

func TestFamilyNoRowsMutated(t *testing.T) {
	root, cwd := t.TempDir(), t.TempDir()
	base := time.Unix(1_700_001_100, 0)
	x := openTestIndex(t, root)
	parent := familyRoot(t, root, cwd, familyMessage(provider.RoleUser, "root", base.Add(time.Second)))
	branch := familyBranch(t, parent, root, cwd, 1, true, familyMessage(provider.RoleUser, "branch", base.Add(2*time.Second)))
	mustUpdate(t, x)
	before := indexedDoc(t, x, branch).SessionDoc
	_, err := x.Recent(context.Background(), "", 0)
	if err != nil {
		t.Fatal(err)
	}
	after := indexedDoc(t, x, branch).SessionDoc
	if !reflect.DeepEqual(before, after) || len(after.Versions) != 0 || after.Older {
		t.Fatalf("segment doc mutated: before=%+v after=%+v", before, after)
	}
}

func TestFamilyQueryFiltersCWD(t *testing.T) {
	root, cwdA, cwdB := t.TempDir(), t.TempDir(), t.TempDir()
	base := time.Unix(1_700_001_700, 0)
	x := openTestIndex(t, root)
	parent := familyRoot(t, root, cwdA,
		familyMessage(provider.RoleUser, "start", base.Add(time.Second)),
		familyMessage(provider.RoleUser, "word old", base.Add(2*time.Second)),
	)
	branch := familyBranch(t, parent, root, cwdA, 1, true,
		familyMessage(provider.RoleUser, "word new", base.Add(3*time.Second)),
	)
	other := familyRoot(t, root, cwdB, familyMessage(provider.RoleUser, "word other", base.Add(4*time.Second)))
	mustUpdate(t, x)
	for _, tc := range []struct {
		name string
		mode Mode
		cwd  string
		want []string
	}{
		{"sessions, family directory", ModeSessions, cwdA, []string{branch}},
		{"sessions, other directory", ModeSessions, cwdB, []string{other}},
		{"messages, family directory", ModeMessages, cwdA, []string{branch, parent}},
		{"messages, other directory", ModeMessages, cwdB, []string{other}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := x.Query(context.Background(), Query{Text: "word", Mode: tc.mode, CWD: tc.cwd})
			if err != nil || len(r.Sessions) != len(tc.want) {
				t.Fatalf("rows = %+v, %v; want %v", r.Sessions, err, tc.want)
			}
			for _, path := range tc.want {
				familyMatch(t, r, path)
			}
		})
	}
}

// A branch that copied only a compaction summary shares no indexed row with
// its parent, so ForkAt bounds the parent's rows by time.
func TestFamilySummaryOnlyForkBoundsRowsByTime(t *testing.T) {
	base := time.Unix(1_700_001_800, 0)
	at := func(text string, seconds int) provider.Message {
		return familyMessage(provider.RoleUser, text, base.Add(time.Duration(seconds)*time.Second))
	}
	compact := func(t *testing.T, path string, seconds int, tail ...provider.Message) {
		t.Helper()
		summary := at("summary", seconds)
		summary.Meta = map[string]string{"compaction": "true"}
		s, _, err := core.OpenSession(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.AppendCompaction(append([]provider.Message{summary}, tail...)); err != nil {
			t.Fatal(err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
	// check asserts the text before the fork is on the main row and the text
	// after it only on an Older row.
	check := func(t *testing.T, x *Index, main, before, after, afterPath string) {
		t.Helper()
		r := familyQuery(t, x, before, ModeMessages)
		if len(r.Sessions) != 1 || r.Sessions[0].Doc.Path != main || r.Sessions[0].Doc.Older {
			t.Fatalf("%q = %+v, want the main row", before, r.Sessions)
		}
		r = familyQuery(t, x, after, ModeMessages)
		if len(r.Sessions) != 1 || r.Sessions[0].Doc.Path != afterPath || !r.Sessions[0].Doc.Older {
			t.Fatalf("%q = %+v, want an older row of %q", after, r.Sessions, afterPath)
		}
	}

	t.Run("parent", func(t *testing.T) {
		root, cwd := t.TempDir(), t.TempDir()
		x := openTestIndex(t, root)
		parent := familyRoot(t, root, cwd, at("before", 1))
		compact(t, parent, 3)
		branch := familyBranch(t, parent, root, cwd, 1, true, at("branch", 9))
		appendSession(t, parent, at("later", 4))
		mustUpdate(t, x)
		check(t, x, branch, "before", "later", parent)
	})
	// The grandparent is bounded by the older of the two forks, not by the
	// fork of the main version.
	t.Run("older fork higher in the chain", func(t *testing.T) {
		root, cwd := t.TempDir(), t.TempDir()
		x := openTestIndex(t, root)
		parent := familyRoot(t, root, cwd, at("before", 1))
		compact(t, parent, 3)
		middle := familyBranch(t, parent, root, cwd, 1, true, at("middle", 5))
		appendSession(t, parent, at("later", 4))
		compact(t, middle, 6)
		leaf := familyBranch(t, middle, root, cwd, 1, true, at("leaf", 9))
		mustUpdate(t, x)
		check(t, x, leaf, "before", "later", parent)
		check(t, x, leaf, "middle", "later", parent)
	})
	// The main version forked before the middle one did: its older ForkAt
	// still applies to the grandparent.
	t.Run("older fork lower in the chain", func(t *testing.T) {
		root, cwd := t.TempDir(), t.TempDir()
		x := openTestIndex(t, root)
		parent := familyRoot(t, root, cwd, at("before", 1))
		compact(t, parent, 3)
		appendSession(t, parent, at("later", 4))
		// middle copies the summary and "later", leaf only the summary.
		middle := familyBranch(t, parent, root, cwd, 2, true, at("middle", 5))
		leaf := familyBranch(t, middle, root, cwd, 1, true, at("leaf", 9))
		mustUpdate(t, x)
		check(t, x, leaf, "before", "later", middle)
	})
}
