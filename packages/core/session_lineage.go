package core

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// ErrSessionNotIndexed reports that no session file has the asked ID, and that
// no unreadable file could be it.
var ErrSessionNotIndexed = errors.New("session lineage: session has no file")

// SessionLineage indexes the session files of every managed store under a root
// by ID and parent link, to answer when a session or any of its descendants was
// last active. It reads headers only, is built for destructive callers, and
// fails closed. The activity of a session file is the later of its modification
// time and the start time in its header, so that a restored file whose dates
// were reset does not look old.
//
// Not safe for concurrent use.
type SessionLineage struct {
	root  string
	files map[string]*lineageFile // by path

	loaded        bool
	byID          map[string][]*lineageFile
	children      map[string][]string
	hasUnreadable bool
	unknown       time.Time
	// dirs records each directory the last Refresh listed, or found absent.
	dirs map[string]lineageDir
	// watch holds the files behind UnknownActivity and the linked ones.
	watch []*lineageFile
}

type lineageDir struct {
	info os.FileInfo // as of just before the listing; nil when absent
	// names is set when the directory had just changed when it was listed: a
	// further change could then leave its modification time as it was.
	names []string
}

// lineageTimeSlack covers the coarsest directory timestamps in use.
const lineageTimeSlack = 2 * time.Second

type lineageFile struct {
	path     string
	info     os.FileInfo // as of the last Refresh that found the file
	id       string      // empty when the header is unreadable
	parent   string
	started  time.Time
	ownStore bool // a regular file in the bucket its header names
	replaced bool // another file took this path
}

func (f *lineageFile) activity(info os.FileInfo) time.Time {
	if f.started.After(info.ModTime()) {
		return f.started
	}
	return info.ModTime()
}

// NewSessionLineage returns an empty index of root. Refresh fills it.
func NewSessionLineage(root string) *SessionLineage {
	return &SessionLineage{root: root, files: make(map[string]*lineageFile)}
}

// Refresh lists the session files again and stats each one, reading the headers
// of new and changed files. Files that disappeared stay indexed, so that
// Activity fails for the sessions that depended on them.
//
// Only the "sessions" and "sessions/agents" directories may be absent. It fails
// on anything else it cannot list or inspect, including a link whose target is
// missing, and when the ID or parent of an indexed session changed.
func (l *SessionLineage) Refresh(ctx context.Context) error {
	l.loaded = false
	if strings.TrimSpace(l.root) == "" {
		return errors.New("session lineage: root is empty")
	}
	l.dirs = make(map[string]lineageDir)
	agentsDir := filepath.Join(l.root, "sessions", "agents")
	agents, err := l.readDir(agentsDir)
	if err != nil {
		return err
	}
	var r lineageRefresh
	if err := l.refreshStore(ctx, l.root, true, &r); err != nil {
		return err
	}
	for _, agent := range agents {
		store := filepath.Join(agentsDir, agent.Name())
		if ok, err := isListedDir(store); err != nil {
			return err
		} else if !ok {
			continue
		}
		if err := l.refreshStore(ctx, store, agent.IsDir(), &r); err != nil {
			return err
		}
	}
	l.byID = make(map[string][]*lineageFile)
	l.children = make(map[string][]string)
	for _, f := range l.files {
		if f.id == "" {
			continue
		}
		l.byID[f.id] = append(l.byID[f.id], f)
		if f.parent != "" {
			l.children[f.parent] = append(l.children[f.parent], f.id)
		}
	}
	l.hasUnreadable, l.unknown, l.watch = len(r.unreadableFiles) > 0, r.unreadable, append(r.linked, r.unreadableFiles...)
	if l.hasUnreadable {
		l.addOrphanActivity()
	}
	l.loaded = true
	return nil
}

type lineageRefresh struct {
	unreadable      time.Time
	unreadableFiles []*lineageFile
	linked          []*lineageFile // session files that are symlinks
}

// addOrphanActivity counts the sessions whose parent has no indexed file, and
// their descendants: an unreadable file may be what links them to any session.
func (l *SessionLineage) addOrphanActivity() {
	var queue []string
	seen := make(map[string]bool)
	add := func(id string) {
		if !seen[id] {
			seen[id] = true
			queue = append(queue, id)
		}
	}
	for parent, children := range l.children {
		if len(l.byID[parent]) == 0 {
			for _, child := range children {
				add(child)
			}
		}
	}
	for i := 0; i < len(queue); i++ {
		for _, f := range l.byID[queue[i]] {
			l.watch = append(l.watch, f)
			if at := f.activity(f.info); at.After(l.unknown) {
				l.unknown = at
			}
		}
		for _, child := range l.children[queue[i]] {
			add(child)
		}
	}
}

