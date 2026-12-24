package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/mock"

	"github.com/bnema/zut/packages/agent/session"
)

type noteClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *noteClock) read() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *noteClock) advance(by time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(by)
}

// notesDaemon is a bareDaemon keeping its notes under home, with its own clock
// starting now.
func notesDaemon(t *testing.T, home string, cwds ...string) (*Daemon, []*testSession, *noteClock) {
	t.Helper()
	d, sessions := bareDaemon(t, cwds...)
	clock := &noteClock{now: time.Now()}
	d.opts.Home, d.opts.Clock = home, clock.read
	return d, sessions, clock
}

func addNote(t *testing.T, d *Daemon, from session.ID, project, text string) string {
	t.Helper()
	name, err := d.AddNote(context.Background(), from, project, text)
	if err != nil {
		t.Fatalf("add note: %v", err)
	}
	return name
}

func noteTexts(projects []session.ProjectNotes) map[string][]string {
	out := map[string][]string{}
	for _, p := range projects {
		for _, n := range p.Notes {
			out[p.RepoRoot] = append(out[p.RepoRoot], n.Text)
		}
	}
	return out
}

func newestInput(s *testSession, at time.Time) {
	s.set(func(i *session.Info) { i.LastUserInputAt = at })
}

func TestProjectNotesSharedAcrossWorktreesAndRestarts(t *testing.T) {
	base, home := testDir(t), t.TempDir()
	app, wt := filepath.Join(base, "app"), filepath.Join(base, "wt")
	testRepo(t, app, "main")
	testLinked(t, filepath.Join(app, ".git"), wt, "feat", false)
	ctx := context.Background()
	d, sessions, clock := notesDaemon(t, home, app, filepath.Join(wt, "sub"))
	sessions[0].set(func(i *session.Info) { i.Title = "Cold\xff start" })
	if name := addNote(t, d, "a", "", "  first\r\nline\u202e\x07here\u2028end \n"); name != "app" {
		t.Fatalf("name = %q", name)
	}
	clock.advance(time.Minute)
	addNote(t, d, "b", "app", "second")

	got := d.Notes(ctx, "b")
	if len(got) != 1 || got[0].Name != "app" || got[0].RepoRoot != app || got[0].Key == "" || len(got[0].Notes) != 2 {
		t.Fatalf("notes = %+v", got)
	}
	first, second := got[0].Notes[0], got[0].Notes[1]
	if first.Text != "first line here end" || first.Title != "Cold\uFFFD start" || first.SessionID != "a" || second.Text != "second" || first.ID >= second.ID || !first.At.Before(second.At) {
		t.Fatalf("notes = %+v, %+v", first, second)
	}
	if runtime.GOOS != "windows" {
		for path, mode := range map[string]os.FileMode{notesDir(home): 0o700 | os.ModeDir, notesPath(home, got[0].Key): 0o600} {
			if info, err := os.Stat(path); err != nil || info.Mode() != mode {
				t.Errorf("%s = %v, %v", path, info.Mode(), err)
			}
		}
	}

	// A new daemon with a clock an hour behind still counts upwards.
	d, _, clock = notesDaemon(t, home, wt)
	clock.advance(-time.Hour)
	addNote(t, d, "a", "", "third")
	addNote(t, d, "a", "", "fourth")
	notes := d.Notes(ctx, "a")[0].Notes
	if len(notes) != 4 || !slices.IsSortedFunc(notes, func(x, y session.ProjectNote) int { return strings.Compare(x.ID, y.ID) }) {
		t.Fatalf("after restart = %+v", notes)
	}
	for i := 1; i < len(notes); i++ {
		if notes[i].ID == notes[i-1].ID {
			t.Fatalf("duplicate ID %s", notes[i].ID)
		}
	}

	read, err := ReadProjectNotes(home, filepath.Join(wt, "sub"))
	if err != nil || len(read) != 1 || read[0].Name != "app" || len(read[0].Notes) != 4 {
		t.Fatalf("read = %+v, %v", read, err)
	}
}

