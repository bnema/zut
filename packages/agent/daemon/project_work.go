package daemon

import (
	"cmp"
	"context"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bnema/zut/packages/agent/session"
)

// Which project, branches and files each session works on.
//
// Tree runs before every model call, and a stalled mount can block a file read
// for ever. Each path is therefore read in its own goroutine, one read at a
// time, and callers use the last known result when they stop waiting.

const (
	// writeRetention is how long a written file is remembered.
	writeRetention = 2 * time.Hour
	// maxWritesPerSession bounds the files remembered for one session and its
	// sub-agents together; the oldest are dropped first.
	maxWritesPerSession = 1000
	// treeWaitLimit is how long one Tree call waits for file access.
	treeWaitLimit = 200 * time.Millisecond
	// maxCachedPaths bounds the remembered paths, reads in flight included.
	maxCachedPaths = 1024
	// pathRetention is how long an unused path is remembered.
	pathRetention = 10 * time.Minute
)

// projectWork is the in-memory record of writes and of the paths read. No file
// is accessed under its mutex, which may be taken while holding d.mu, not the
// reverse.
type projectWork struct {
	// reader is set by New.
	reader gitReader

	mu     sync.Mutex
	writes map[session.ID]map[writeKey]writeRecord
	paths  map[pathQuery]*pathState
	seq    uint64 // counts writes
}

type pathQuery struct {
	path   string
	search bool // walk up from a working directory
}

type pathState struct {
	last  gitMetadata // latest successful read
	known bool        // whether there was one
	// asOf is the write count when that read started: it says nothing about
	// later writes.
	asOf    uint64
	used    time.Time
	pending chan struct{} // closed when the read in flight ends; nil when idle
	since   time.Time     // start of that read
}

type writeKey struct {
	child    string // sub-agent ID; empty for the session itself
	worktree string // worktree root
	path     string // slash-separated, relative to worktree
}

type writeRecord struct {
	common        string // common Git directory, the project identity
	project, name string
	at            time.Time
	seq           uint64 // orders writes made at the same time
}

// resolvePath resolves symlinks in the longest existing part of a written
// file's path, so a deleted or renamed file still matches other spellings.
func resolvePath(path string) string {
	path = filepath.Clean(path)
	rest := ""
	for {
		if resolved, err := filepath.EvalSymlinks(path); err == nil {
			return filepath.Join(resolved, rest)
		}
		parent := filepath.Dir(path)
		if parent == path {
			return filepath.Join(path, rest)
		}
		rest = filepath.Join(filepath.Base(path), rest)
		path = parent
	}
}

// startRead refreshes what is known about q, unless a read of it is already in
// flight. It returns nil when too many reads are stuck to start another.
func (w *projectWork) startRead(q pathQuery) *pathState {
	now := time.Now()
	w.mu.Lock()
	defer w.mu.Unlock()
	p := w.paths[q]
	if p == nil {
		if len(w.paths) >= maxCachedPaths && !w.evictLocked() {
			return nil
		}
		if w.paths == nil {
			w.paths = map[pathQuery]*pathState{}
		}
		p = &pathState{}
		w.paths[q] = p
	}
	p.used = now
	if p.pending != nil {
		return p
	}
	done, asOf := make(chan struct{}), w.seq
	p.pending, p.since = done, now
	// Not tracked by the daemon: a read the system keeps stuck must not block
	// shutdown.
	go func() {
		m, err := w.reader.ReadGit(q.path, q.search)
		w.mu.Lock()
		defer w.mu.Unlock()
		if err == nil {
			p.last, p.known, p.asOf = m, true, asOf
		}
		p.pending = nil
		close(done)
	}()
	return p
}

// evictLocked drops the least recently used path without a read in flight.
func (w *projectWork) evictLocked() bool {
	var oldest pathQuery
	var found *pathState
	for q, p := range w.paths {
		if p.pending == nil && (found == nil || p.used.Before(found.used)) {
			oldest, found = q, p
		}
	}
	delete(w.paths, oldest)
	return found != nil
}

