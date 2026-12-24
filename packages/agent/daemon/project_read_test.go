package daemon

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/mock"

	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/agent/session/sessionmocks"
)

// bareDaemon registers one session per cwd, with IDs a, b, ..., without
// running the daemon, so that a test can live in a synctest bubble.
func bareDaemon(t *testing.T, cwds ...string) (*Daemon, []*testSession) {
	t.Helper()
	d := New(sessionmocks.NewMockFactory(t))
	var sessions []*testSession
	for i, cwd := range cwds {
		s := newTestSession(t, string(rune('a'+i)))
		s.info.CWD = cwd
		id := session.ID(s.info.ID)
		d.reg[id] = &entry{id: id, h: s.h}
		sessions = append(sessions, s)
	}
	return d, sessions
}

// faultyDisk is the disk with chosen paths hanging or failing.
type faultyDisk struct {
	mu    sync.Mutex
	hang  map[string]chan struct{}
	fail  map[string]error
	calls map[pathQuery]int
}

func newFaultyDisk(t *testing.T, d *Daemon) *faultyDisk {
	t.Helper()
	disk := &faultyDisk{hang: map[string]chan struct{}{}, fail: map[string]error{}, calls: map[pathQuery]int{}}
	reader := newMockGitReader(t)
	reader.EXPECT().ReadGit(mock.Anything, mock.Anything).RunAndReturn(func(path string, search bool) (gitMetadata, error) {
		disk.mu.Lock()
		disk.calls[pathQuery{path, search}]++
		hang, fail := disk.hang[path], disk.fail[path]
		disk.mu.Unlock()
		if hang != nil {
			<-hang
		}
		if fail != nil {
			return gitMetadata{}, fail
		}
		return diskGit{}.ReadGit(path, search)
	}).Maybe()
	d.work.reader = reader
	return disk
}

// stall makes reads of path hang until the returned function is called.
func (f *faultyDisk) stall(path string) (release func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	hang := make(chan struct{})
	f.hang[path] = hang
	return func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		delete(f.hang, path)
		close(hang)
	}
}

func (f *faultyDisk) setError(path string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail[path] = err
}

func (f *faultyDisk) count(path string, search bool) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[pathQuery{path, search}]
}

func TestTreeStuckPath(t *testing.T) {
	base := testDir(t)
	app, lib, dead := filepath.Join(base, "app"), filepath.Join(base, "lib"), filepath.Join(base, "dead")
	testRepo(t, app, "main")
	testRepo(t, lib, "trunk")
	testRepo(t, dead, "never-seen")
	synctest.Test(t, func(t *testing.T) {
		d, _ := bareDaemon(t, app, lib, dead, app)
		disk := newFaultyDisk(t, d)
		releaseDead := disk.stall(dead)
		defer releaseDead()
		d.RecordWrites("a", "", []string{filepath.Join(app, "f")})
		d.RecordWrites("b", "", []string{filepath.Join(app, "f")})
		timed := func(ctx context.Context) (session.Tree, time.Duration) {
			start := time.Now()
			tree := d.Tree(ctx, "a")
			return tree, time.Since(start)
		}
		check := func(tree session.Tree, libBranch string) {
			t.Helper()
			if got := nodesOf(tree, "a")[app].Work; !reflect.DeepEqual(got, work("main")) {
				t.Fatalf("a = %+v", got)
			}
			b := nodesOf(tree, "b")
			if len(b) != 2 || !reflect.DeepEqual(b[app].Work, work("main", "f")) || !reflect.DeepEqual(b[lib].Work, work(libBranch)) {
				t.Fatalf("b = %+v", b)
			}
			// Never read: the plain working directory.
			if c := nodesOf(tree, "c"); len(c) != 1 || c[dead].Info.ID != "c" || c[dead].Info.RepoRoot != "" {
				t.Fatalf("c = %+v", c)
			}
			if len(nodesOf(tree, "d")) != 1 {
				t.Fatalf("d missing: %+v", tree)
			}
		}
		tree, took := timed(context.Background())
		if took != treeWaitLimit {
			t.Fatalf("first call took %v", took)
		}
		check(tree, "trunk")

		// A path read before stalls: its last known metadata stays, while the
		// others are still read again.
		releaseApp := disk.stall(app)
		writeTestFile(t, filepath.Join(lib, ".git", "HEAD"), "ref: refs/heads/next\n")
		tree, took = timed(context.Background())
		if took != treeWaitLimit {
			t.Fatalf("newly stuck call took %v", took)
		}
		check(tree, "next")
		reads := disk.count(app, true)
		for range 20 {
			if tree, took = timed(context.Background()); took != 0 {
				t.Fatalf("known stuck call took %v", took)
			}
		}
		check(tree, "next")
		if disk.count(app, true) != reads || disk.count(app, false) != 2 || disk.count(dead, true) != 1 {
			t.Fatalf("reads of stuck paths: %v", disk.calls)
		}

		// No lock is held by a stuck read.
		d.RecordWrites("b", "kid", []string{filepath.Join(lib, "g")})
		d.mu.Lock()
		d.dropWorkLocked("d")
		d.mu.Unlock()

		start := time.Now()
		if infos := d.List(context.Background()); len(infos) != 4 || infos[0].RepoRoot != app || infos[2].RepoRoot != "" {
			t.Fatalf("list = %+v", infos)
		}
		if time.Since(start) != 0 {
			t.Fatal("List waited")
		}
		releaseApp()
		synctest.Wait()

		// A cancelled call does not wait, and leaves no session out.
		release := disk.stall(lib)
		defer release()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if tree, took = timed(ctx); took != 0 {
			t.Fatalf("cancelled call took %v", took)
		}
		for _, id := range []string{"a", "b", "c", "d"} {
			if len(nodesOf(tree, id)) == 0 {
				t.Fatalf("%s missing: %+v", id, tree)
			}
		}
	})
}