func TestProjectNoteChoice(t *testing.T) {
	base, home := testDir(t), t.TempDir()
	app, lib := filepath.Join(base, "app"), filepath.Join(base, "lib")
	twinA, twinB := filepath.Join(base, "one", "twin"), filepath.Join(base, "two", "twin")
	for _, repo := range []string{app, lib, twinA, twinB} {
		testRepo(t, repo, "main")
	}
	ctx := context.Background()
	d, _, _ := notesDaemon(t, home, app, base, base, base)
	d.RecordWrites("a", "", []string{filepath.Join(lib, "f")})
	d.RecordWrites("b", "kid", []string{filepath.Join(lib, "f")})
	d.RecordWrites("d", "", []string{filepath.Join(twinA, "f"), filepath.Join(twinB, "f"), filepath.Join(lib, "f")})
	choices := func(from session.ID, project string, want ...string) {
		t.Helper()
		_, err := d.AddNote(ctx, from, project, "x")
		var unclear *session.NoteProjectError
		if !errors.As(err, &unclear) || !reflect.DeepEqual(unclear.Projects, want) {
			t.Fatalf("%s %q = %v", from, project, err)
		}
	}
	// The working directory wins, then the only written project.
	if got := addNote(t, d, "a", "", "to app"); got != "app" {
		t.Fatalf("a = %q", got)
	}
	if got := addNote(t, d, "b", "", "to lib"); got != "lib" {
		t.Fatalf("b = %q", got)
	}
	if got := addNote(t, d, "a", "lib", "named"); got != "lib" {
		t.Fatalf("a named = %q", got)
	}
	choices("a", "other", "app", "lib")
	choices("c", "")
	choices("c", "app")
	choices("d", "", twinA, twinB, "lib")
	choices("d", "twin", twinA, twinB, "lib")
	addNote(t, d, "d", twinB+string(filepath.Separator), "by path")

	want := map[string][]string{app: {"to app"}, lib: {"to lib", "named"}}
	if got := noteTexts(d.Notes(ctx, "a")); !reflect.DeepEqual(got, want) {
		t.Fatalf("a sees %v", got)
	}
	got := d.Notes(ctx, "d")
	if len(got) != 2 || got[0].Name != "lib" || got[1].RepoRoot != twinB {
		t.Fatalf("d sees %+v", got)
	}
	if got := d.Notes(ctx, "c"); got != nil {
		t.Fatalf("c sees %+v", got)
	}

	all, err := ReadProjectNotes(home, "")
	if err != nil || len(all) != 3 || all[0].Name != "app" || all[1].Name != "lib" || all[2].RepoRoot != twinB {
		t.Fatalf("all = %+v, %v", all, err)
	}
	if got, err := ReadProjectNotes(home, twinA); err != nil || got != nil {
		t.Fatalf("project without notes = %+v, %v", got, err)
	}
	if _, err := ReadProjectNotes(home, base); !errors.Is(err, ErrNoRepository) {
		t.Fatalf("outside a repository = %v", err)
	}
	if got, err := ReadProjectNotes(t.TempDir(), ""); err != nil || got != nil {
		t.Fatalf("no notes at all = %+v, %v", got, err)
	}
}

