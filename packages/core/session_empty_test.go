package core

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/bnema/zut/packages/provider"
)

// ageFile moves path out of the recently-written grace period.
func ageFile(t *testing.T, path string) {
	t.Helper()
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
}

func newPruneSession(t *testing.T, root, cwd string) *Session {
	t.Helper()
	s, err := NewSession(root, cwd, "p", "m", "v")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// abandonedSession leaves an old empty transcript behind, as a crash would.
func abandonedSession(t *testing.T, root, cwd string) string {
	t.Helper()
	s := newPruneSession(t, root, cwd)
	if err := s.writer.Close(); err != nil {
		t.Fatal(err)
	}
	ageFile(t, s.Path)
	return s.Path
}

func userMessage(text string) provider.Message {
	return provider.Message{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: text}}}
}

func assertExists(t *testing.T, path string, want bool) {
	t.Helper()
	_, err := os.Stat(path)
	if got := err == nil; got != want || (err != nil && !errors.Is(err, os.ErrNotExist)) {
		t.Fatalf("%s exists = %v (%v), want %v", path, got, err, want)
	}
}

func TestPruneKeepsConversationOfOpenEmptySession(t *testing.T) {
	root, cwd := t.TempDir(), t.TempDir()
	first := newPruneSession(t, root, cwd)
	ageFile(t, first.Path)

	PruneEmptySessions(root, cwd) // the second start
	newPruneSession(t, root, cwd)

	if err := first.AppendMessage(userMessage("keep me")); err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, msgs, err := OpenSession(first.Path)
	if err != nil {
		t.Fatalf("conversation lost: %v", err)
	}
	defer reopened.Close()
	if got := firstUserTextFromMessages(msgs); got != "keep me" {
		t.Fatalf("message = %q", got)
	}
}

func TestPruneKeepsReopenedEmptySession(t *testing.T) {
	root, cwd := t.TempDir(), t.TempDir()
	path := abandonedSession(t, root, cwd)
	s, _, err := OpenSession(path)
	if err != nil {
		t.Fatal(err)
	}
	PruneEmptySessions(root, cwd)
	assertExists(t, path, true)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	PruneEmptySessions(root, cwd)
	assertExists(t, path, false)
}

func TestPruneRemovesOnlyOldAbandonedSessions(t *testing.T) {
	root, cwd := t.TempDir(), t.TempDir()
	abandoned := abandonedSession(t, root, cwd)
	recent := abandonedSession(t, root, cwd)
	if err := os.Chtimes(recent, time.Now(), time.Now()); err != nil {
		t.Fatal(err)
	}
	used := newPruneSession(t, root, cwd)
	if err := used.AppendMessage(userMessage("hi")); err != nil {
		t.Fatal(err)
	}
	if err := used.Close(); err != nil {
		t.Fatal(err)
	}
	ageFile(t, used.Path)
	before, err := os.ReadFile(used.Path)
	if err != nil {
		t.Fatal(err)
	}

	PruneEmptySessions(root, cwd)

	assertExists(t, abandoned, false)
	assertExists(t, abandoned+".lock", false)
	assertExists(t, recent, true)
	after, err := os.ReadFile(used.Path)
	if err != nil || !slices.Equal(before, after) {
		t.Fatalf("session with messages changed: %v", err)
	}
	// Empty files that survive are not offered for resume.
	if got := ListResumableSessions(root, cwd); !slices.Equal(got, []string{used.Path}) {
		t.Fatalf("resumable = %v", got)
	}
	if got := LatestSession(root, cwd); got != used.Path {
		t.Fatalf("latest = %q", got)
	}
}