// The first call after a long break must not forget what it is about to need.
func TestTreeSlowReadAfterBreak(t *testing.T) {
	base := testDir(t)
	app := filepath.Join(base, "app")
	testRepo(t, app, "main")
	cwd := filepath.Join(app, "pkg")
	if err := os.Mkdir(cwd, 0o700); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		d, _ := bareDaemon(t, cwd)
		disk := newFaultyDisk(t, d)
		before := d.Tree(context.Background(), "a")
		time.Sleep(pathRetention + time.Minute) // fake time
		release := disk.stall(cwd)
		defer release()
		if after := d.Tree(context.Background(), "a"); !reflect.DeepEqual(nodesOf(after, "a"), nodesOf(before, "a")) || nodesOf(after, "a")[app].Info.RepoRoot != app {
			t.Fatalf("after the break: %+v, before: %+v", after, before)
		}
	})
}

// A file that cannot be read says nothing, unlike a missing or malformed one.
func TestReadGitUnreadableFiles(t *testing.T) {
	if os.Geteuid() == 0 || os.PathSeparator == '\\' {
		t.Skip("needs file permissions that apply")
	}
	base := testDir(t)
	app := filepath.Join(base, "app")
	testRepo(t, app, "main")
	bare := filepath.Join(base, "bare.git")
	linked := filepath.Join(base, "linked")
	writeTestFile(t, filepath.Join(bare, "config"), "[core]\n\tbare = true\n")
	writeTestFile(t, filepath.Join(bare, "worktrees", "linked", "HEAD"), "ref: refs/heads/topic\n")
	writeTestFile(t, filepath.Join(bare, "worktrees", "linked", "commondir"), "../..\n")
	writeTestFile(t, filepath.Join(linked, ".git"), "gitdir: "+filepath.Join(bare, "worktrees", "linked")+"\n")
	for root, file := range map[string]string{
		app:    filepath.Join(app, ".git", "HEAD"),
		linked: filepath.Join(bare, "config"),
	} {
		if _, err := (diskGit{}).ReadGit(root, false); err != nil {
			t.Fatalf("%s: %v", root, err)
		}
		if err := os.Chmod(file, 0); err != nil {
			t.Fatal(err)
		}
		if m, err := (diskGit{}).ReadGit(root, false); err == nil {
			t.Errorf("unreadable %s = %+v", file, m)
		}
	}
	if err := os.Remove(filepath.Join(app, ".git", "HEAD")); err != nil {
		t.Fatal(err)
	}
	if m, err := (diskGit{}).ReadGit(app, false); err != nil || !m.worktree || m.branch != "" {
		t.Errorf("missing HEAD = %+v, %v", m, err)
	}
}

