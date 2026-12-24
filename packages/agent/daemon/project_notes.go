package daemon

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/agent/tools"
)

// Project notes: short messages a session leaves for the others of a project,
// kept in one file per project. The daemon is their only writer.

const (
	// maxNoteRunes bounds the text of one note.
	maxNoteRunes = 500
	// maxNoteTitleRunes bounds the title saved with a note, so that a full
	// project always fits in its file.
	maxNoteTitleRunes = 200
	// maxNotesPerProject bounds the notes of a project; the oldest are dropped.
	maxNotesPerProject = 200
	// noteRetention is how long a note is kept.
	noteRetention = 7 * 24 * time.Hour
	// maxNotesPerSession bounds the notes of a session until the user types in it.
	maxNotesPerSession = 10
	// maxNotesFileBytes bounds one notes file, well above what the bounds
	// above let the daemon write.
	maxNotesFileBytes = 4 << 20
)

// ErrNoRepository reports a directory outside any repository, which has no
// project notes.
var ErrNoRepository = errors.New("not in a repository")

var (
	errNoteEmpty    = errors.New("the note is empty")
	errNoteTooLong  = fmt.Errorf("the note is longer than %d characters", maxNoteRunes)
	errNoteSideChat = errors.New("a side chat cannot write project notes")
	errNotesDamaged = errors.New("damaged notes file")
	errCwdUnread    = errors.New("the project of the working directory could not be read yet; try again")
)

// notesFile is the stored form of the notes of one project.
type notesFile struct {
	Name     string                `json:"name"`
	RepoRoot string                `json:"repo_root"`
	Notes    []session.ProjectNote `json:"notes"`
}

// noteStore keeps the loaded notes. No file is accessed under mu, and its
// mutexes are never taken under d.mu or work.mu.
type noteStore struct {
	// reader is set by New.
	reader notesReader

	mu   sync.Mutex // guards logs
	logs map[string]*noteLog
}

// notesReader reads a notes file. A read may block for as long as the file
// system does.
type notesReader interface {
	ReadNotes(path string) (notesFile, error)
}

// diskNotes is the notesReader of the local file system.
type diskNotes struct{}

func (diskNotes) ReadNotes(path string) (notesFile, error) { return readNotesFile(path) }

// noteLog is the notes of one project.
type noteLog struct {
	write sync.Mutex // serialises writes
	// notes is nil until loaded; the slice it points to is never modified, so
	// readers do not wait for a write.
	notes atomic.Pointer[[]session.ProjectNote]

	mu      sync.Mutex    // guards the load in flight
	pending chan struct{} // closed when it ends; nil when idle
	since   time.Time     // its start
	err     error         // why the latest load failed
}

// noteBudgetKey is the entry of a session's notes among the message budgets:
// no session has an empty ID, so it is no pair of sessions.
func noteBudgetKey(id session.ID) sessionPair { return sessionPair{high: id} }

// noteProject is a project a session works on.
type noteProject struct{ common, root, name string }

func (p noteProject) key() string {
	sum := sha256.Sum256([]byte(p.common))
	return hex.EncodeToString(sum[:])
}

func notesDir(home string) string { return filepath.Join(stateDir(home), "notes") }

func notesPath(home, key string) string { return filepath.Join(notesDir(home), key+".json") }

// noteProjects returns the project of the working directory, nil outside a
// repository, and those the session or its sub-agents wrote to, sorted. known
// is false when the working directory could not be read yet. It waits for file
// access no longer than Tree does.
func (d *Daemon) noteProjects(ctx context.Context, id session.ID, cwd string) (at *noteProject, written []noteProject, known bool) {
	known = true
	if filepath.IsAbs(cwd) {
		ctx, cancel := context.WithTimeout(ctx, treeWaitLimit)
		defer cancel()
		p := d.work.startRead(pathQuery{path: cwd, search: true})
		d.work.wait(ctx, p)
		var m gitMetadata
		if m, _, known = d.work.result(p); m.worktree {
			at = &noteProject{common: m.common, root: m.project, name: m.name}
		}
	}
	now := d.now()
	seen := map[string]bool{}
	d.work.mu.Lock()
	for _, w := range d.work.writes[id] {
		if now.Sub(w.at) < writeRetention && !seen[w.common] {
			seen[w.common] = true
			written = append(written, noteProject{common: w.common, root: w.project, name: w.name})
		}
	}
	d.work.mu.Unlock()
	slices.SortFunc(written, func(a, b noteProject) int {
		return cmp.Or(cmp.Compare(a.name, b.name), cmp.Compare(a.root, b.root), cmp.Compare(a.common, b.common))
	})
	return at, written, known
}

