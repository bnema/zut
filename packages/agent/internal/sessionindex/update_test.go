package sessionindex

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/bnema/zut/packages/agent/internal/flock"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
)

func newRootSession(t *testing.T, root, cwd string, msgs ...provider.Message) string {
	t.Helper()
	s, err := core.NewSession(root, cwd, "p", "m", "v")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range msgs {
		if err := s.AppendMessage(m); err != nil {
			t.Fatal(err)
		}
	}
	path := s.Path
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func appendSession(t *testing.T, path string, msgs ...provider.Message) {
	t.Helper()
	s, _, err := core.OpenSession(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range msgs {
		if err := s.AppendMessage(m); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}

func openTestIndex(t *testing.T, root string) *Index {
	t.Helper()
	x, err := Open(root, Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { x.Close() })
	return x
}

func mustUpdate(t *testing.T, x *Index) updateStats {
	t.Helper()
	st, err := x.update(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func hitPaths(t *testing.T, x *Index, text string) []string {
	t.Helper()
	r, err := x.Query(context.Background(), Query{Text: text})
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, s := range r.Sessions {
		out = append(out, s.Doc.Path)
	}
	sort.Strings(out)
	return out
}

// searchDirContains reports whether any file in the index dir holds needle.
func searchDirContains(t *testing.T, x *Index, needle string) bool {
	t.Helper()
	entries, err := os.ReadDir(x.dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join(x.dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(b, []byte(needle)) {
			return true
		}
	}
	return false
}

func segFiles(t *testing.T, x *Index) []string {
	t.Helper()
	m, err := filepath.Glob(filepath.Join(x.dir, segPrefix+"*"+segSuffix))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestUpdateLifecycle(t *testing.T) {
	root := t.TempDir()
	x := openTestIndex(t, root)
	if r, err := x.Query(context.Background(), Query{Text: "alpha"}); err != nil || !r.Partial {
		t.Fatalf("query before build = %+v, %v", r, err)
	}
	a := newRootSession(t, root, "/proj/a", msg(provider.RoleUser, "alphaword zebramarker"))
	b := newRootSession(t, root, "/proj/b", msg(provider.RoleUser, "alphaword betaword"))

	st := mustUpdate(t, x)
	if !st.Wrote || !st.Rebuilt || st.Full != 2 {
		t.Fatalf("first update = %+v", st)
	}
	if got := hitPaths(t, x, "alpha"); len(got) != 2 {
		t.Fatalf("alpha = %v", got)
	}

	// No change: nothing written.
	gen := st.Gen
	if st = mustUpdate(t, x); st.Wrote || st.Gen != gen || st.Unchanged != 2 {
		t.Fatalf("idle update = %+v", st)
	}

	// Append: only the tail is scanned.
	before, _ := os.Stat(a)
	appendSession(t, a, msg(provider.RoleAssistant, "gammaword reply"))
	after, _ := os.Stat(a)
	st = mustUpdate(t, x)
	if st.Appended != 1 || st.Full != 0 || st.Unchanged != 1 || st.ScannedBytes != after.Size()-before.Size() {
		t.Fatalf("append update = %+v (tail %d)", st, after.Size()-before.Size())
	}
	if got := hitPaths(t, x, "gamma alpha"); len(got) != 1 || got[0] != a {
		t.Fatalf("gamma alpha = %v", got)
	}
	r, _ := x.Query(context.Background(), Query{Text: "gamma"})
	if h := r.Sessions[0].Hits[0]; h.MsgSeq != 1 || h.TotalMsgs != 2 {
		t.Fatalf("appended hit = %+v", h)
	}
	// Unchanged doc b kept its postings after renumbering.
	if got := hitPaths(t, x, "betaword"); len(got) != 1 || got[0] != b {
		t.Fatalf("beta = %v", got)
	}

	// Rewrite: replace a's bytes with another valid session of the same cwd.
	other := newRootSession(t, t.TempDir(), "/proj/a", msg(provider.RoleUser, "deltaword only"))
	raw, err := os.ReadFile(other)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(a, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	st = mustUpdate(t, x)
	if st.Full != 1 || st.Appended != 0 {
		t.Fatalf("rewrite update = %+v", st)
	}
	if got := hitPaths(t, x, "gamma"); len(got) != 0 {
		t.Fatalf("stale text after rewrite: %v", got)
	}
	if got := hitPaths(t, x, "delta"); len(got) != 1 {
		t.Fatalf("delta = %v", got)
	}
	if searchDirContains(t, x, "zebramarker") {
		t.Fatal("rewritten text still on disk")
	}

	// Deletion purges text.
	newRootSession(t, root, "/proj/c", msg(provider.RoleUser, "omegamarker text"))
	mustUpdate(t, x)
	if !searchDirContains(t, x, "omegamarker") {
		t.Fatal("marker not indexed")
	}
	cPaths := hitPaths(t, x, "omegamarker")
	if err := os.Remove(cPaths[0]); err != nil {
		t.Fatal(err)
	}
	if st = mustUpdate(t, x); st.Deleted != 1 {
		t.Fatalf("delete update = %+v", st)
	}
	if searchDirContains(t, x, "omegamarker") || len(hitPaths(t, x, "omegamarker")) != 0 {
		t.Fatal("deleted text still indexed")
	}
	if files := segFiles(t, x); len(files) != 1 {
		t.Fatalf("old generations left: %v", files)
	}
}

func TestForgetPurges(t *testing.T) {
	root := t.TempDir()
	x := openTestIndex(t, root)
	a := newRootSession(t, root, "/proj/a", msg(provider.RoleUser, "forgetmarker one"))
	newRootSession(t, root, "/proj/b", msg(provider.RoleUser, "keepword two"))
	mustUpdate(t, x)
	if err := x.Forget(a); err != nil {
		t.Fatal(err)
	}
	if searchDirContains(t, x, "forgetmarker") || len(hitPaths(t, x, "forgetmarker")) != 0 {
		t.Fatal("forgotten text still indexed")
	}
	if got := hitPaths(t, x, "keepword"); len(got) != 1 {
		t.Fatalf("keep = %v", got)
	}
	if st, err := x.forget("/nope.jsonl"); err != nil || st.Wrote {
		t.Fatalf("forget unknown = %+v, %v", st, err)
	}
}

func TestUpdateRebuildsCorruptSegment(t *testing.T) {
	root := t.TempDir()
	x := openTestIndex(t, root)
	newRootSession(t, root, "/proj/a", msg(provider.RoleUser, "alphaword"))
	st := mustUpdate(t, x)
	x.Close()
	path := filepath.Join(x.dir, segName(st.Gen))
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	raw[len(raw)-3] ^= 0xff
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := x.Query(context.Background(), Query{Text: "alpha"}); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("query on corrupt = %v", err)
	}
	if st = mustUpdate(t, x); !st.Rebuilt || !st.Wrote {
		t.Fatalf("rebuild = %+v", st)
	}
	if got := hitPaths(t, x, "alpha"); len(got) != 1 {
		t.Fatalf("after rebuild = %v", got)
	}
	if err := os.WriteFile(filepath.Join(x.dir, currentName), []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	if st = mustUpdate(t, x); !st.Rebuilt || len(segFiles(t, x)) != 1 {
		t.Fatalf("bad pointer rebuild = %+v", st)
	}
}

func TestUpdateBusy(t *testing.T) {
	root := t.TempDir()
	newRootSession(t, root, "/proj/a", msg(provider.RoleUser, "alphaword"))
	x := openTestIndex(t, root)
	mustUpdate(t, x)
	newRootSession(t, root, "/proj/b", msg(provider.RoleUser, "alphaword second"))

	lock, err := flock.TryLock(filepath.Join(x.dir, lockName))
	if err != nil {
		t.Fatal(err)
	}
	if err := x.Update(context.Background(), nil); !errors.Is(err, ErrBusy) {
		t.Fatalf("update under lock = %v", err)
	}
	if err := x.Forget("x"); !errors.Is(err, ErrBusy) {
		t.Fatalf("forget under lock = %v", err)
	}
	if got := hitPaths(t, x, "alpha"); len(got) != 1 {
		t.Fatalf("stale query = %v", got)
	}
	lock.Close()

	// Two instances racing: each succeeds or reports busy; the result is
	// consistent and a reader on either instance sees the latest generation.
	y := openTestIndex(t, root)
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, idx := range []*Index{x, y} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = idx.Update(context.Background(), nil)
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil && !errors.Is(err, ErrBusy) {
			t.Fatal(err)
		}
	}
	mustUpdate(t, y)
	for _, idx := range []*Index{x, y} {
		if got := hitPaths(t, idx, "alpha"); len(got) != 2 {
			t.Fatalf("after race = %v", got)
		}
	}
	if files := segFiles(t, x); len(files) != 1 {
		t.Fatalf("generations = %v", files)
	}
}

// TestRealCorpus builds over a real sessions directory and logs aggregate
// numbers only. Run with ZUT_INDEX_CORPUS=<state>/sessions -v.
func TestRealCorpus(t *testing.T) {
	corpus := os.Getenv("ZUT_INDEX_CORPUS")
	if corpus == "" {
		t.Skip("ZUT_INDEX_CORPUS not set")
	}
	x := openTestIndex(t, filepath.Dir(filepath.Clean(corpus)))
	x.dir = t.TempDir() // never write into the real state dir

	start := time.Now()
	st := mustUpdate(t, x)
	build := time.Since(start)
	files := segFiles(t, x)
	info, err := os.Stat(files[0])
	if err != nil {
		t.Fatal(err)
	}
	start = time.Now()
	idle := mustUpdate(t, x)
	idleDur := time.Since(start)

	var m0, m1 runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&m0)
	start = time.Now()
	if _, err := x.Query(context.Background(), Query{Text: "zz"}); err != nil {
		t.Fatal(err)
	}
	openDur := time.Since(start)
	runtime.GC()
	runtime.ReadMemStats(&m1)

	queries := []string{"refacto", "error test", "func return string", "fichier erreur", "session provider config",
		"re", "co de", "st in pr", "build", "commit branch"}
	for _, mode := range []Mode{ModeSessions, ModeMessages} {
		for _, limit := range []int{0, 50} {
			var ds []time.Duration
			for range 3 {
				for _, q := range queries {
					s := time.Now()
					if _, err := x.Query(context.Background(), Query{Text: q, Mode: mode, Limit: limit}); err != nil {
						t.Fatal(err)
					}
					ds = append(ds, time.Since(s))
				}
			}
			sort.Slice(ds, func(i, j int) bool { return ds[i] < ds[j] })
			t.Logf("mode=%d limit=%d p50=%v p95=%v", mode, limit, ds[len(ds)/2], ds[len(ds)*95/100])
		}
	}
	t.Logf("docs=%d workers=%d build=%v segment=%.1fMB idleUpdate=%v (wrote=%v) open=%v heapDelta=%.1fMB",
		st.Full, buildWorkers(), build, float64(info.Size())/1e6, idleDur, idle.Wrote, openDur,
		(float64(m1.HeapInuse)-float64(m0.HeapInuse))/1e6)
}

func indexedDoc(t *testing.T, x *Index, path string) docEntry {
	t.Helper()
	x.mu.Lock()
	defer x.mu.Unlock()
	seg, err := x.currentLocked()
	if err != nil || seg == nil {
		t.Fatalf("segment = %v, %v", seg, err)
	}
	for _, d := range seg.docs {
		if d.Path == path {
			return d
		}
	}
	t.Fatalf("doc %q not indexed", path)
	return docEntry{}
}

func sameStoredDoc(a, b docEntry) bool {
	a.Updated, b.Updated = a.Updated.UTC(), b.Updated.UTC()
	a.Started, b.Started = a.Started.UTC(), b.Started.UTC()
	a.LastUserAt, b.LastUserAt = a.LastUserAt.UTC(), b.LastUserAt.UTC()
	a.ForkAt, b.ForkAt = a.ForkAt.UTC(), b.ForkAt.UTC()
	return reflect.DeepEqual(a, b)
}

func TestUpdateAppendMatchesFullRebuild(t *testing.T) {
	root := t.TempDir()
	cwd := t.TempDir()
	x := openTestIndex(t, root)
	parentMessage := msg(provider.RoleUser, "parent question")
	parentMessage.Time = time.Unix(20, 0)
	parent := newRootSession(t, root, cwd, parentMessage)
	branch, err := core.BranchSessionHidden(parent, root, cwd, "v", 1)
	if err != nil {
		t.Fatal(err)
	}
	mustUpdate(t, x)
	partial := indexedDoc(t, x, branch)
	olderTail := msg(provider.RoleUser, "older branch question")
	olderTail.Time = time.Unix(10, 0)
	appendSession(t, branch, olderTail)
	mustUpdate(t, x)
	incremental := indexedDoc(t, x, branch)
	if !incremental.LastUserAt.Equal(parentMessage.Time) {
		t.Fatalf("append LastUserAt = %v, want maximum %v", incremental.LastUserAt, parentMessage.Time)
	}

	full := buildDoc(context.Background(), scanJob{path: branch, root: root}, Options{}).doc
	if !sameStoredDoc(incremental, full) {
		t.Fatalf("append doc = %+v\nfull doc = %+v", incremental, full)
	}

	// A cursor exactly at ForkPoint is a valid tail append and must retain
	// the copied-prefix result without rescanning the prefix.
	atFork := partial
	atFork.Cursor.MsgSeq = atFork.ForkPoint
	appended := buildDoc(context.Background(), scanJob{path: branch, root: root, old: &atFork}, Options{})
	if appended.reset || !sameStoredDoc(appended.doc, full) {
		t.Fatalf("fork-boundary append reset=%v doc = %+v\nfull doc = %+v", appended.reset, appended.doc, full)
	}

	// Simulate an index that stopped inside the copied prefix. The next
	// append must rescan it rather than combine incomplete fork metadata.
	partial.Cursor.MsgSeq = 0
	resumed := buildDoc(context.Background(), scanJob{path: branch, root: root, old: &partial}, Options{})
	if !resumed.reset || !sameStoredDoc(resumed.doc, full) {
		t.Fatalf("prefix rescan reset=%v doc = %+v\nfull doc = %+v", resumed.reset, resumed.doc, full)
	}
}

func TestBuildAppendDoesNotInventForkMetadata(t *testing.T) {
	root := t.TempDir()
	path := newRootSession(t, root, "/proj/a", msg(provider.RoleUser, "first"))
	old := buildDoc(context.Background(), scanJob{path: path, root: root}, Options{}).doc
	// A corrupt/old doc must not leak branch metadata into an ordinary doc.
	old.ForkAt = time.Unix(99, 0)
	old.ForkPoint = 1
	old.Cursor.Offset = 1
	old.Cursor.MsgSeq = 1
	appendSession(t, path, msg(provider.RoleUser, "second"))
	got := buildDoc(context.Background(), scanJob{path: path, root: root, old: &old}, Options{})
	if got.doc.ForkPoint != 0 || !got.doc.ForkAt.IsZero() {
		t.Fatalf("ordinary append fork metadata = point %d at %v", got.doc.ForkPoint, got.doc.ForkAt)
	}
}

func TestUpdateHiddenBranchMetadata(t *testing.T) {
	root := t.TempDir()
	cwd := t.TempDir()
	x := openTestIndex(t, root)
	base := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	atMessage := func(role provider.Role, text string, offset int) provider.Message {
		m := msg(role, text)
		m.Time = base.Add(time.Duration(offset) * time.Second)
		return m
	}
	parent := newRootSession(t, root, cwd,
		atMessage(provider.RoleUser, "copied question", 1),
		atMessage(provider.RoleAssistant, "copied answer", 2),
	)
	parentSession, _, err := core.OpenSession(parent)
	if err != nil {
		t.Fatal(err)
	}
	parentID := parentSession.ID
	if err := parentSession.Close(); err != nil {
		t.Fatal(err)
	}
	branch, err := core.BranchSessionHidden(parent, root, cwd, "v", 2)
	if err != nil {
		t.Fatal(err)
	}
	appendSession(t, branch, atMessage(provider.RoleUser, "branch question", 3))
	mustUpdate(t, x)

	docs, err := x.Recent(context.Background(), "", 0)
	if err != nil {
		t.Fatal(err)
	}
	var doc SessionDoc
	for _, d := range docs {
		if d.Path == branch {
			doc = d
		}
	}
	if doc.Path != branch || !doc.Hidden || doc.Parent != parentID || !doc.LastUserAt.Equal(base.Add(3*time.Second)) {
		t.Fatalf("branch doc = %+v, want parent %q and branch metadata", doc, parentID)
	}
	x.mu.Lock()
	seg, err := x.currentLocked()
	x.mu.Unlock()
	if err != nil || seg == nil {
		t.Fatalf("segment = %v, %v", seg, err)
	}
	for _, d := range seg.docs {
		if d.Path == branch && (d.ForkPoint != 2 || !d.ForkAt.Equal(base.Add(2*time.Second))) {
			t.Fatalf("branch fork metadata = %+v", d)
		}
	}
}

func TestBuildForkAtCompactionSummary(t *testing.T) {
	for _, tc := range []struct {
		name     string
		messages []provider.Message
		want     time.Time
	}{
		{
			name: "ordinary copied text wins",
			messages: []provider.Message{
				{Time: time.Unix(10, 0)},
				{Time: time.Unix(30, 0), Meta: map[string]string{"compaction": "true"}},
				{Time: time.Unix(20, 0)},
			},
			want: time.Unix(20, 0),
		},
		{
			name: "only copied summaries",
			messages: []provider.Message{
				{Time: time.Unix(10, 0), Meta: map[string]string{"compaction": "true"}},
				{Time: time.Unix(20, 0), Meta: map[string]string{"compaction": "true"}},
			},
			want: time.Unix(20, 0),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			cwd := t.TempDir()
			messageAt := func(i int) provider.Message {
				m := msg(provider.RoleAssistant, "copied")
				m.Time, m.Meta = tc.messages[i].Time, tc.messages[i].Meta
				return m
			}
			parent := newRootSession(t, root, cwd, messageAt(0))
			for i := 1; i < len(tc.messages); i++ {
				appendSession(t, parent, messageAt(i))
			}
			branch, err := core.BranchSessionHidden(parent, root, cwd, "v", len(tc.messages))
			if err != nil {
				t.Fatal(err)
			}
			got := buildDoc(context.Background(), scanJob{path: branch}, Options{Skip: func(provider.Message) bool { return true }}).doc
			if got.ForkPoint != len(tc.messages) || !got.ForkAt.Equal(tc.want) {
				t.Fatalf("fork = point %d at %v, want %d at %v", got.ForkPoint, got.ForkAt, len(tc.messages), tc.want)
			}
		})
	}
}

func TestBuildLastUserAtFiltersSkippedAndAgentNotes(t *testing.T) {
	root := t.TempDir()
	atMessage := func(text string, seconds int64) provider.Message {
		m := msg(provider.RoleUser, text)
		m.Time = time.Unix(seconds, 0)
		return m
	}
	watcher := atMessage("watcher", 4)
	watcher.Meta = map[string]string{core.WatcherNoteMetaKey: "true"}
	summary := atMessage("summary", 5)
	summary.Meta = map[string]string{"compaction": "true"}
	peer := atMessage("peer", 6)
	peer.Meta = core.SessionMessageMeta(core.SessionMessageSender{ID: "0123abcd"})
	path := newRootSession(t, root, "/proj/a",
		atMessage("first", 1),
		atMessage("last", 2),
		atMessage("skipped", 3),
		watcher,
		summary,
		peer,
	)
	got := buildDoc(context.Background(), scanJob{path: path}, Options{Skip: func(m provider.Message) bool {
		return len(m.Content) > 0 && m.Content[0].(provider.TextBlock).Text == "skipped"
	}}).doc
	if !got.LastUserAt.Equal(time.Unix(2, 0)) {
		t.Fatalf("LastUserAt = %v, want last unskipped user message", got.LastUserAt)
	}
}

func TestUpdateExcludedNotRescanned(t *testing.T) {
	root := t.TempDir()
	x := openTestIndex(t, root)
	valid := newRootSession(t, root, "/proj/a", msg(provider.RoleUser, "alphaword"))
	invalid := newRootSession(t, root, "/proj/a", msg(provider.RoleUser, "invalidmarker"))
	wrongBucket := filepath.Join(root, "sessions", "0123456789abcdef")
	if err := os.MkdirAll(wrongBucket, 0o755); err != nil {
		t.Fatal(err)
	}
	moved := filepath.Join(wrongBucket, "invalid.jsonl")
	if err := os.Rename(invalid, moved); err != nil {
		t.Fatal(err)
	}
	st := mustUpdate(t, x)
	if st.Full != 1 || st.Excluded != 1 {
		t.Fatalf("first = %+v", st)
	}
	if searchDirContains(t, x, "invalidmarker") {
		t.Fatal("invalid text indexed")
	}
	if got := hitPaths(t, x, "invalid"); len(got) != 0 {
		t.Fatalf("invalid doc returned: %v", got)
	}
	if st = mustUpdate(t, x); st.Wrote || st.Unchanged != 2 || st.Excluded != 0 {
		t.Fatalf("idle = %+v", st)
	}
	if r, _ := x.Query(context.Background(), Query{Text: "alpha"}); len(r.Sessions) != 1 || r.Sessions[0].Doc.Path != valid {
		t.Fatalf("valid doc changed: %+v", r.Sessions)
	}

	// Growing a formerly invalid file must not reuse its marker cursor.
	if err := os.Rename(moved, invalid); err != nil {
		t.Fatal(err)
	}
	appendSession(t, invalid, msg(provider.RoleUser, "now valid"))
	mustUpdate(t, x)
	if r, _ := x.Query(context.Background(), Query{Text: "valid"}); len(r.Sessions) != 1 || r.Sessions[0].Doc.Path != invalid {
		t.Fatalf("corrected file not indexed: %+v", r.Sessions)
	}
}

func TestRecentAndEmptyQuery(t *testing.T) {
	root := t.TempDir()
	x := openTestIndex(t, root)
	a := newRootSession(t, root, "/proj/a", msg(provider.RoleUser, "one"))
	b := newRootSession(t, root, "/proj/b", msg(provider.RoleUser, "two"))
	c := newRootSession(t, root, "/proj/a", msg(provider.RoleUser, "three"))
	now := time.Now()
	for i, p := range []string{a, b, c} {
		mt := now.Add(time.Duration(i) * time.Minute)
		if err := os.Chtimes(p, mt, mt); err != nil {
			t.Fatal(err)
		}
	}
	hidden := newRootSession(t, root, "/proj/a", msg(provider.RoleUser, "four"))
	raw, _ := os.ReadFile(hidden)
	if err := os.WriteFile(hidden, bytes.Replace(raw, []byte(`"meta":{`), []byte(`"meta":{"hide_from_sessions":true,`), 1), 0o600); err != nil {
		t.Fatal(err)
	}
	hiddenTime := now.Add(-time.Minute)
	if err := os.Chtimes(hidden, hiddenTime, hiddenTime); err != nil {
		t.Fatal(err)
	}
	mustUpdate(t, x)

	docPaths := func(docs []SessionDoc) []string {
		var out []string
		for _, d := range docs {
			out = append(out, d.Path)
		}
		return out
	}
	got, err := x.Recent(context.Background(), "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if p := docPaths(got); len(p) != 4 || p[0] != c || p[1] != b || p[2] != a || p[3] != hidden {
		t.Fatalf("recent order wrong (%d): %v", len(p), p)
	}
	if got, _ = x.Recent(context.Background(), "/proj/a/", 1); len(got) != 1 || got[0].Path != c {
		t.Fatalf("recent cwd/limit = %v", docPaths(got))
	}
	for _, text := range []string{"", "  ", "@here"} {
		r, err := x.Query(context.Background(), Query{Text: text, CWD: "/proj/./a"})
		if err != nil {
			t.Fatal(err)
		}
		if len(r.Sessions) != 3 || r.Sessions[0].Doc.Path != c || r.Sessions[1].Doc.Path != a || r.Sessions[2].Doc.Path != hidden || len(r.Sessions[0].Hits) != 0 || r.Sessions[0].Count != 0 {
			t.Fatalf("empty query %q = %+v", text, r.Sessions)
		}
	}
	if r, _ := x.Query(context.Background(), Query{Text: "", Limit: 2}); len(r.Sessions) != 2 {
		t.Fatalf("empty query limit = %d", len(r.Sessions))
	}
	fresh := openTestIndex(t, t.TempDir())
	if got, err := fresh.Recent(context.Background(), "", 0); err != nil || got != nil {
		t.Fatalf("recent without index = %v, %v", got, err)
	}
}

func TestUpdateAppendRefreshesTitleOnRename(t *testing.T) {
	root := t.TempDir()
	x := openTestIndex(t, root)
	a := newRootSession(t, root, "/proj/a", msg(provider.RoleUser, "first prompt"))
	mustUpdate(t, x)

	before, _ := os.Stat(a)
	appendSession(t, a, msg(provider.RoleAssistant, "plain reply"))
	after, _ := os.Stat(a)
	st := mustUpdate(t, x)
	if st.Appended != 1 || st.ScannedBytes != after.Size()-before.Size() {
		t.Fatalf("plain append read more than the tail: %+v (tail %d)", st, after.Size()-before.Size())
	}

	s, _, err := core.OpenSession(a)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateTitle("Renamed Title"); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	size, _ := os.Stat(a)
	st = mustUpdate(t, x)
	if st.Appended != 1 || st.ScannedBytes <= size.Size()-after.Size() {
		t.Fatalf("rename append did not refresh the summary: %+v", st)
	}
	docs, err := x.Recent(context.Background(), "", 0)
	if err != nil || len(docs) != 1 || docs[0].Title != "Renamed Title" {
		t.Fatalf("title after rename = %+v, %v", docs, err)
	}
	appendSession(t, a, msg(provider.RoleUser, "after generated rename"))
	mustUpdate(t, x)
	docs, err = x.Recent(context.Background(), "", 0)
	if err != nil || len(docs) != 1 || docs[0].Renamed {
		t.Fatalf("reused summary lost generated-title state = %+v, %v", docs, err)
	}
	if err := core.RenameSession(a, "User title"); err != nil {
		t.Fatal(err)
	}
	mustUpdate(t, x)
	appendSession(t, a, msg(provider.RoleAssistant, "after user rename"))
	mustUpdate(t, x)
	docs, err = x.Recent(context.Background(), "", 0)
	if err != nil || len(docs) != 1 || !docs[0].Renamed {
		t.Fatalf("reused summary lost explicit rename = %+v, %v", docs, err)
	}
}

func TestUpdateAbortsOnUnreadableBucket(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs POSIX permissions and a non-root user")
	}
	root := t.TempDir()
	x := openTestIndex(t, root)
	a := newRootSession(t, root, "/proj/a", msg(provider.RoleUser, "alphaword"))
	gen := mustUpdate(t, x).Gen
	bucket := filepath.Dir(a)
	if err := os.Chmod(bucket, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(bucket, 0o755) })
	if _, err := x.update(context.Background(), nil); err == nil {
		t.Fatal("update over an unreadable bucket succeeded")
	}
	if cur, _ := readCurrent(x.dir); cur != gen {
		t.Fatalf("generation changed: %d -> %d", gen, cur)
	}
	os.Chmod(bucket, 0o755)
	if got := hitPaths(t, x, "alpha"); len(got) != 1 {
		t.Fatalf("doc lost: %v", got)
	}
}

func TestUpdateDropsDocDeletedDuringScan(t *testing.T) {
	root := t.TempDir()
	x := openTestIndex(t, root)
	a := newRootSession(t, root, "/proj/a", msg(provider.RoleUser, "vanishmarker"))
	mustUpdate(t, x)
	newRootSession(t, root, "/proj/b", msg(provider.RoleUser, "newword"))
	// progress runs after listing and before the merge: delete the
	// unchanged session then, as a racing delete+Forget would.
	st, err := x.update(context.Background(), func(done, total int) {
		if done == total {
			os.Remove(a)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if st.Deleted != 1 || searchDirContains(t, x, "vanishmarker") || len(hitPaths(t, x, "vanishmarker")) != 0 {
		t.Fatalf("deleted doc republished: %+v", st)
	}
}

func TestUpdateCleansStaleGenerationsFirst(t *testing.T) {
	root := t.TempDir()
	x := openTestIndex(t, root)
	newRootSession(t, root, "/proj/a", msg(provider.RoleUser, "alphaword"))
	gen := mustUpdate(t, x).Gen
	// A generation a Windows reader kept open would linger like this.
	stale := filepath.Join(x.dir, segName(gen+5))
	if err := os.WriteFile(stale, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if st := mustUpdate(t, x); st.Wrote {
		t.Fatalf("idle update wrote: %+v", st)
	}
	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("stale generation not removed by an idle update")
	}
}

func TestManagedPath(t *testing.T) {
	root := t.TempDir()
	x := openTestIndex(t, root)
	a := newRootSession(t, root, "/proj/a", msg(provider.RoleUser, "x1"))
	outside := filepath.Join(t.TempDir(), "s.jsonl")
	os.WriteFile(outside, []byte("{}\n"), 0o600)
	deep := filepath.Join(filepath.Dir(a), "sub", "s.jsonl")
	if !x.managedPath(a) || x.managedPath(outside) || x.managedPath(deep) || x.managedPath(filepath.Join(filepath.Dir(a), "x.txt")) {
		t.Fatal("managedPath accepted a path outside the session buckets")
	}
	if runtime.GOOS != "windows" {
		link := filepath.Join(filepath.Dir(a), "link.jsonl")
		if err := os.Symlink(outside, link); err == nil && x.managedPath(link) {
			t.Fatal("managedPath followed a symlink")
		}
	}
}
