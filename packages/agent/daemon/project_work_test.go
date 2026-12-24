package daemon

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/bnema/zut/packages/agent/session"
)

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// testRepo creates a main worktree on branch at root.
func testRepo(t *testing.T, root, branch string) {
	t.Helper()
	writeTestFile(t, filepath.Join(root, ".git", "HEAD"), "ref: refs/heads/"+branch+"\n")
}

// testLinked creates a linked worktree at root of the repository whose common
// directory is common.
func testLinked(t *testing.T, common, root, branch string, relative bool) {
	t.Helper()
	gitDir := filepath.Join(common, "worktrees", filepath.Base(root))
	writeTestFile(t, filepath.Join(gitDir, "HEAD"), "ref: refs/heads/"+branch+"\n")
	writeTestFile(t, filepath.Join(gitDir, "commondir"), "../..\n")
	target := gitDir
	if relative {
		var err error
		if target, err = filepath.Rel(root, gitDir); err != nil {
			t.Fatal(err)
		}
	}
	writeTestFile(t, filepath.Join(root, ".git"), "gitdir: "+filepath.ToSlash(target)+"\n")
}

func testDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// workDaemon opens one session per working directory, with IDs a, b, ...
func workDaemon(t *testing.T, opts Options, cwds ...string) (*Daemon, []*testSession) {
	t.Helper()
	var sessions []*testSession
	for i := range cwds {
		sessions = append(sessions, newTestSession(t, string(rune('a'+i))))
	}
	d := directoryDaemon(t, opts, sessions...)
	for i, s := range sessions {
		s.set(func(info *session.Info) { info.CWD = cwds[i] })
	}
	return d, sessions
}

// nodesOf returns the nodes of session id by project root.
func nodesOf(tree session.Tree, id string) map[string]session.SessionNode {
	out := map[string]session.SessionNode{}
	for _, ws := range tree.Workspaces {
		for _, node := range ws.Sessions {
			if node.Info.ID == id {
				out[ws.RepoRoot] = node
			}
		}
	}
	return out
}

func work(branch string, conflicts ...string) session.ProjectWork {
	var w session.ProjectWork
	if branch != "" {
		w.Branches = []string{branch}
	}
	w.Conflicts = conflicts
	return w
}

func TestTreeProjectIdentity(t *testing.T) {
	base := testDir(t)
	main := filepath.Join(base, "app")
	testRepo(t, main, "main")
	common := filepath.Join(main, ".git")
	linked := filepath.Join(base, "wt", "linked")
	testLinked(t, common, linked, "feat/a", false)
	relative := filepath.Join(main, ".worktrees", "relative")
	testLinked(t, common, relative, "feat/b", true)
	detached := filepath.Join(base, "wt", "detached")
	testLinked(t, common, detached, "x", false)
	writeTestFile(t, filepath.Join(common, "worktrees", "detached", "HEAD"), "0123456789abcdef\n")

	sub := filepath.Join(main, "vendor", "lib")
	module := filepath.Join(common, "modules", "other-name")
	writeTestFile(t, filepath.Join(module, "HEAD"), "ref: refs/heads/sub\n")
	writeTestFile(t, filepath.Join(module, "config"), "[core]\n\tbare = false\n\tworktree = ../../../vendor/lib\n")
	writeTestFile(t, filepath.Join(sub, ".git"), "gitdir: ../../.git/modules/other-name\n")

	bare := filepath.Join(base, "tool.git")
	writeTestFile(t, filepath.Join(bare, "HEAD"), "ref: refs/heads/main\n")
	bareTree := filepath.Join(base, "wt", "tool")
	testLinked(t, bare, bareTree, "topic", false)

	plain := filepath.Join(base, "plain")
	writeTestFile(t, filepath.Join(plain, "file"), "")

	cases := []struct {
		cwd, root, name, repoRoot string
		work                      session.ProjectWork
	}{
		{main, main, "app", main, work("main")},
		{linked, main, "app", main, work("feat/a")},
		{filepath.Join(relative, "deleted", "dir"), main, "app", main, work("feat/b")},
		{detached, main, "app", main, work("")},
		{sub, sub, "lib", sub, work("sub")},
		{bareTree, bare, "tool", bare, work("topic")},
		{plain, plain, "plain", "", work("")},
	}
	var cwds []string
	for _, tc := range cases {
		cwds = append(cwds, tc.cwd)
	}
	d, sessions := workDaemon(t, Options{}, cwds...)
	for range 2 { // the second call reads the cache
		tree := d.Tree(context.Background(), "")
		infos := d.List(context.Background())
		for i, tc := range cases {
			id := sessions[i].info.ID
			nodes := nodesOf(tree, id)
			node, ok := nodes[tc.root]
			if !ok || len(nodes) != 1 || !reflect.DeepEqual(node.Work, tc.work) {
				t.Errorf("%s: nodes = %+v", tc.cwd, nodes)
			}
			if node.Info.RepoRoot != tc.repoRoot || infos[i].RepoRoot != tc.repoRoot {
				t.Errorf("%s: repo root = %q, %q", tc.cwd, node.Info.RepoRoot, infos[i].RepoRoot)
			}
			for _, ws := range tree.Workspaces {
				if ws.RepoRoot == tc.root && ws.Name != tc.name {
					t.Errorf("%s: name = %q", tc.cwd, ws.Name)
				}
			}
		}
		if len(tree.Workspaces) != 4 {
			t.Fatalf("workspaces = %+v", tree.Workspaces)
		}
	}
}