// allProjects joins the working directory's project with the written ones.
func allProjects(at *noteProject, written []noteProject) []noteProject {
	if at == nil {
		return written
	}
	out := []noteProject{*at}
	for _, p := range written {
		if p.common != at.common {
			out = append(out, p)
		}
	}
	return out
}

// chooseProject picks the project named by the session, by name then by root
// path, or without a name the obvious one.
func chooseProject(wanted string, at *noteProject, written []noteProject, known bool) (noteProject, error) {
	all := allProjects(at, written)
	switch {
	case wanted != "":
		var named []noteProject
		for _, p := range all {
			if p.name == wanted {
				named = append(named, p)
			}
		}
		if len(named) == 1 {
			return named[0], nil
		}
		if len(named) == 0 {
			for _, p := range all {
				if p.root == filepath.Clean(wanted) {
					return p, nil
				}
			}
		}
	case at != nil:
		return *at, nil
	// An unread working directory may be a project of its own.
	case known && len(written) == 1:
		return written[0], nil
	}
	// A list of choices could leave out the unread working directory's project.
	if !known {
		return noteProject{}, errCwdUnread
	}
	names := map[string]int{}
	for _, p := range all {
		names[p.name]++
	}
	choices := &session.NoteProjectError{}
	for _, p := range all {
		if names[p.name] > 1 {
			choices.Projects = append(choices.Projects, p.root)
		} else {
			choices.Projects = append(choices.Projects, p.name)
		}
	}
	slices.Sort(choices.Projects)
	return noteProject{}, choices
}

// noteText puts a note on one line without control or format characters.
func noteText(text string) (string, error) {
	text = strings.ReplaceAll(strings.ToValidUTF8(text, "\uFFFD"), "\r\n", " ")
	text = strings.TrimSpace(tools.SanitizeSessionText(text))
	switch {
	case text == "":
		return "", errNoteEmpty
	case utf8.RuneCountInString(text) > maxNoteRunes:
		return "", errNoteTooLong
	}
	return text, nil
}

// AddNote implements session.Directory.
func (d *Daemon) AddNote(ctx context.Context, from session.ID, project, text string) (string, error) {
	src := d.lookup(from)
	if src == nil {
		return "", fmt.Errorf("sender %s: %w", from, ErrUnknownSession)
	}
	info := src.h.Info()
	if info.SideChat {
		return "", errNoteSideChat
	}
	text, err := noteText(text)
	if err != nil {
		return "", err
	}
	at, written, known := d.noteProjects(ctx, from, info.CWD)
	if err := ctx.Err(); err != nil {
		return "", err
	}
	chosen, err := chooseProject(project, at, written, known)
	if err != nil {
		return "", err
	}
	// Count first, so concurrent notes cannot exceed the budget, and give the
	// place back if the note is not written.
	d.mu.Lock()
	if d.reg[from] != src {
		d.mu.Unlock()
		return "", fmt.Errorf("sender %s: %w", from, ErrUnknownSession)
	}
	budget := d.budgetLocked(noteBudgetKey(from), info.LastUserInputAt)
	if budget.used >= maxNotesPerSession {
		d.mu.Unlock()
		return "", session.ErrNoteBudget
	}
	budget.used++
	d.budgets[noteBudgetKey(from)] = budget
	d.mu.Unlock()
	title := []rune(strings.ToValidUTF8(info.Title, "\uFFFD"))
	// Without the monotonic reading, which stops during a suspend, the note
	// expires by wall time.
	note := session.ProjectNote{At: d.now().Round(0), SessionID: from, Title: string(title[:min(len(title), maxNoteTitleRunes)]), Text: text}
	if err := d.writeNote(ctx, chosen, note); err != nil {
		d.mu.Lock()
		defer d.mu.Unlock()
		if b, ok := d.budgets[noteBudgetKey(from)]; ok && b.userInput.Equal(budget.userInput) {
			b.used--
			d.budgets[noteBudgetKey(from)] = b
		}
		return "", fmt.Errorf("keep the note: %w", err)
	}
	return chosen.name, nil
}