// prune forgets the paths no longer asked for.
func (w *projectWork) prune() {
	now := time.Now()
	w.mu.Lock()
	defer w.mu.Unlock()
	for q, p := range w.paths {
		if p.pending == nil && now.Sub(p.used) >= pathRetention {
			delete(w.paths, q)
		}
	}
}

// wait blocks until the read of p in flight ends or ctx does. A read older
// than the limit is stuck and not waited for.
func (w *projectWork) wait(ctx context.Context, p *pathState) {
	if p == nil {
		return
	}
	w.mu.Lock()
	done, since := p.pending, p.since
	w.mu.Unlock()
	waitRead(ctx, done, since)
}

// waitRead blocks until a read in flight since since ends or ctx does.
func waitRead(ctx context.Context, done <-chan struct{}, since time.Time) {
	if done == nil || time.Since(since) >= treeWaitLimit {
		return
	}
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// result returns the latest successful read of p, if any.
func (w *projectWork) result(p *pathState) (m gitMetadata, asOf uint64, known bool) {
	if p == nil {
		return gitMetadata{}, 0, false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return p.last, p.asOf, p.known
}

type locatedFile struct {
	key    writeKey
	record writeRecord
}

// locateWrites resolves absolute paths to files of a worktree; paths outside
// any repository or inside Git metadata are left out.
func locateWrites(reader gitReader, child string, paths []string) []locatedFile {
	dirs := map[string]gitMetadata{}
	var out []locatedFile
	for _, path := range paths {
		if !filepath.IsAbs(path) {
			continue
		}
		path = resolvePath(path)
		dir := filepath.Dir(path)
		m, seen := dirs[dir]
		if !seen {
			var err error
			if m, err = reader.ReadGit(dir, true); err != nil {
				m = gitMetadata{}
			}
			dirs[dir] = m
		}
		if !m.worktree {
			continue
		}
		rel, err := filepath.Rel(m.root, path)
		if err != nil {
			continue
		}
		rel = filepath.ToSlash(rel)
		if rel == ".git" || strings.HasPrefix(rel, ".git/") {
			continue
		}
		out = append(out, locatedFile{
			key:    writeKey{child: child, worktree: m.root, path: rel},
			record: writeRecord{common: m.common, project: m.project, name: m.name},
		})
	}
	return out
}

// RecordWrites implements session.Directory. It only reads file metadata and
// never calls into a session.
func (d *Daemon) RecordWrites(from session.ID, child string, paths []string) {
	src := d.lookup(from)
	if src == nil {
		return
	}
	if len(paths) > maxWritesPerSession {
		paths = paths[len(paths)-maxWritesPerSession:]
	}
	files := locateWrites(d.work.reader, child, paths)
	if len(files) == 0 {
		return
	}
	now := d.now()
	// d.mu keeps the session registered until its writes are stored, so none
	// outlive it.
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.reg[from] != src {
		return
	}
	d.work.mu.Lock()
	defer d.work.mu.Unlock()
	if d.work.writes == nil {
		d.work.writes = map[session.ID]map[writeKey]writeRecord{}
	}
	writes := d.work.writes[from]
	if writes == nil {
		writes = map[writeKey]writeRecord{}
		d.work.writes[from] = writes
	}
	for _, f := range files {
		d.work.seq++
		f.record.at, f.record.seq = now, d.work.seq
		writes[f.key] = f.record
	}
	if excess := len(writes) - maxWritesPerSession; excess > 0 {
		keys := make([]writeKey, 0, len(writes))
		for key := range writes {
			keys = append(keys, key)
		}
		slices.SortFunc(keys, func(a, b writeKey) int {
			return cmp.Or(writes[a].at.Compare(writes[b].at), cmp.Compare(writes[a].seq, writes[b].seq))
		})
		for _, key := range keys[:excess] {
			delete(writes, key)
		}
	}
}

// dropWorkLocked forgets the writes of a session leaving the registry. d.mu
// must be held.
func (d *Daemon) dropWorkLocked(id session.ID) {
	d.work.mu.Lock()
	defer d.work.mu.Unlock()
	delete(d.work.writes, id)
}

// recentWrites drops expired writes and returns a copy of the others.
func (d *Daemon) recentWrites() map[session.ID]map[writeKey]writeRecord {
	now := d.now()
	d.work.mu.Lock()
	defer d.work.mu.Unlock()
	out := make(map[session.ID]map[writeKey]writeRecord, len(d.work.writes))
	for id, writes := range d.work.writes {
		kept := make(map[writeKey]writeRecord, len(writes))
		for key, w := range writes {
			if now.Sub(w.at) >= writeRetention {
				delete(writes, key)
				continue
			}
			kept[key] = w
		}
		out[id] = kept
	}
	return out
}

// forgetWrite drops a write whose worktree is gone, unless it was made again
// since it was read.
func (d *Daemon) forgetWrite(id session.ID, key writeKey, seq uint64) {
	d.work.mu.Lock()
	defer d.work.mu.Unlock()
	if d.work.writes[id][key].seq == seq {
		delete(d.work.writes[id], key)
	}
}

// sessionInfos returns Info for every open session, ordered by ID, and starts
// reading each working directory.
func (d *Daemon) sessionInfos() ([]session.Info, map[string]*pathState) {
	es := d.entries()
	out := make([]session.Info, 0, len(es))
	cwds := map[string]*pathState{}
	for _, e := range es {
		info := e.h.Info()
		if _, seen := cwds[info.CWD]; !seen && filepath.IsAbs(info.CWD) {
			cwds[info.CWD] = d.work.startRead(pathQuery{path: info.CWD, search: true})
		}
		out = append(out, info)
	}
	slices.SortFunc(out, func(a, b session.Info) int { return cmp.Compare(a.ID, b.ID) })
	return out, cwds
}

// fillRepoRoots sets RepoRoot from the last known metadata of each working
// directory; it stays empty outside a repository.
func (d *Daemon) fillRepoRoots(infos []session.Info, cwds map[string]*pathState) {
	for i := range infos {
		if m, _, _ := d.work.result(cwds[infos[i].CWD]); m.worktree {
			infos[i].RepoRoot = m.project
		}
	}
}

// agentFiles is what one agent wrote in one project.
type agentFiles struct {
	branches, paths map[string]bool
}

// projectFiles is what one session wrote in one project, by child ID.
type projectFiles struct {
	root, name string
	agents     map[string]*agentFiles
}

// files groups the writes of one session by project, forgetting those whose
// worktree is gone or now belongs to another project. What could not be read
// keeps the project recorded with it.
func (d *Daemon) files(id session.ID, writes map[writeKey]writeRecord, roots map[string]*pathState) map[string]*projectFiles {
	out := map[string]*projectFiles{}
	for key, write := range writes {
		m, asOf, known := d.work.result(roots[key.worktree])
		same := m.worktree && m.common == write.common
		if known && !same && write.seq <= asOf {
			d.forgetWrite(id, key, write.seq)
			continue
		}
		project := out[write.common]
		if project == nil {
			project = &projectFiles{root: write.project, name: write.name, agents: map[string]*agentFiles{}}
			out[write.common] = project
		}
		files := project.agents[key.child]
		if files == nil {
			files = &agentFiles{branches: map[string]bool{}, paths: map[string]bool{}}
			project.agents[key.child] = files
		}
		if same && m.branch != "" {
			files.branches[m.branch] = true
		}
		files.paths[key.path] = true
	}
	return out
}

// work describes files, reporting as conflicts those also in viewed.
func (f *agentFiles) work(viewed map[string]bool) session.ProjectWork {
	var out session.ProjectWork
	for branch := range f.branches {
		out.Branches = append(out.Branches, branch)
	}
	for path := range f.paths {
		if viewed[path] {
			out.Conflicts = append(out.Conflicts, path)
		}
	}
	slices.Sort(out.Branches)
	slices.Sort(out.Conflicts)
	return out
}

// Tree groups all open sessions by project: each one appears under the project
// of its working directory and under every project it or its sub-agents wrote
// to. It waits for file access until ctx ends or treeWaitLimit passes, then
// uses what was last known; no session is left out.
func (d *Daemon) Tree(ctx context.Context, viewer session.ID) session.Tree {
	ctx, cancel := context.WithTimeout(ctx, treeWaitLimit)
	defer cancel()
	writes := d.recentWrites()
	infos, cwds := d.sessionInfos()
	roots := map[string]*pathState{}
	for _, byKey := range writes {
		for key := range byKey {
			if _, seen := roots[key.worktree]; !seen {
				roots[key.worktree] = d.work.startRead(pathQuery{path: key.worktree})
			}
		}
	}
	// Only now: the paths just asked for keep what was last read, however long
	// ago that was.
	d.work.prune()
	for _, reads := range []map[string]*pathState{cwds, roots} {
		for _, p := range reads {
			d.work.wait(ctx, p)
		}
	}
	d.fillRepoRoots(infos, cwds)

	files := make(map[session.ID]map[string]*projectFiles, len(infos))
	for _, info := range infos {
		id := session.ID(info.ID)
		files[id] = d.files(id, writes[id], roots)
	}
	// The viewer's own files, per project.
	viewed := map[string]map[string]bool{}
	for common, project := range files[viewer] {
		viewed[common] = map[string]bool{}
		for _, agent := range project.agents {
			for path := range agent.paths {
				viewed[common][path] = true
			}
		}
	}

	nodes := map[string]*session.WorkspaceNode{} // by common directory or cwd
	add := func(key, root, name string, node session.SessionNode) {
		if nodes[key] == nil {
			nodes[key] = &session.WorkspaceNode{RepoRoot: root, Name: name}
		}
		nodes[key].Sessions = append(nodes[key].Sessions, node)
	}
	for _, info := range infos {
		id := session.ID(info.ID)
		at, _, known := d.work.result(cwds[info.CWD])
		var cwdWork session.ProjectWork
		if at.branch != "" {
			cwdWork.Branches = []string{at.branch}
		}
		for common, project := range files[id] {
			var shared map[string]bool
			if id != viewer {
				shared = viewed[common]
			}
			node := session.SessionNode{Info: info, Residents: info.Residents}
			if at.worktree && at.common == common {
				node.Work = cwdWork
			}
			for child, agent := range project.agents {
				if child == "" {
					node.Work = agent.work(shared)
					continue
				}
				if node.ResidentWork == nil {
					node.ResidentWork = map[string]session.ProjectWork{}
				}
				node.ResidentWork[child] = agent.work(shared)
			}
			add(common, project.root, project.name, node)
		}
		node := session.SessionNode{Info: info, Residents: info.Residents, Work: cwdWork}
		switch {
		case at.worktree:
			if files[id][at.common] == nil {
				add(at.common, at.project, at.name, node)
			}
		// A directory never read may hold a project, so it is listed even
		// with writes elsewhere.
		case len(files[id]) > 0 && (known || !filepath.IsAbs(info.CWD)):
		case info.CWD == "":
			add("", "", "", node)
		default:
			dir := at.dir
			if !known {
				dir = filepath.Clean(info.CWD)
			}
			add(dir, dir, filepath.Base(dir), node)
		}
	}

	keys := make([]string, 0, len(nodes))
	for key := range nodes {
		keys = append(keys, key)
	}
	slices.SortFunc(keys, func(a, b string) int {
		return cmp.Or(cmp.Compare(nodes[a].RepoRoot, nodes[b].RepoRoot), cmp.Compare(a, b))
	})
	tree := session.Tree{Workspaces: make([]session.WorkspaceNode, 0, len(keys))}
	for _, key := range keys {
		tree.Workspaces = append(tree.Workspaces, *nodes[key])
	}
	return tree
}