func TestTreeConflictsAcrossWorktreesAndSubagents(t *testing.T) {
	base := testDir(t)
	app, lib, hub := filepath.Join(base, "app"), filepath.Join(base, "lib"), filepath.Join(base, "projects")
	testRepo(t, app, "main")
	testRepo(t, lib, "trunk")
	wt := filepath.Join(base, "app-wt")
	testLinked(t, filepath.Join(app, ".git"), wt, "feat/x", false)
	writeTestFile(t, filepath.Join(wt, "pkg", "a.go"), "")
	writeTestFile(t, filepath.Join(hub, "note"), "")
	link := filepath.Join(base, "link")
	if err := os.Symlink(wt, link); err != nil {
		t.Logf("symlinks unavailable, writing through the worktree: %v", err)
		link = wt
	}

	d, _ := workDaemon(t, Options{}, app, hub, app)
	ctx := context.Background()
	d.RecordWrites("a", "", []string{filepath.Join(app, "pkg", "a.go"), filepath.Join(app, ".git", "config"), "relative.go", filepath.Join(hub, "note")})
	// The viewer's sub-agent counts as the viewer.
	d.RecordWrites("a", "kid", []string{filepath.Join(lib, "lib.go")})
	// b wrote through a symlink, to a file since deleted, and in two projects.
	d.RecordWrites("b", "", []string{filepath.Join(link, "pkg", "a.go"), filepath.Join(link, "gone", "new.go")})
	d.RecordWrites("b", "w1", []string{filepath.Join(lib, "lib.go"), filepath.Join(lib, "other.go")})
	d.RecordWrites("b", "w2", []string{filepath.Join(wt, "pkg", "a.go")})
	d.RecordWrites("unknown", "", []string{filepath.Join(app, "pkg", "a.go")})

	tree := d.Tree(ctx, "a")
	b := nodesOf(tree, "b")
	if len(b) != 2 {
		t.Fatalf("b nodes = %+v", b)
	}
	if got := b[app]; !reflect.DeepEqual(got.Work, work("feat/x", "pkg/a.go")) ||
		!reflect.DeepEqual(got.ResidentWork, map[string]session.ProjectWork{"w2": work("feat/x", "pkg/a.go")}) {
		t.Fatalf("b in app = %+v", got)
	}
	if got := b[lib]; !reflect.DeepEqual(got.Work, work("")) ||
		!reflect.DeepEqual(got.ResidentWork, map[string]session.ProjectWork{"w1": work("trunk", "lib.go")}) {
		t.Fatalf("b in lib = %+v", got)
	}
	a := nodesOf(tree, "a")
	if len(a) != 2 || !reflect.DeepEqual(a[app].Work, work("main")) || !reflect.DeepEqual(a[lib].ResidentWork["kid"], work("trunk")) {
		t.Fatalf("viewer nodes = %+v", a)
	}
	// c wrote nothing: its cwd's project and branch.
	if c := nodesOf(tree, "c"); len(c) != 1 || !reflect.DeepEqual(c[app].Work, work("main")) || c[app].ResidentWork != nil {
		t.Fatalf("c nodes = %+v", c)
	}
	if got := nodesOf(d.Tree(ctx, ""), "b")[app]; got.Work.Conflicts != nil {
		t.Fatalf("conflicts without viewer = %+v", got)
	}
	for range 5 {
		if again := d.Tree(ctx, "a"); !reflect.DeepEqual(again, tree) {
			t.Fatalf("unstable tree = %+v", again)
		}
	}

	// A removed worktree takes its writes and its cached project with it.
	if err := os.RemoveAll(wt); err != nil {
		t.Fatal(err)
	}
	b = nodesOf(d.Tree(ctx, "a"), "b")
	if len(b) != 1 || b[lib].ResidentWork["w1"].Branches == nil {
		t.Fatalf("after removal = %+v", b)
	}
	d.work.mu.Lock()
	defer d.work.mu.Unlock()
	if n := len(d.work.writes["b"]); n != 2 {
		t.Fatalf("remembered writes = %d", n)
	}
}