// Notes implements session.Directory. A project's file is read once. It waits
// for the disk no longer than Tree does; what is not loaded by then comes with
// a later call.
func (d *Daemon) Notes(ctx context.Context, viewer session.ID) []session.ProjectNotes {
	src := d.lookup(viewer)
	if src == nil || d.opts.Home == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, treeWaitLimit)
	defer cancel()
	at, written, _ := d.noteProjects(ctx, viewer, src.h.Info().CWD)
	now := d.now()
	var out []session.ProjectNotes
	for _, p := range allProjects(at, written) {
		key := p.key()
		l := d.notes.log(key)
		done, since := d.startLoad(l, key)
		waitRead(ctx, done, since)
		if loaded := l.notes.Load(); loaded != nil {
			if notes := freshNotes(*loaded, now); len(notes) > 0 {
				out = append(out, session.ProjectNotes{Key: key, Name: p.name, RepoRoot: p.root, Notes: notes})
			}
		}
	}
	sortProjectNotes(out)
	return out
}

func sortProjectNotes(projects []session.ProjectNotes) {
	slices.SortFunc(projects, func(a, b session.ProjectNotes) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.RepoRoot, b.RepoRoot), cmp.Compare(a.Key, b.Key))
	})
}

// freshNotes returns a copy of the notes that have not expired.
func freshNotes(notes []session.ProjectNote, now time.Time) []session.ProjectNote {
	var out []session.ProjectNote
	for _, n := range notes {
		if now.Sub(n.At) < noteRetention {
			out = append(out, n)
		}
	}
	return out
}

func (s *noteStore) log(key string) *noteLog {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.logs == nil {
		s.logs = map[string]*noteLog{}
	}
	l := s.logs[key]
	if l == nil {
		l = &noteLog{}
		s.logs[key] = l
	}
	return l
}

// startLoad reads the notes of a project in the background, unless they are
// loaded or a read is already in flight. It returns that read, or nil.
func (d *Daemon) startLoad(l *noteLog, key string) (done chan struct{}, since time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.notes.Load() != nil || l.pending != nil {
		return l.pending, l.since
	}
	done = make(chan struct{})
	l.pending, l.since = done, time.Now()
	// Not tracked by the daemon, like a read of Git metadata.
	go func() {
		notes, err := d.readNotes(key)
		l.mu.Lock()
		defer l.mu.Unlock()
		switch {
		case err == nil:
			l.notes.Store(&notes)
		case l.err == nil: // once, not before every model call
			d.log.Warn("load project notes", "project", key, "err", err)
		}
		l.err, l.pending = err, nil
		close(done)
	}()
	return done, l.since
}

// readNotes reads the notes of a project. A damaged file is moved aside, so
// that nothing overwrites it; one that cannot be read is left alone.
func (d *Daemon) readNotes(key string) ([]session.ProjectNote, error) {
	path := notesPath(d.opts.Home, key)
	file, err := d.notes.reader.ReadNotes(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil, nil
	case errors.Is(err, errNotesDamaged):
		aside, moveErr := moveAside(path)
		if moveErr != nil {
			return nil, fmt.Errorf("move aside damaged notes: %w", moveErr)
		}
		// The error does not quote the file's content.
		d.log.Warn("damaged project notes moved aside", "file", aside, "err", err)
		return nil, nil
	}
	return file.Notes, err
}

func moveAside(path string) (string, error) {
	// Reserve a name no earlier damaged file holds.
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".damaged-*")
	if err != nil {
		return "", err
	}
	aside := f.Name()
	if err := errors.Join(f.Close(), os.Remove(aside), os.Rename(path, aside)); err != nil {
		return "", err
	}
	return aside, nil
}

func readNotesFile(path string) (notesFile, error) {
	info, err := os.Stat(path)
	if err != nil {
		return notesFile{}, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxNotesFileBytes {
		return notesFile{}, errNotesDamaged
	}
	f, err := os.Open(path)
	if err != nil {
		return notesFile{}, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxNotesFileBytes))
	if err != nil {
		return notesFile{}, err
	}
	var out notesFile
	// The decoding error would quote the content.
	if json.Unmarshal(data, &out) != nil {
		return notesFile{}, errNotesDamaged
	}
	return out, nil
}

