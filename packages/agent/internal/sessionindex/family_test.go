package sessionindex

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"sort"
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

func familyResultPaths(r Result) []string {
	out := make([]string, len(r.Sessions))
	for i, s := range r.Sessions {
		out[i] = s.Doc.Path
	}
	return out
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

	r = familyQuery(t, x, "u1 replacement", ModeSessions)
	if len(r.Sessions) != 1 || r.Sessions[0].Doc.Path != branch {
		t.Fatalf("shared+new session query = %+v", r.Sessions)
	}
	if r := familyQuery(t, x, "obsolete replacement", ModeSessions); len(r.Sessions) != 0 {
		t.Fatalf("old+new tokens should not match one version: %+v", r.Sessions)
	}
}

func TestFamilyMessageModeShowsEditedRowsOncePerVersion(t *testing.T) {
	root, cwd := t.TempDir(), t.TempDir()
	base := time.Unix(1_700_000_100, 0)
	x := openTestIndex(t, root)
	parent := familyRoot(t, root, cwd,
		familyMessage(provider.RoleUser, "shared", base.Add(time.Second)),
		familyMessage(provider.RoleUser, "same old", base.Add(2*time.Second)),
	)
	branch := familyBranch(t, parent, root, cwd, 1, true,
		familyMessage(provider.RoleUser, "same new", base.Add(3*time.Second)),
	)
	mustUpdate(t, x)
	r := familyQuery(t, x, "same", ModeMessages)
	if len(r.Sessions) != 2 || r.Sessions[0].Doc.Path != branch || r.Sessions[1].Doc.Path != parent || r.Sessions[0].Doc.Older || !r.Sessions[1].Doc.Older {
		t.Fatalf("rows = %+v", r.Sessions)
	}
	for _, s := range r.Sessions {
		if s.Count != 1 {
			t.Fatalf("%s hits = %+v", s.Doc.Path, s.Hits)
		}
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
	second := familyBranch(t, first, root, cwd, 2, true,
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
	if recent[0].Path == second {
		t.Fatal("unreachable branch selected")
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

func TestFamilyOrphansCyclesAndDuplicateIDs(t *testing.T) {
	at := time.Unix(100, 0)
	doc := func(path, id, parent string, hidden bool, last int64) docEntry {
		return docEntry{SessionDoc: SessionDoc{Path: path, ID: id, Parent: parent, Hidden: hidden, LastUserAt: time.Unix(last, 0), Updated: at}}
	}
	docs := []docEntry{
		doc("/b", "b", "missing", true, 2),
		doc("/a", "a", "missing", true, 1),
		doc("/other", "other", "elsewhere", true, 3),
	}
	fs := newFamilySet(docs)
	if len(fs.families) != 2 || len(fs.families[0].members) != 2 || fs.families[0].missingParent != "missing" {
		t.Fatalf("orphan families = %+v", fs.families)
	}

	docs = []docEntry{
		doc("/a", "a", "b", true, 0),
		doc("/b", "b", "a", true, 0),
		doc("/a-copy", "a", "", false, 0),
	}
	fs = newFamilySet(docs)
	if len(fs.families) == 0 {
		t.Fatal("no families")
	}
	for fi := range fs.families {
		for _, v := range fs.families[fi].members {
			if chain := fs.chain(fi, v); len(chain) == 0 || len(chain) > len(fs.families[fi].members) {
				t.Fatalf("cycle chain = %v", chain)
			}
		}
	}
	// Rebuilding must make the same deterministic choice.
	again := newFamilySet(docs)
	if !reflect.DeepEqual(fs.families, again.families) {
		t.Fatalf("non-deterministic families:\n%+v\n%+v", fs.families, again.families)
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

func TestFamilyCompactionFilterIncludesForkAt(t *testing.T) {
	root, cwd := t.TempDir(), t.TempDir()
	base := time.Unix(1_700_000_800, 0)
	parent := familyRoot(t, root, cwd, familyMessage(provider.RoleUser, "ordinary", base.Add(time.Second)))
	s, _, err := core.OpenSession(parent)
	if err != nil {
		t.Fatal(err)
	}
	summary := familyMessage(provider.RoleUser, "summary-only", base.Add(2*time.Second))
	summary.Meta = map[string]string{"compaction": "true"}
	if err := s.AppendMessage(summary); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	branch := familyBranch(t, parent, root, cwd, 2, true)
	doc := buildDoc(context.Background(), scanJob{path: branch}, Options{}).doc
	if !doc.ForkAt.Equal(base.Add(time.Second)) {
		t.Fatalf("ForkAt = %v, want ordinary copied row", doc.ForkAt)
	}
	if doc.LastUserAt.Equal(base.Add(2 * time.Second)) {
		t.Fatal("compaction summary counted as user activity")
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
	mustUpdate(t, x)
	r, err := x.Query(context.Background(), Query{Text: "word", Mode: ModeMessages, Limit: 1})
	if err != nil || len(r.Sessions) != 1 {
		t.Fatalf("limit = %+v, %v", r.Sessions, err)
	}
	r = familyQuery(t, x, "word", ModeMessages)
	var main *SessionMatch
	for i := range r.Sessions {
		if r.Sessions[i].Doc.Path == branch {
			main = &r.Sessions[i]
		}
	}
	if main == nil || main.Count != 3 {
		t.Fatalf("main = %+v", main)
	}
	got := []string{main.Hits[0].Path, main.Hits[1].Path, main.Hits[2].Path}
	want := []string{branch, branch, branch}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("hit order = %v, want %v", got, want)
	}
	if !sort.SliceIsSorted(r.Sessions, func(i, j int) bool {
		a, b := r.Sessions[i].Doc, r.Sessions[j].Doc
		return a.Updated.After(b.Updated) || (a.Updated.Equal(b.Updated) && a.Path < b.Path)
	}) {
		t.Fatalf("result ordering = %+v", r.Sessions)
	}
	if filepath.Clean(other) == filepath.Clean(branch) {
		t.Fatal("invalid fixture")
	}
	if got := familyResultPaths(r); len(got) == 0 {
		t.Fatal("no paths")
	}
}

func TestFamilySessionOlderRowsSuppressShownHits(t *testing.T) {
	root, cwd := t.TempDir(), t.TempDir()
	base := time.Unix(1_700_001_000, 0)
	x := openTestIndex(t, root)
	parent := familyRoot(t, root, cwd, familyMessage(provider.RoleUser, "old shared", base.Add(time.Second)))
	first := familyBranch(t, parent, root, cwd, 1, true,
		familyMessage(provider.RoleUser, "middle unique", base.Add(2*time.Second)),
	)
	current := familyBranch(t, first, root, cwd, 2, true,
		familyMessage(provider.RoleUser, "current unique", base.Add(3*time.Second)),
	)
	mustUpdate(t, x)
	r := familyQuery(t, x, "shared", ModeSessions)
	if len(r.Sessions) != 1 || r.Sessions[0].Doc.Path != current {
		t.Fatalf("current should match shared history: %+v", r.Sessions)
	}
	// The current timeline contains all three unique rows and therefore
	// matches; no older rows are returned.
	r = familyQuery(t, x, "unique", ModeSessions)
	if len(r.Sessions) != 1 || r.Sessions[0].Doc.Path != current {
		t.Fatalf("current unique row = %+v", r.Sessions)
	}
	// Every version continues the root's shared row, so shared+current
	// matches only the current version; the parent alone has no current row.
	r = familyQuery(t, x, "shared current", ModeSessions)
	if len(r.Sessions) != 1 || r.Sessions[0].Doc.Path != current {
		t.Fatalf("shared+current = %+v", r.Sessions)
	}
}

func TestFamilyVirtualRootDoesNotBorrowIndexedRoot(t *testing.T) {
	docs := []docEntry{
		{SessionDoc: SessionDoc{Path: "/root", ID: "root"}},
		{SessionDoc: SessionDoc{Path: "/orphan-a", ID: "a", Parent: "missing", Hidden: true}},
		{SessionDoc: SessionDoc{Path: "/orphan-b", ID: "b", Parent: "missing", Hidden: true}},
	}
	fs := newFamilySet(docs)
	if len(fs.families) != 2 {
		t.Fatalf("families = %+v", fs.families)
	}
	for _, f := range fs.families {
		if len(f.members) == 2 && (f.root != -1 || f.missingParent != "missing") {
			t.Fatalf("orphan component borrowed indexed root: %+v", f)
		}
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

func TestFamilyHiddenParentMustBeIndexedAndNotExcluded(t *testing.T) {
	docs := []docEntry{
		{SessionDoc: SessionDoc{Path: "/parent", ID: "parent"}, Excluded: true},
		{SessionDoc: SessionDoc{Path: "/a", ID: "a", Parent: "parent", Hidden: true}},
		{SessionDoc: SessionDoc{Path: "/b", ID: "b", Parent: "parent", Hidden: true}},
	}
	fs := newFamilySet(docs)
	if len(fs.families) != 1 || len(fs.families[0].members) != 2 || fs.families[0].root != -1 || fs.families[0].missingParent != "parent" {
		t.Fatalf("excluded parent should produce orphan family: %+v", fs.families)
	}
}

func TestFamilySessionModeReturnsOlderOnlyWhenCurrentDoesNotMatch(t *testing.T) {
	root, cwd := t.TempDir(), t.TempDir()
	base := time.Unix(1_700_001_200, 0)
	x := openTestIndex(t, root)
	parent := familyRoot(t, root, cwd,
		familyMessage(provider.RoleUser, "shared", base.Add(time.Second)),
		familyMessage(provider.RoleUser, "old-only", base.Add(2*time.Second)),
	)
	// Fork before old-only. The current timeline has shared and new-only,
	// never old-only; the parent's older timeline has shared and old-only.
	branch := familyBranch(t, parent, root, cwd, 1, true,
		familyMessage(provider.RoleUser, "new-only", base.Add(3*time.Second)),
	)
	mustUpdate(t, x)
	r := familyQuery(t, x, "shared old-only", ModeSessions)
	if len(r.Sessions) != 1 || r.Sessions[0].Doc.Path != parent || !r.Sessions[0].Doc.Older {
		t.Fatalf("older match = %+v (branch %q)", r.Sessions, branch)
	}
	r = familyQuery(t, x, "shared new-only", ModeSessions)
	if len(r.Sessions) != 1 || r.Sessions[0].Doc.Path != branch {
		t.Fatalf("current match = %+v", r.Sessions)
	}
}

func TestFamilyMixedIndexKeepsSingleSessionBehavior(t *testing.T) {
	root, cwd := t.TempDir(), t.TempDir()
	base := time.Unix(1_700_001_300, 0)
	x := openTestIndex(t, root)
	plain := familyRoot(t, root, cwd,
		familyMessage(provider.RoleUser, "plain one", base.Add(time.Second)),
		familyMessage(provider.RoleAssistant, "plain two", base.Add(2*time.Second)),
	)
	parent := familyRoot(t, root, cwd, familyMessage(provider.RoleUser, "family root", base.Add(3*time.Second)))
	branch := familyBranch(t, parent, root, cwd, 1, true,
		familyMessage(provider.RoleUser, "family branch", base.Add(4*time.Second)),
	)
	mustUpdate(t, x)
	for _, tc := range []struct {
		text string
		mode Mode
		want int
	}{
		{"plain", ModeMessages, 1},
		{"plain one", ModeSessions, 1},
		{"one two", ModeMessages, 0},
		{"family", ModeMessages, 1},
	} {
		r := familyQuery(t, x, tc.text, tc.mode)
		if len(r.Sessions) != tc.want {
			t.Fatalf("%q mode %v = %+v", tc.text, tc.mode, r.Sessions)
		}
		if tc.text == "plain" && (r.Sessions[0].Doc.Path != plain || len(r.Sessions[0].Doc.Versions) != 0 || r.Sessions[0].Count != 2) {
			t.Fatalf("plain result changed = %+v", r.Sessions[0])
		}
	}
	if docs, err := x.Recent(context.Background(), "", 0); err != nil || len(docs) != 2 {
		t.Fatalf("mixed recent = %+v, %v", docs, err)
	}
	_ = branch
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

func TestFamilyNestedTimelineUsesMinimumForkBound(t *testing.T) {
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
	if len(r.Sessions) == 0 {
		t.Fatal("no root hits")
	}
	var main *SessionMatch
	for i := range r.Sessions {
		if r.Sessions[i].Doc.Path == second {
			main = &r.Sessions[i]
		}
	}
	if main == nil {
		t.Fatalf("second branch not current: %+v", r.Sessions)
	}
	for _, hit := range main.Hits {
		if hit.MsgSeq == 3 {
			t.Fatalf("row beyond minimum fork bound included: %+v", main.Hits)
		}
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

func TestFamilySessionOlderHitsAreNotRepeated(t *testing.T) {
	root, cwd := t.TempDir(), t.TempDir()
	base := time.Unix(1_700_001_600, 0)
	x := openTestIndex(t, root)
	parent := familyRoot(t, root, cwd,
		familyMessage(provider.RoleUser, "common", base.Add(time.Second)),
		familyMessage(provider.RoleUser, "ancient", base.Add(2*time.Second)),
	)
	middle := familyBranch(t, parent, root, cwd, 2, true,
		familyMessage(provider.RoleUser, "middle", base.Add(3*time.Second)),
	)
	current := familyBranch(t, middle, root, cwd, 1, true,
		familyMessage(provider.RoleUser, "current", base.Add(4*time.Second)),
	)
	mustUpdate(t, x)
	// Current has common + current, so it does not match ancient.
	// Middle and parent both match common + ancient through their own
	// timelines; only the first older row should show common.
	r := familyQuery(t, x, "common ancient", ModeSessions)
	if len(r.Sessions) != 1 || r.Sessions[0].Doc.Path != middle {
		t.Fatalf("older rows = %+v (current %q)", r.Sessions, current)
	}
	if len(r.Sessions[0].Hits) != 2 {
		t.Fatalf("older hits = %+v", r.Sessions[0].Hits)
	}
	// The main row in the complementary query retains all matching rows,
	// while an older row contains only hits not already shown.
	r = familyQuery(t, x, "common", ModeSessions)
	if len(r.Sessions) != 1 || r.Sessions[0].Doc.Path != current || len(r.Sessions[0].Hits) != 1 {
		t.Fatalf("main shared hit = %+v", r.Sessions)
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
	if _, err := os.Stat(filepath.Join(root, "sessions")); err != nil {
		t.Fatal(err)
	}
}