func TestPruneHonorsSiblingLockFile(t *testing.T) {
	root, cwd := t.TempDir(), t.TempDir()

	// A lock that cannot be taken keeps the file.
	broken := abandonedSession(t, root, cwd)
	if err := os.Mkdir(broken+".lock", 0o700); err != nil {
		t.Fatal(err)
	}
	// A free lock file does not, and stays in place.
	stale := abandonedSession(t, root, cwd)
	if err := os.WriteFile(stale+".lock", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	PruneEmptySessions(root, cwd)
	assertExists(t, broken, true)
	assertExists(t, stale, false)
	assertExists(t, stale+".lock", true)

	if runtime.GOOS == "windows" {
		return // no advisory lock helper; open handles protect files there
	}
	// A lock held by an older daemon keeps the file.
	held := abandonedSession(t, root, cwd)
	lock, err := os.OpenFile(held+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if !tryLockExclusive(lock) {
		t.Fatal("cannot take the lock")
	}
	PruneEmptySessions(root, cwd)
	assertExists(t, held, true)
}

func TestCloseKeepsEmptySessionOpenedElsewhere(t *testing.T) {
	root, cwd := t.TempDir(), t.TempDir()
	first := newPruneSession(t, root, cwd)
	second, _, err := OpenSession(first.Path)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	assertExists(t, first.Path, true)
}

func TestPruneRemovesOnlyTranscriptsKnownToHoldNothing(t *testing.T) {
	const meta = `{"type":"meta","meta":{"id":"i","cwd":"/w","model":"m","provider":"p","daemon_ids":["d"]}}` + "\n"
	metaWith := func(field string) string {
		return `{"type":"meta","meta":{"id":"i","cwd":"/w",` + field + `}}` + "\n"
	}
	for name, tc := range map[string]struct {
		content string
		keep    bool
	}{
		"meta only":           {content: meta},
		"zero usage":          {content: meta + `{"type":"usage","usage":{},"cumulative":{}}` + "\n"},
		"zero bytes":          {content: ""},
		"truncated message":   {content: meta + `{"type":"message","message":{"role":"us`, keep: true},
		"trailing garbage":    {content: meta + `{"type":"usage"}x` + "\n", keep: true},
		"spent usage":         {content: meta + `{"type":"usage","cumulative":{"input_tokens":1,"cost_usd":1}}` + "\n", keep: true},
		"retry record":        {content: meta + `{"type":"usage","retry_lifecycle":[{}]}` + "\n", keep: true},
		"compaction":          {content: meta + `{"type":"compaction","messages":[]}` + "\n", keep: true},
		"rename":              {content: meta + `{"type":"rename","title":"x"}` + "\n", keep: true},
		"extension state":     {content: meta + `{"type":"extension_state","extension":"e","state":{}}` + "\n", keep: true},
		"unknown row":         {content: meta + `{"type":"future"}` + "\n", keep: true},
		"unknown row field":   {content: meta + `{"type":"usage","future":1}` + "\n", keep: true},
		"title":               {content: metaWith(`"title":"x"`), keep: true},
		"compact handoff":     {content: metaWith(`"compact_handoff":{}`), keep: true},
		"mission":             {content: metaWith(`"mission":{}`), keep: true},
		"goal":                {content: metaWith(`"goal":{}`), keep: true},
		"goal history":        {content: metaWith(`"goal_history":[{}]`), keep: true},
		"plan":                {content: metaWith(`"plan":{}`), keep: true},
		"rules":               {content: metaWith(`"rules":{}`), keep: true},
		"skills":              {content: metaWith(`"skills":[{}]`), keep: true},
		"empty branch":        {content: metaWith(`"parent":"x","fork_point":2,"hide_from_sessions":true`)},
		"branch with goal":    {content: metaWith(`"parent":"x","hide_from_sessions":true,"goal":{}`), keep: true},
		"unknown meta field":  {content: metaWith(`"future":1`), keep: true},
		"cleared then stated": {content: metaWith(`"plan":{}`) + meta, keep: true},
	} {
		t.Run(name, func(t *testing.T) {
			root, cwd := t.TempDir(), t.TempDir()
			path := abandonedSession(t, root, cwd)
			if err := os.WriteFile(path, []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}
			ageFile(t, path)
			PruneEmptySessions(root, cwd)
			assertExists(t, path, tc.keep)
		})
	}
}

// conversation returns the path of a closed session with one message, last
// written two hours ago, so that anything newer is tried first by --continue.
func conversation(t *testing.T, root, cwd string) string {
	t.Helper()
	s := newPruneSession(t, root, cwd)
	if err := s.AppendMessage(userMessage("original")); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(s.Path, old, old); err != nil {
		t.Fatal(err)
	}
	return s.Path
}

func TestLatestSessionSkipsDamagedStart(t *testing.T) {
	const meta = `{"type":"meta","meta":{"id":"i","cwd":"/w","model":"m","provider":"p"}}` + "\n"
	const zeroUsage = `{"type":"usage","usage":{},"cumulative":{}}` + "\n"
	for name, content := range map[string]string{
		"truncated header":                meta[:20],
		"truncated first message":         meta + `{"type":"message","message":{"role":"us`,
		"truncated after blank rows":      meta + zeroUsage + meta + `{"type":"message","mess`,
		"NUL tail":                        meta + "\x00\x00\x00\x00",
		"header is not meta":              zeroUsage,
		"goal in header, damaged message": `{"type":"meta","meta":{"id":"i","cwd":"/w","goal":{}}}` + "\n{",
	} {
		t.Run(name, func(t *testing.T) {
			root, cwd := t.TempDir(), t.TempDir()
			original := conversation(t, root, cwd)
			damaged := abandonedSession(t, root, cwd)
			if err := os.WriteFile(damaged, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			ageFile(t, damaged)
			PruneEmptySessions(root, cwd)
			if got := LatestSession(root, cwd); got != original {
				t.Fatalf("latest = %q, want %q", got, original)
			}
			assertExists(t, original, true)
			// Only the file without a complete header row is provably empty.
			assertExists(t, damaged, name != "header is not meta")
		})
	}
}

func TestLatestSessionSelectsStateInHeaderOnly(t *testing.T) {
	root, cwd := t.TempDir(), t.TempDir()
	conversation(t, root, cwd)
	path := abandonedSession(t, root, cwd)
	content := `{"type":"meta","meta":{"id":"i","cwd":"/w","plan":{}}}` + "\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	ageFile(t, path)
	if got := LatestSession(root, cwd); got != path {
		t.Fatalf("latest = %q, want %q", got, path)
	}
}

// emptyBranch is what /session tree leaves when the first message is selected
// and nothing is sent.
func emptyBranch(t *testing.T, parent, root, cwd string) string {
	t.Helper()
	path, err := BranchSessionHidden(parent, root, cwd, "v", 0)
	if err != nil {
		t.Fatal(err)
	}
	ageFile(t, path)
	return path
}

func TestPruneRemovesAbandonedEmptyBranch(t *testing.T) {
	root, cwd := t.TempDir(), t.TempDir()
	original := conversation(t, root, cwd)
	branch := emptyBranch(t, original, root, cwd)
	if got := LatestSession(root, cwd); got != original {
		t.Fatalf("latest = %q, want %q", got, original)
	}
	PruneEmptySessions(root, cwd)
	assertExists(t, branch, false)
	assertExists(t, original, true)
}

func TestPruneKeepsOpenEmptyBranch(t *testing.T) {
	root, cwd := t.TempDir(), t.TempDir()
	branch := emptyBranch(t, conversation(t, root, cwd), root, cwd)
	s, _, err := OpenSession(branch)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	PruneEmptySessions(root, cwd)
	assertExists(t, branch, true)
}

func TestPruneKeepsEmptyBranchWithDescendant(t *testing.T) {
	root, cwd := t.TempDir(), t.TempDir()
	branch := emptyBranch(t, conversation(t, root, cwd), root, cwd)
	child := emptyBranch(t, branch, root, cwd)
	s, _, err := OpenSession(child)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AppendMessage(userMessage("in the child")); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	ageFile(t, child)
	PruneEmptySessions(root, cwd)
	assertExists(t, branch, true)
	assertExists(t, child, true)
}

func TestCloseKeepsSessionWithBranch(t *testing.T) {
	root, cwd := t.TempDir(), t.TempDir()
	s := newPruneSession(t, root, cwd)
	emptyBranch(t, s.Path, root, cwd)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	assertExists(t, s.Path, true)
}

// skipUnlessPermissionsApply skips where chmod cannot make something unreadable.
func skipUnlessPermissionsApply(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs unix permissions and a non-root user")
	}
}

func TestPruneAndCloseSkipFifoSiblings(t *testing.T) {
	root, cwd := t.TempDir(), t.TempDir()
	stub := abandonedSession(t, root, cwd)
	s := newPruneSession(t, root, cwd)
	fifo := filepath.Join(filepath.Dir(stub), "pipe.jsonl")
	if err := makeFifo(fifo); err != nil {
		t.Skipf("fifos unsupported: %v", err)
	}
	withoutBlockingOnFifo(t, fifo, func() {
		PruneEmptySessions(root, cwd)
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	assertExists(t, stub, false)
	assertExists(t, s.Path, false)
}

func TestResumeListsSkipFifo(t *testing.T) {
	root, cwd := t.TempDir(), t.TempDir()
	want := conversation(t, root, cwd)
	ageFile(t, want) // the FIFO is newer, so it is looked at first
	fifo := filepath.Join(filepath.Dir(want), "pipe.jsonl")
	if err := makeFifo(fifo); err != nil {
		t.Skipf("fifos unsupported: %v", err)
	}
	withoutBlockingOnFifo(t, fifo, func() {
		if got := LatestSession(root, cwd); got != want {
			t.Errorf("LatestSession = %q, want %q", got, want)
		}
		if got := ListResumableSessions(root, cwd); !slices.Equal(got, []string{want}) {
			t.Errorf("ListResumableSessions = %q, want only %q", got, want)
		}
	})
}

// withoutBlockingOnFifo fails the test if fn blocks opening fifo.
func withoutBlockingOnFifo(t *testing.T, fifo string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	for hangs := 0; ; {
		select {
		case <-done:
			return
		case <-time.After(5 * time.Second):
			if hangs++; hangs > 3 {
				t.Fatal("still blocked on a fifo")
			}
			t.Error("blocked on a fifo")
			// Release the blocked reader so that the suite goes on.
			w, err := os.OpenFile(fifo, os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			_ = w.Close()
		}
	}
}

func TestPruneAndCloseKeepStubsNextToUnopenableSibling(t *testing.T) {
	skipUnlessPermissionsApply(t)
	root, cwd := t.TempDir(), t.TempDir()
	sibling := conversation(t, root, cwd)
	stub := abandonedSession(t, root, cwd)
	s := newPruneSession(t, root, cwd)
	if err := os.Chmod(sibling, 0); err != nil {
		t.Fatal(err)
	}
	PruneEmptySessions(root, cwd)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	assertExists(t, stub, true)
	assertExists(t, s.Path, true)
}

func TestPruneAndCloseKeepEverythingInUnlistableDirectory(t *testing.T) {
	skipUnlessPermissionsApply(t)
	root, cwd := t.TempDir(), t.TempDir()
	stub := abandonedSession(t, root, cwd)
	s := newPruneSession(t, root, cwd)
	dir := filepath.Dir(stub)
	// Files stay reachable and removable; only listing fails.
	if err := os.Chmod(dir, 0o300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	PruneEmptySessions(root, cwd)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	assertExists(t, stub, true)
	assertExists(t, s.Path, true)
}

func TestPruneReadsBranchParentsAtMostOnce(t *testing.T) {
	root, cwd := t.TempDir(), t.TempDir()
	conversation(t, root, cwd)
	dir := SessionsDir(root, cwd)
	scans := 0
	scan := func(dir string) (map[string]bool, error) {
		scans++
		return branchParents(dir)
	}

	pruneSessions(dir, scan)
	if scans != 0 {
		t.Fatalf("scans without a stub = %d", scans)
	}

	var stubs []string
	for range 20 {
		stubs = append(stubs, abandonedSession(t, root, cwd))
	}
	pruneSessions(dir, scan)
	if scans != 1 {
		t.Fatalf("scans with %d stubs = %d, want 1", len(stubs), scans)
	}
	for _, stub := range stubs {
		assertExists(t, stub, false)
	}
}

func TestCloseKeepsUserState(t *testing.T) {
	for name, write := range map[string]func(*Session) error{
		"rules":  func(s *Session) error { return s.UpdateRules([]Rule{{}}) },
		"skills": func(s *Session) error { return s.UpdateSkills([]RetainedSkill{{Name: "n"}}) },
		"rename": func(s *Session) error { return RenameSession(s.Path, "mine") },
	} {
		t.Run(name, func(t *testing.T) {
			s := newPruneSession(t, t.TempDir(), t.TempDir())
			if err := write(s); err != nil {
				t.Fatal(err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			assertExists(t, s.Path, true)
		})
	}
}

func TestCloseKeepsMessageWrittenByAnotherOpener(t *testing.T) {
	first := newPruneSession(t, t.TempDir(), t.TempDir())
	second, _, err := OpenSession(first.Path)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	if err := second.AppendMessage(userMessage("from B")); err != nil {
		t.Fatal(err)
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	assertExists(t, first.Path, true)
}

func TestPruneConcurrentWithOpen(t *testing.T) {
	root, cwd := t.TempDir(), t.TempDir()
	for range 50 {
		path := abandonedSession(t, root, cwd)
		var (
			wg     sync.WaitGroup
			opened *Session
			err    error
		)
		start := make(chan struct{})
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			PruneEmptySessions(root, cwd)
		}()
		go func() {
			defer wg.Done()
			<-start
			opened, _, err = OpenSession(path)
		}()
		close(start)
		wg.Wait()
		// Either the pruner won and the open failed, or the file is there.
		// Windows may report a file being deleted as access denied.
		if err != nil {
			assertExists(t, path, false)
			continue
		}
		assertExists(t, path, true)
		if err := opened.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