func TestTreeKeepsWritesOnReadFailure(t *testing.T) {
	base := testDir(t)
	app, other := filepath.Join(base, "app"), filepath.Join(base, "other")
	testRepo(t, app, "main")
	testRepo(t, other, "else")
	wt := filepath.Join(base, "wt")
	testLinked(t, filepath.Join(app, ".git"), wt, "feat", false)
	d, _ := bareDaemon(t, base)
	disk := newFaultyDisk(t, d)
	ctx := context.Background()
	d.RecordWrites("a", "", []string{filepath.Join(wt, "f")})

	// Never read since the write, then read once and failing afterwards.
	disk.setError(wt, fs.ErrPermission)
	if got := nodesOf(d.Tree(ctx, ""), "a")[app].Work; !reflect.DeepEqual(got, work("")) {
		t.Fatalf("unread = %+v", got)
	}
	disk.setError(wt, nil)
	d.Tree(ctx, "")
	disk.setError(wt, fs.ErrPermission)
	if got := nodesOf(d.Tree(ctx, ""), "a")[app].Work; !reflect.DeepEqual(got, work("feat")) {
		t.Fatalf("failing = %+v", got)
	}
	disk.setError(wt, nil)

	// The path now holds another project.
	writeTestFile(t, filepath.Join(wt, ".git"), "gitdir: "+filepath.ToSlash(filepath.Join(other, ".git"))+"\n")
	if a := nodesOf(d.Tree(ctx, ""), "a"); len(a) != 1 || a[base].Info.ID != "a" {
		t.Fatalf("moved = %+v", a)
	}
	if n := len(d.work.writes["a"]); n != 0 {
		t.Fatalf("remembered writes = %d", n)
	}
}

func TestTreeListsWorkingDirectoryProjectWithWritesElsewhere(t *testing.T) {
	base := testDir(t)
	app, lib := filepath.Join(base, "app"), filepath.Join(base, "lib")
	testRepo(t, app, "main")
	testRepo(t, lib, "trunk")
	d, _ := bareDaemon(t, app, base, "")
	d.RecordWrites("c", "", []string{filepath.Join(lib, "f")})
	d.RecordWrites("a", "", []string{filepath.Join(lib, "f")})
	d.RecordWrites("b", "kid", []string{filepath.Join(lib, "f")})
	tree := d.Tree(context.Background(), "")
	a := nodesOf(tree, "a")
	if len(a) != 2 || !reflect.DeepEqual(a[app].Work, work("main")) || !reflect.DeepEqual(a[lib].Work, work("trunk")) {
		t.Fatalf("a = %+v", a)
	}
	// A plain directory is listed only without writes.
	if b := nodesOf(tree, "b"); len(b) != 1 || b[lib].ResidentWork == nil {
		t.Fatalf("b = %+v", b)
	}
	if c := nodesOf(tree, "c"); len(c) != 1 || c[lib].Info.ID != "c" {
		t.Fatalf("c = %+v", c)
	}
}

func TestTreeViewerWithWritesElsewhere(t *testing.T) {
	base := testDir(t)
	app, lib := filepath.Join(base, "app"), filepath.Join(base, "lib")
	testRepo(t, app, "main")
	testRepo(t, lib, "trunk")
	d, _ := bareDaemon(t, app, app)
	d.RecordWrites("a", "", []string{filepath.Join(lib, "f")})
	tree := d.Tree(context.Background(), "a")
	for _, id := range []string{"a", "b"} {
		if got := nodesOf(tree, id)[app]; got.Info.ID != id || !reflect.DeepEqual(got.Work, work("main")) {
			t.Fatalf("%s in app = %+v", id, got)
		}
	}
}