func TestProjectNoteRefusalsAndBudget(t *testing.T) {
	app, home := testDir(t), t.TempDir()
	testRepo(t, app, "main")
	ctx := context.Background()
	d, sessions, clock := notesDaemon(t, home, app, app, app)
	sessions[2].set(func(i *session.Info) { i.SideChat = true })
	for _, tc := range []struct {
		from session.ID
		text string
		want error
	}{
		{"a", " \n\u200b ", errNoteEmpty},
		{"a", strings.Repeat("é", maxNoteRunes+1), errNoteTooLong},
		{"c", "x", errNoteSideChat},
		{"zz", "x", ErrUnknownSession},
	} {
		if _, err := d.AddNote(ctx, tc.from, "", tc.text); !errors.Is(err, tc.want) {
			t.Fatalf("%s %.10q = %v", tc.from, tc.text, err)
		}
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := d.AddNote(cancelled, "a", "", "x"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled = %v", err)
	}
	addNote(t, d, "a", "", " "+strings.Repeat("é", maxNoteRunes)+" ")
	for range maxNotesPerSession - 1 {
		addNote(t, d, "a", "", "x")
	}
	if _, err := d.AddNote(ctx, "a", "", "x"); !errors.Is(err, session.ErrNoteBudget) {
		t.Fatalf("over budget = %v", err)
	}
	addNote(t, d, "b", "", "another session")
	newestInput(sessions[0], clock.read())
	addNote(t, d, "a", "", "after the user typed")

	d.mu.Lock()
	d.dropBudgetsLocked("a")
	left := len(d.budgets)
	d.mu.Unlock()
	if left != 1 {
		t.Fatalf("budgets = %d", left)
	}
}

func TestProjectNoteBoundsAndExpiry(t *testing.T) {
	app, home := testDir(t), t.TempDir()
	testRepo(t, app, "main")
	ctx := context.Background()
	d, sessions, clock := notesDaemon(t, home, app)
	add := func(text string) {
		newestInput(sessions[0], clock.read())
		addNote(t, d, "a", "", text)
		clock.advance(time.Second)
	}
	texts := func() []string { return noteTexts(d.Notes(ctx, "a"))[app] }
	for i := range maxNotesPerProject + 1 {
		add(fmt.Sprint(i))
	}
	if got := texts(); len(got) != maxNotesPerProject || got[0] != "1" || got[len(got)-1] != fmt.Sprint(maxNotesPerProject) {
		t.Fatalf("kept %d, from %v", len(got), got[:1])
	}
	newest := d.Notes(ctx, "a")[0].Notes[maxNotesPerProject-1]
	// Without a monotonic reading, expiry counts the time a laptop was asleep.
	if newest.At != newest.At.Round(0) {
		t.Fatalf("monotonic time kept: %v", newest.At)
	}
	clock.advance(noteRetention)
	if got := d.Notes(ctx, "a"); got != nil {
		t.Fatalf("expired = %+v", got)
	}
	// Every note expired and the clock went back: IDs still grow.
	clock.advance(-2 * noteRetention)
	add("new")
	clock.advance(2 * noteRetention)
	add("newer")
	stored := d.Notes(ctx, "a")[0]
	if last := stored.Notes[len(stored.Notes)-1]; last.ID <= newest.ID {
		t.Fatalf("ID %s after %s", last.ID, newest.ID)
	}
	key := stored.Key
	file, err := readNotesFile(notesPath(home, key))
	if err != nil || len(file.Notes) != 1 || file.Notes[0].Text != "newer" {
		t.Fatalf("stored = %d, %v", len(file.Notes), err)
	}

	// Files with only expired notes go at start.
	removeExpiredNotes(home, clock.read(), d.log)
	if _, err := os.Stat(notesPath(home, key)); err != nil {
		t.Fatalf("fresh file = %v", err)
	}
	removeExpiredNotes(home, clock.read().Add(noteRetention), d.log)
	if _, err := os.Stat(notesPath(home, key)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expired file = %v", err)
	}
}

func TestDaemonStartRemovesExpiredNotes(t *testing.T) {
	home := t.TempDir()
	old := notesPath(home, "old")
	writeTestFile(t, old, `{"notes":[{"id":"1","at":"2000-01-01T00:00:00Z","text":"x"}]}`)
	startDaemon(t, nil, home, Options{})
	if _, err := os.Stat(old); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expired file = %v", err)
	}
}

func TestProjectNotesDamagedFile(t *testing.T) {
	app := testDir(t)
	testRepo(t, app, "main")
	ctx := context.Background()
	key := noteProject{common: filepath.Join(app, ".git")}.key()
	for name, damage := range map[string]func(t *testing.T, path string){
		"not json": func(t *testing.T, path string) { writeTestFile(t, path, "secret{") },
		"too big":  func(t *testing.T, path string) { writeTestFile(t, path, strings.Repeat(" ", maxNotesFileBytes+1)) },
		"a directory": func(t *testing.T, path string) {
			writeTestFile(t, filepath.Join(path, "x"), "")
		},
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			path := notesPath(home, key)
			damage(t, path)
			for _, dir := range []string{"", app} {
				if got, err := ReadProjectNotes(home, dir); !errors.Is(err, errNotesDamaged) || got != nil {
					t.Fatalf("read %q = %+v, %v", dir, got, err)
				}
			}
			removeExpiredNotes(home, time.Now(), discardLogger())
			if _, err := os.Stat(path); err != nil {
				t.Fatalf("damaged file touched: %v", err)
			}
			d, _, _ := notesDaemon(t, home, app)
			addNote(t, d, "a", "", "kept")
			if got := noteTexts(d.Notes(ctx, "a"))[app]; !reflect.DeepEqual(got, []string{"kept"}) {
				t.Fatalf("notes = %v", got)
			}
			aside, err := filepath.Glob(path + ".damaged-*")
			if err != nil || len(aside) != 1 {
				t.Fatalf("aside = %v, %v", aside, err)
			}
			if got, err := ReadProjectNotes(home, app); err != nil || len(got) != 1 {
				t.Fatalf("read = %+v, %v", got, err)
			}
		})
	}
}