// writeNote gives note its ID and stores it. It waits for the project's notes
// to be loaded as long as ctx allows. Memory changes only once the file is
// written.
func (d *Daemon) writeNote(ctx context.Context, p noteProject, note session.ProjectNote) error {
	if d.opts.Home == "" {
		return errors.New("the daemon has no home directory")
	}
	key := p.key()
	l := d.notes.log(key)
	if done, _ := d.startLoad(l, key); done != nil {
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	l.write.Lock()
	defer l.write.Unlock()
	l.mu.Lock()
	loaded, err := l.notes.Load(), l.err
	l.mu.Unlock()
	if loaded == nil {
		return err
	}
	old := *loaded
	// The newest note stays until a later one replaces it, even expired, so
	// IDs keep growing when the clock goes back. Their fixed width orders them
	// as strings.
	var last uint64
	if len(old) > 0 {
		last, _ = strconv.ParseUint(old[len(old)-1].ID, 16, 64)
	}
	note.ID = fmt.Sprintf("%016x", max(uint64(max(note.At.UnixNano(), 0)), last+1))
	notes := append(freshNotes(old, note.At), note)
	notes = notes[max(len(notes)-maxNotesPerProject, 0):]
	data, err := json.Marshal(notesFile{Name: p.name, RepoRoot: p.root, Notes: notes})
	if err != nil {
		return err
	}
	if err := writeFileAtomic(notesPath(d.opts.Home, key), data); err != nil {
		return err
	}
	l.notes.Store(&notes)
	return nil
}

// noteKeys lists the projects with a notes file under home.
func noteKeys(home string) ([]string, error) {
	entries, err := os.ReadDir(notesDir(home))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var keys []string
	for _, e := range entries {
		if key, ok := strings.CutSuffix(e.Name(), ".json"); ok && !strings.HasPrefix(key, ".") {
			keys = append(keys, key)
		}
	}
	return keys, nil
}

// removeExpiredNotes deletes the files holding only expired notes. Damaged
// files are left for the next load to move aside.
func removeExpiredNotes(home string, now time.Time, log *slog.Logger) {
	keys, err := noteKeys(home)
	if err != nil {
		log.Warn("list project notes", "err", err)
	}
	for _, key := range keys {
		path := notesPath(home, key)
		file, err := readNotesFile(path)
		if err != nil || len(freshNotes(file.Notes, now)) > 0 {
			continue
		}
		if err := os.Remove(path); err != nil {
			log.Warn("remove expired project notes", "err", err)
		}
	}
}

// ReadProjectNotes returns the unexpired notes stored under home for the
// project of dir, or for every project when dir is empty. A dir outside any
// repository gives ErrNoRepository. It needs no running daemon and changes
// nothing. Damaged files are reported in the error, beside the notes of the
// others.
func ReadProjectNotes(home, dir string) ([]session.ProjectNotes, error) {
	var keys []string
	if dir == "" {
		var err error
		if keys, err = noteKeys(home); err != nil {
			return nil, fmt.Errorf("list project notes: %w", err)
		}
	} else {
		abs, err := filepath.Abs(dir)
		if err != nil {
			return nil, err
		}
		m, err := diskGit{}.ReadGit(abs, true)
		if err != nil {
			return nil, fmt.Errorf("read the repository of %s: %w", dir, err)
		}
		if !m.worktree {
			return nil, fmt.Errorf("%s: %w", dir, ErrNoRepository)
		}
		keys = []string{noteProject{common: m.common}.key()}
	}
	now := time.Now()
	var out []session.ProjectNotes
	var failed []error
	for _, key := range keys {
		path := notesPath(home, key)
		file, err := readNotesFile(path)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				failed = append(failed, fmt.Errorf("%s: %w", path, err))
			}
			continue
		}
		if notes := freshNotes(file.Notes, now); len(notes) > 0 {
			out = append(out, session.ProjectNotes{Key: key, Name: file.Name, RepoRoot: file.RepoRoot, Notes: notes})
		}
	}
	sortProjectNotes(out)
	return out, errors.Join(failed...)
}