func TestReadGitBranchDuringRebase(t *testing.T) {
	base := testDir(t)
	app := filepath.Join(base, "app")
	testRepo(t, app, "main")
	wt := filepath.Join(base, "wt")
	testLinked(t, filepath.Join(app, ".git"), wt, "feat/x", false)
	gitDir := filepath.Join(app, ".git", "worktrees", "wt")
	branch := func() string {
		t.Helper()
		m, err := (diskGit{}).ReadGit(wt, false)
		if err != nil || !m.worktree {
			t.Fatalf("read = %+v, %v", m, err)
		}
		return m.branch
	}
	writeTestFile(t, filepath.Join(gitDir, "HEAD"), "0123456789abcdef\n")
	if got := branch(); got != "" {
		t.Fatalf("detached = %q", got)
	}
	for _, state := range []string{"rebase-merge", "rebase-apply"} {
		name := filepath.Join(gitDir, state, "head-name")
		for content, want := range map[string]string{
			"refs/heads/feat/x\n": "feat/x",
			"detached HEAD\n":     "",
			"refs/heads/a\nb":     "",
			"refs/heads/a\x00b":   "",
			"refs/heads/" + strings.Repeat("a", maxGitTarget): "",
		} {
			writeTestFile(t, name, content)
			if got := branch(); got != want {
				t.Errorf("%s %.40q = %q", state, content, got)
			}
		}
		if err := os.RemoveAll(filepath.Dir(name)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestTreeNestedWorktreeRecreated(t *testing.T) {
	app := testDir(t)
	testRepo(t, app, "main")
	wt := filepath.Join(app, ".worktrees", "x")
	create := func() { testLinked(t, filepath.Join(app, ".git"), wt, "feat/x", false) }
	create()
	d, _ := bareDaemon(t, wt)
	branch := func() session.ProjectWork { return nodesOf(d.Tree(context.Background(), ""), "a")[app].Work }
	for range 2 {
		if got := branch(); !reflect.DeepEqual(got, work("feat/x")) {
			t.Fatalf("in worktree = %+v", got)
		}
		if err := os.RemoveAll(wt); err != nil {
			t.Fatal(err)
		}
		if got := branch(); !reflect.DeepEqual(got, work("main")) {
			t.Fatalf("after removal = %+v", got)
		}
		create()
	}
}

func TestReadGitRejects(t *testing.T) {
	base := testDir(t)
	for name, target := range map[string]string{
		"long":    strings.Repeat("a/", maxGitTarget),
		"nul":     "a\x00b",
		"newline": "a\nb",
		"empty":   "",
	} {
		root := filepath.Join(base, name)
		writeTestFile(t, filepath.Join(root, ".git"), "gitdir: "+target+"\n")
		if m, err := (diskGit{}).ReadGit(root, false); err == nil || m.worktree {
			t.Errorf("%s gitdir = %+v, %v", name, m, err)
		}
		if name == "empty" {
			continue
		}
		linked := filepath.Join(base, name+"-common")
		testRepo(t, linked, "main")
		writeTestFile(t, filepath.Join(linked, ".git", "commondir"), target)
		if m, err := (diskGit{}).ReadGit(linked, false); err == nil || m.worktree {
			t.Errorf("%s commondir = %+v, %v", name, m, err)
		}
	}

	orphan := filepath.Join(base, "orphan")
	testRepo(t, orphan, "main")
	writeTestFile(t, filepath.Join(orphan, ".git", "commondir"), "../../missing\n")
	if m, err := (diskGit{}).ReadGit(orphan, false); err != nil || m.worktree {
		t.Errorf("missing common directory = %+v, %v", m, err)
	}

	reftable := filepath.Join(base, "reftable")
	testRepo(t, reftable, ".invalid")
	if m, err := (diskGit{}).ReadGit(reftable, false); err != nil || !m.worktree || m.branch != "" {
		t.Errorf("reftable = %+v, %v", m, err)
	}
}

func TestPathCacheBoundAndRetention(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		reader := newMockGitReader(t)
		reader.EXPECT().ReadGit(mock.Anything, mock.Anything).RunAndReturn(func(path string, _ bool) (gitMetadata, error) {
			if strings.HasPrefix(path, "stuck") {
				<-release
			}
			return gitMetadata{dir: path}, nil
		})
		w := projectWork{reader: reader}
		read := func(path string) *pathState {
			p := w.startRead(pathQuery{path: path})
			synctest.Wait()
			return p
		}
		for i := range maxCachedPaths {
			read("p" + string(rune(i+1000)))
			time.Sleep(time.Millisecond) // fake time: orders the last uses
		}
		if read("new") == nil || len(w.paths) != maxCachedPaths || w.paths[pathQuery{path: "p" + string(rune(1000))}] != nil {
			t.Fatalf("oldest not evicted, %d paths", len(w.paths))
		}
		for i := range maxCachedPaths {
			read("stuck" + string(rune(i+1000)))
		}
		if read("one-too-many") != nil || len(w.paths) != maxCachedPaths {
			t.Fatalf("read started beyond the bound, %d paths", len(w.paths))
		}
		close(release)
		synctest.Wait()
		time.Sleep(pathRetention)
		w.prune()
		if len(w.paths) != 0 {
			t.Fatalf("unused paths kept = %d", len(w.paths))
		}
	})
}