func TestProjectNotesFullFileStaysReadable(t *testing.T) {
	app, home := testDir(t), t.TempDir()
	testRepo(t, app, "main")
	d, sessions, _ := notesDaemon(t, home, app)
	// "<" is the worst case once encoded.
	title, text := strings.Repeat("<", maxNoteTitleRunes), strings.Repeat("<", maxNoteRunes)
	var full notesFile
	for i := range maxNotesPerProject - 1 {
		full.Notes = append(full.Notes, session.ProjectNote{ID: fmt.Sprintf("%016x", i), At: time.Now(), SessionID: "a", Title: title, Text: text})
	}
	data, err := json.Marshal(full)
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, notesPath(home, noteProject{common: filepath.Join(app, ".git")}.key()), string(data))
	sessions[0].set(func(i *session.Info) { i.Title = strings.Repeat("<", 1<<20) })
	addNote(t, d, "a", "", text)
	got, err := ReadProjectNotes(home, app)
	if err != nil || len(got) != 1 || len(got[0].Notes) != maxNotesPerProject || got[0].Notes[maxNotesPerProject-1].Title != title {
		t.Fatalf("read = %d projects, %v", len(got), err)
	}
}

// A file or directory that cannot be read for a moment is left alone and read
// again later. A symlink loop fails for every user.
func TestProjectNotesUnreadableForAWhile(t *testing.T) {
	app := testDir(t)
	testRepo(t, app, "main")
	ctx := context.Background()
	key := noteProject{common: filepath.Join(app, ".git")}.key()
	for name, target := range map[string]func(home string) string{
		"file":      func(home string) string { return notesPath(home, key) },
		"directory": notesDir,
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			d, _, _ := notesDaemon(t, home, app)
			addNote(t, d, "a", "", "old")
			d, _, _ = notesDaemon(t, home, app) // nothing loaded
			var logged bytes.Buffer
			d.log = slog.New(slog.NewTextHandler(&logged, nil))
			path := target(home)
			if err := os.Rename(path, path+".away"); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Base(path), path); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
			for range 3 {
				if got := d.Notes(ctx, "a"); got != nil {
					t.Fatalf("unreadable = %+v", got)
				}
				if _, err := d.AddNote(ctx, "a", "", "refused"); err == nil {
					t.Fatal("note added beside an unread file")
				}
			}
			if n := strings.Count(logged.String(), "load project notes"); n != 1 {
				t.Fatalf("logged %d times: %s", n, logged.String())
			}
			if info, err := os.Lstat(path); err != nil || info.Mode()&os.ModeSymlink == 0 {
				t.Fatalf("path touched: %v", err)
			}
			if err := errors.Join(os.Remove(path), os.Rename(path+".away", path)); err != nil {
				t.Fatal(err)
			}
			addNote(t, d, "a", "", "new")
			if got := noteTexts(d.Notes(ctx, "a"))[app]; !reflect.DeepEqual(got, []string{"old", "new"}) {
				t.Fatalf("notes = %v", got)
			}
		})
	}
}

func TestProjectNotesStalledLoad(t *testing.T) {
	app, home := testDir(t), t.TempDir()
	testRepo(t, app, "main")
	d, _, _ := notesDaemon(t, home, app)
	addNote(t, d, "a", "", "old")
	synctest.Test(t, func(t *testing.T) {
		d, _, _ := notesDaemon(t, home, app)
		release := make(chan struct{})
		reader := newMockNotesReader(t)
		reader.EXPECT().ReadNotes(mock.Anything).RunAndReturn(func(path string) (notesFile, error) {
			<-release
			return readNotesFile(path)
		}).Once()
		d.notes.reader = reader
		ctx := context.Background()
		for _, want := range []time.Duration{treeWaitLimit, 0, 0} {
			start := time.Now()
			if got := d.Notes(ctx, "a"); got != nil || time.Since(start) != want {
				t.Fatalf("stalled = %+v after %v, want %v", got, time.Since(start), want)
			}
		}
		short, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		if _, err := d.AddNote(short, "a", "", "given up"); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("add = %v", err)
		}
		if used := d.budgets[noteBudgetKey("a")].used; used != 0 {
			t.Fatalf("budget used = %d", used)
		}
		// A note waiting for the load is written after it, beside the old one.
		added := make(chan error)
		go func() {
			_, err := d.AddNote(ctx, "a", "", "new")
			added <- err
		}()
		synctest.Wait()
		close(release)
		if err := <-added; err != nil {
			t.Fatal(err)
		}
		if got := noteTexts(d.Notes(ctx, "a"))[app]; !reflect.DeepEqual(got, []string{"old", "new"}) {
			t.Fatalf("notes = %v", got)
		}
	})
}