// statListed stats path, following links. found is false when there is no
// entry at path; a link to a missing target is an error.
func statListed(path string) (info os.FileInfo, found bool, err error) {
	info, err = os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		if _, lerr := os.Lstat(path); errors.Is(lerr, fs.ErrNotExist) {
			return nil, false, nil
		}
	}
	if err != nil {
		return nil, false, fmt.Errorf("session lineage: %w", err)
	}
	return info, true, nil
}

// isListedDir reports whether a listed entry holds anything: stray files do not.
func isListedDir(path string) (bool, error) {
	info, found, err := statListed(path)
	return found && info.IsDir(), err
}

// readDir lists dir, which may be absent but not something else.
func (l *SessionLineage) readDir(dir string) ([]os.DirEntry, error) {
	info, found, err := statListed(dir)
	if err != nil {
		return nil, err
	}
	if !found {
		l.dirs[dir] = lineageDir{}
		return nil, nil
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("session lineage: %q is not a directory", dir)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("session lineage: %w", err)
	}
	record := lineageDir{info: info}
	if time.Since(info.ModTime()) < lineageTimeSlack {
		record.names = make([]string, len(entries))
		for i, entry := range entries {
			record.names[i] = entry.Name()
		}
	}
	l.dirs[dir] = record
	return entries, nil
}

// refreshStore follows symlinks, unlike session lookup: an extra file can only
// keep data alive. Only a session in a real store can be looked up by ID.
func (l *SessionLineage) refreshStore(ctx context.Context, store string, realStore bool, r *lineageRefresh) error {
	dir := filepath.Join(store, "sessions")
	buckets, err := l.readDir(dir)
	if err != nil {
		return err
	}
	for _, bucket := range buckets {
		if !isSessionBucketName(bucket.Name()) {
			continue
		}
		bucketPath := filepath.Join(dir, bucket.Name())
		if ok, err := isListedDir(bucketPath); err != nil {
			return err
		} else if !ok {
			continue
		}
		entries, err := l.readDir(bucketPath)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if err := contextErr(ctx); err != nil {
				return err
			}
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".jsonl") {
				continue
			}
			path := filepath.Join(bucketPath, entry.Name())
			info, found, err := statListed(path)
			if err != nil {
				return err
			}
			if !found {
				// Deleted since the listing.
				if known := l.files[path]; known != nil && known.id == "" {
					delete(l.files, path)
				}
				continue
			}
			if info.IsDir() {
				continue
			}
			ownBucket := realStore && bucket.Type()&os.ModeSymlink == 0 && entry.Type().IsRegular()
			f, err := l.refreshFile(path, info, store, ownBucket)
			if err != nil {
				return err
			}
			if entry.Type()&os.ModeSymlink != 0 {
				r.linked = append(r.linked, f)
			}
			if f.id == "" {
				r.unreadableFiles = append(r.unreadableFiles, f)
				if info.ModTime().After(r.unreadable) {
					r.unreadable = info.ModTime()
				}
			}
		}
	}
	return nil
}

// refreshFile updates the record of the file at path.
func (l *SessionLineage) refreshFile(path string, info os.FileInfo, store string, ownBucket bool) (*lineageFile, error) {
	known := l.files[path]
	if known != nil && os.SameFile(known.info, info) && known.info.Size() == info.Size() && known.info.ModTime().Equal(info.ModTime()) {
		return known, nil
	}
	next := &lineageFile{path: path, info: info}
	if meta, opened, err := readLineageHeader(path, info); err == nil {
		next.info, next.id, next.parent, next.started = opened, meta.ID, meta.Parent, meta.Started
		next.ownStore = ownBucket && meta.CWD != "" && filepath.Clean(SessionsDir(store, meta.CWD)) == filepath.Clean(filepath.Dir(path))
	}
	if known != nil && known.id != "" {
		if next.id != known.id || next.parent != known.parent {
			return nil, fmt.Errorf("session lineage: header of %q changed", path)
		}
		next.replaced = known.replaced || !os.SameFile(known.info, next.info)
	}
	l.files[path] = next
	return next, nil
}