func TestTreeRemovedWorktreeAsWorkingDirectory(t *testing.T) {
	base := testDir(t)
	app := filepath.Join(base, "app")
	testRepo(t, app, "main")
	wt := filepath.Join(base, "wt")
	testLinked(t, filepath.Join(app, ".git"), wt, "feat/x", false)
	d, _ := workDaemon(t, Options{}, wt)
	if got := d.Tree(context.Background(), "").Workspaces[0].RepoRoot; got != app {
		t.Fatalf("root = %q", got)
	}
	if err := os.RemoveAll(wt); err != nil {
		t.Fatal(err)
	}
	if ws := d.Tree(context.Background(), "").Workspaces[0]; ws.RepoRoot != wt || ws.Sessions[0].Info.RepoRoot != "" {
		t.Fatalf("after removal = %+v", ws)
	}
}

func TestProjectWorkExpiryBoundAndClose(t *testing.T) {
	app := testDir(t)
	testRepo(t, app, "main")
	var clock struct {
		sync.Mutex
		now time.Time
	}
	clock.now = time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC)
	advance := func(by time.Duration) {
		clock.Lock()
		defer clock.Unlock()
		clock.now = clock.now.Add(by)
	}
	d, _ := workDaemon(t, Options{Clock: func() time.Time {
		clock.Lock()
		defer clock.Unlock()
		return clock.now
	}}, app, app)
	count := func() int {
		d.Tree(context.Background(), "")
		d.work.mu.Lock()
		defer d.work.mu.Unlock()
		return len(d.work.writes["a"])
	}
	old, renewed := filepath.Join(app, "old"), filepath.Join(app, "renewed")
	d.RecordWrites("a", "", []string{old, renewed})
	advance(time.Hour)
	d.RecordWrites("a", "", []string{renewed})
	advance(time.Hour - time.Second)
	if n := count(); n != 2 {
		t.Fatalf("before expiry = %d", n)
	}
	advance(time.Second)
	if n := count(); n != 1 {
		t.Fatalf("after expiry = %d", n)
	}

	var paths []string
	for i := range maxWritesPerSession {
		paths = append(paths, filepath.Join(app, fmt.Sprintf("f%d", i)))
	}
	advance(time.Second)
	d.RecordWrites("a", "", paths)
	if n := count(); n != maxWritesPerSession {
		t.Fatalf("bound = %d", n)
	}
	advance(time.Second)
	d.RecordWrites("a", "kid", []string{old})
	d.work.mu.Lock()
	_, oldest := d.work.writes["a"][writeKey{worktree: app, path: "renewed"}]
	_, first := d.work.writes["a"][writeKey{worktree: app, path: "f0"}]
	_, newest := d.work.writes["a"][writeKey{child: "kid", worktree: app, path: "old"}]
	d.work.mu.Unlock()
	if oldest || first || !newest {
		t.Fatalf("eviction kept renewed=%v f0=%v, newest=%v", oldest, first, newest)
	}

	d.RecordWrites("b", "", []string{old})
	d.opMu.Lock()
	err := d.closeLocked("a", "test", "")
	d.opMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	d.RecordWrites("a", "", []string{old})
	d.work.mu.Lock()
	defer d.work.mu.Unlock()
	if len(d.work.writes) != 1 || len(d.work.writes["b"]) != 1 {
		t.Fatalf("writes after close = %d sessions", len(d.work.writes))
	}
}

func TestProjectWorkConcurrent(t *testing.T) {
	app := testDir(t)
	testRepo(t, app, "main")
	d, _ := workDaemon(t, Options{}, app, app)
	var wg sync.WaitGroup
	for _, id := range []session.ID{"a", "b"} {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for i := range 50 {
				d.RecordWrites(id, "kid", []string{filepath.Join(app, fmt.Sprint(i))})
			}
		}()
		go func() {
			defer wg.Done()
			for range 50 {
				d.Tree(context.Background(), id)
				d.List(context.Background())
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		d.opMu.Lock()
		defer d.opMu.Unlock()
		if err := d.closeLocked("b", "test", ""); err != nil {
			t.Error(err)
		}
	}()
	wg.Wait()
	d.work.mu.Lock()
	defer d.work.mu.Unlock()
	if len(d.work.writes["a"]) != 50 || d.work.writes["b"] != nil {
		t.Fatalf("writes = a:%d b:%d", len(d.work.writes["a"]), len(d.work.writes["b"]))
	}
}