func TestProjectNoteFailedWrite(t *testing.T) {
	app, home := testDir(t), t.TempDir()
	testRepo(t, app, "main")
	ctx := context.Background()
	d, _, _ := notesDaemon(t, home, app)
	addNote(t, d, "a", "", "one")
	// A file in place of the directory makes every write fail.
	if err := os.RemoveAll(notesDir(home)); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, notesDir(home), "")
	for range maxNotesPerSession + 1 {
		if _, err := d.AddNote(ctx, "a", "", "lost"); err == nil || errors.Is(err, session.ErrNoteBudget) {
			t.Fatalf("failed write = %v", err)
		}
	}
	if got := noteTexts(d.Notes(ctx, "a"))[app]; !reflect.DeepEqual(got, []string{"one"}) {
		t.Fatalf("memory = %v", got)
	}
	if err := os.Remove(notesDir(home)); err != nil {
		t.Fatal(err)
	}
	// The refused notes used none of the budget.
	for range maxNotesPerSession - 1 {
		addNote(t, d, "a", "", "two")
	}
}

func TestProjectNotesReadOnce(t *testing.T) {
	app, home := testDir(t), t.TempDir()
	testRepo(t, app, "main")
	ctx := context.Background()
	d, _, _ := notesDaemon(t, home, app)
	addNote(t, d, "a", "", "one")
	if err := os.RemoveAll(notesDir(home)); err != nil {
		t.Fatal(err)
	}
	if got := noteTexts(d.Notes(ctx, "a"))[app]; !reflect.DeepEqual(got, []string{"one"}) {
		t.Fatalf("notes = %v", got)
	}
}

func TestProjectNotesStalledDisk(t *testing.T) {
	base, home := testDir(t), t.TempDir()
	app, lib := filepath.Join(base, "app"), filepath.Join(base, "lib")
	testRepo(t, app, "main")
	testRepo(t, lib, "main")
	synctest.Test(t, func(t *testing.T) {
		d, _, _ := notesDaemon(t, home, app, app)
		disk := newFaultyDisk(t, d)
		d.RecordWrites("a", "", []string{filepath.Join(lib, "f")})
		release := disk.stall(app)
		defer release()
		ctx := context.Background()
		timed := func(want time.Duration, f func()) {
			t.Helper()
			start := time.Now()
			f()
			if got := time.Since(start); got != want {
				t.Fatalf("took %v, want %v", got, want)
			}
		}
		// The unread working directory is not passed over, nor left out of a
		// list of choices.
		timed(treeWaitLimit, func() {
			if _, err := d.AddNote(ctx, "a", "", "x"); !errors.Is(err, errCwdUnread) {
				t.Fatalf("unread = %v", err)
			}
		})
		timed(0, func() {
			if _, err := d.AddNote(ctx, "a", "app", "x"); !errors.Is(err, errCwdUnread) {
				t.Fatalf("unread, named = %v", err)
			}
		})
		timed(0, func() { addNote(t, d, "a", "lib", "to lib") })
		timed(0, func() {
			if _, err := d.AddNote(ctx, "b", "", "x"); !errors.Is(err, errCwdUnread) {
				t.Fatalf("no project = %v", err)
			}
		})
		timed(0, func() {
			if got := noteTexts(d.Notes(ctx, "a")); !reflect.DeepEqual(got, map[string][]string{lib: {"to lib"}}) {
				t.Fatalf("notes = %v", got)
			}
		})
	})
}

func TestProjectNotesConcurrent(t *testing.T) {
	app, home := testDir(t), t.TempDir()
	testRepo(t, app, "main")
	ctx := context.Background()
	d, _, _ := notesDaemon(t, home, app, app, app)
	var wg sync.WaitGroup
	var accepted atomic.Int32
	for _, id := range []session.ID{"a", "b", "c"} {
		for range maxNotesPerSession + 3 {
			wg.Add(2)
			go func() {
				defer wg.Done()
				switch _, err := d.AddNote(ctx, id, "", "x"); {
				case err == nil:
					accepted.Add(1)
				case !errors.Is(err, session.ErrNoteBudget):
					t.Error(err)
				}
			}()
			go func() {
				defer wg.Done()
				d.Notes(ctx, id)
			}()
		}
	}
	wg.Wait()
	got := d.Notes(ctx, "a")
	if len(got) != 1 || accepted.Load() != 3*maxNotesPerSession || len(got[0].Notes) != 3*maxNotesPerSession {
		t.Fatalf("accepted %d, notes %+v", accepted.Load(), got)
	}
	for i := 1; i < len(got[0].Notes); i++ {
		if got[0].Notes[i].ID <= got[0].Notes[i-1].ID {
			t.Fatalf("IDs out of order at %d", i)
		}
	}
}