// readLineageHeader returns the header and the identity of the file it was read
// from. info must describe path, so that special files are never opened.
func readLineageHeader(path string, info os.FileInfo) (SessionMeta, os.FileInfo, error) {
	if !info.Mode().IsRegular() {
		return SessionMeta{}, nil, errors.New("not a regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return SessionMeta{}, nil, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return SessionMeta{}, nil, err
	}
	meta, err := decodeSessionMetaHeader(f)
	return meta, opened, err
}

// Ancestors returns the ID of the session file at path, which may be outside
// the managed stores, followed by the IDs of its ancestors according to the
// parent links of the last Refresh. With an unreadable session file around, it
// fails at an ancestor that has no indexed file: that file may be it.
func (l *SessionLineage) Ancestors(path string) ([]string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("session lineage: %w", err)
	}
	meta, _, err := readLineageHeader(path, info)
	if err != nil {
		return nil, fmt.Errorf("session lineage: %w", err)
	}
	var ids []string
	seen := make(map[string]bool)
	add := func(id string) {
		if id != "" && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	add(meta.ID)
	add(meta.Parent)
	for i := 0; i < len(ids); i++ {
		files := l.byID[ids[i]]
		if i > 0 && len(files) == 0 && l.hasUnreadable {
			return nil, errors.New("session lineage: an ancestor cannot be verified")
		}
		for _, f := range files {
			add(f.parent)
		}
	}
	return ids, nil
}

// Unchanged reports whether no session file, bucket or store was created,
// removed or renamed since the last Refresh, and that none of the files behind
// UnknownActivity or linked from a bucket changed. It is much cheaper than
// Refresh: it stats the listed directories, listing again only those that had
// just changed, and those files. It says nothing about writes to other files;
// Activity stats the ones of a family.
func (l *SessionLineage) Unchanged() bool {
	if !l.loaded {
		return false
	}
	for _, f := range l.watch {
		info, _, err := statListed(f.path)
		if err != nil || info == nil || !os.SameFile(f.info, info) || info.Size() != f.info.Size() || !info.ModTime().Equal(f.info.ModTime()) {
			return false
		}
	}
	for dir, was := range l.dirs {
		now, found, err := statListed(dir)
		if err != nil || found != (was.info != nil) {
			return false
		}
		if !found {
			continue
		}
		if !os.SameFile(was.info, now) || !was.info.ModTime().Equal(now.ModTime()) {
			return false
		}
		if was.names != nil {
			entries, err := os.ReadDir(dir)
			if err != nil || !slices.EqualFunc(was.names, entries, func(name string, entry os.DirEntry) bool { return name == entry.Name() }) {
				return false
			}
		}
	}
	return true
}

// UnknownActivity is the newest activity, as of the last Refresh, that cannot
// be attributed to a lineage and so may belong to any session: that of the
// unreadable session files and, when there is one, of the sessions whose parent
// has no indexed file and of their descendants. It is zero otherwise.
func (l *SessionLineage) UnknownActivity() time.Time { return l.unknown }

// Activity returns the newest activity of the session id and all its
// descendants: forks and hidden branches, at any depth. Each of these files is
// inspected again. verify also reads their headers again.
//
// It fails when the last Refresh failed, when id has no session file in its own
// store, on a duplicate ID or a cycle among the session and its descendants,
// and when one of their files cannot be inspected or was replaced.
func (l *SessionLineage) Activity(id string, verify bool) (time.Time, error) {
	if !l.loaded {
		return time.Time{}, errors.New("session lineage: not loaded")
	}
	if len(l.byID[id]) == 0 && !l.hasUnreadable {
		return time.Time{}, ErrSessionNotIndexed
	}
	if files := l.byID[id]; len(files) != 1 || !files[0].ownStore {
		return time.Time{}, errors.New("session lineage: session is missing or ambiguous")
	}
	var latest time.Time
	seen := map[string]bool{id: true}
	for queue := []string{id}; len(queue) > 0; queue = queue[1:] {
		files := l.byID[queue[0]]
		if len(files) != 1 {
			return time.Time{}, errors.New("session lineage: duplicate session ID among descendants")
		}
		f := files[0]
		info, err := os.Stat(f.path)
		if err != nil {
			return time.Time{}, fmt.Errorf("session lineage: %w", err)
		}
		if f.replaced || !info.Mode().IsRegular() || !os.SameFile(f.info, info) {
			return time.Time{}, errors.New("session lineage: session file replaced")
		}
		at := f.activity(info)
		if verify {
			meta, opened, err := readLineageHeader(f.path, info)
			if err != nil || !os.SameFile(f.info, opened) || meta.ID != f.id || meta.Parent != f.parent {
				return time.Time{}, errors.New("session lineage: session header changed")
			}
			if meta.Started.After(at) {
				at = meta.Started
			}
		}
		if at.After(latest) {
			latest = at
		}
		for _, child := range l.children[f.id] {
			if seen[child] {
				return time.Time{}, errors.New("session lineage: cycle or duplicate session ID")
			}
			seen[child] = true
			queue = append(queue, child)
		}
	}
	return latest, nil
}
