package agent

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/bnema/zut/packages/agent/daemon"
	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
)

func skipPurgeOnWindows(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Windows keeps resident children")
	}
}

// oldSession writes a session in home that has been quiet for eight days.
func oldSession(t *testing.T, home, fork string) (path, id string) {
	t.Helper()
	cwd := t.TempDir()
	if fork != "" {
		var err error
		path, err = core.ForkSessionToCWD(t.Context(), fork, home, cwd, "test")
		require.NoError(t, err)
	} else {
		s, err := core.NewSession(home, cwd, "test", "test-model", "test")
		require.NoError(t, err)
		require.NoError(t, s.AppendMessage(provider.Message{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "hello"}}}))
		require.NoError(t, s.Close())
		path = s.Path
	}
	meta, err := core.ManagedSessionMeta(t.Context(), home, path)
	require.NoError(t, err)
	ageSession(t, path, time.Now().Add(-8*24*time.Hour))
	return path, meta.ID
}

func purgeChild(t *testing.T, home, parent string) string {
	t.Helper()
	root := filepath.Join(home, "subagents")
	return filepath.Join(root, writeCLIPruneChild(t, root, parent))
}

func createSpecFor(t *testing.T, server *httptest.Server) session.CreateSpec {
	return session.CreateSpec{CWD: t.TempDir(), Env: []string{}, Args: sessionAssemblyArgs(server)}
}

// newGate is a gate whose set of open sessions never changes.
func newGate(t *testing.T) *mockOpenSessionGate {
	gate := newMockOpenSessionGate(t)
	gate.EXPECT().Generation().Return(0).Maybe()
	return gate
}

// openSessions returns a gate that reports the given paths on every call.
func openSessions(t *testing.T, paths ...string) *mockOpenSessionGate {
	gate := newGate(t)
	gate.EXPECT().WithOpenSessions(mock.Anything).RunAndReturn(func(fn func([]string)) error {
		fn(paths)
		return nil
	}).Maybe()
	return gate
}

func TestPurgeStaleResidentsKeepsOpenSessionsAndAncestors(t *testing.T) {
	skipPurgeOnWindows(t)
	home := t.TempDir()
	rootPath, rootID := oldSession(t, home, "")
	forkPath, forkID := oldSession(t, home, rootPath)
	openPath, openID := oldSession(t, home, forkPath)
	_, closedID := oldSession(t, home, "")
	kept := []string{
		purgeChild(t, home, rootID), purgeChild(t, home, forkID), purgeChild(t, home, openID),
		purgeChild(t, home, residentRuntimeScopePrefix+uuid.NewString()),
	}
	gone := purgeChild(t, home, closedID)

	got := purgeStaleResidents(t.Context(), home, openSessions(t, openPath))
	require.Equal(t, purgeSummary{deleted: 1}, got)
	require.NoDirExists(t, gone)
	for _, dir := range kept {
		require.DirExists(t, dir)
	}
	require.Equal(t, purgeSummary{}, purgeStaleResidents(t.Context(), home, openSessions(t, openPath)))
}

// A session opened outside the managed stores still protects its ancestors.
func TestPurgeStaleResidentsKeepsAncestorsOfUnmanagedSession(t *testing.T) {
	skipPurgeOnWindows(t)
	home := t.TempDir()
	rootPath, rootID := oldSession(t, home, "")
	forkPath, _ := oldSession(t, home, rootPath)
	outside := filepath.Join(t.TempDir(), "session.jsonl")
	require.NoError(t, os.Rename(forkPath, outside))
	kept := purgeChild(t, home, rootID)

	require.Equal(t, purgeSummary{}, purgeStaleResidents(t.Context(), home, openSessions(t, outside)))
	require.DirExists(t, kept)
}

func TestPurgeStaleResidentsSessionOpenedAfterScan(t *testing.T) {
	skipPurgeOnWindows(t)
	home := t.TempDir()
	path, id := oldSession(t, home, "")
	kept := purgeChild(t, home, id)
	gate := newGate(t)
	// The gate is only entered after the scan selected the child.
	gate.EXPECT().WithOpenSessions(mock.Anything).RunAndReturn(func(fn func([]string)) error {
		fn([]string{path})
		return nil
	}).Once()

	require.Equal(t, purgeSummary{}, purgeStaleResidents(t.Context(), home, gate))
	require.DirExists(t, kept)
}

// An open session that cannot be read could descend from any session.
func TestPurgeStaleResidentsUnreadableOpenSession(t *testing.T) {
	skipPurgeOnWindows(t)
	home := t.TempDir()
	_, id := oldSession(t, home, "")
	kept := purgeChild(t, home, id)

	got := purgeStaleResidents(t.Context(), home, openSessions(t, filepath.Join(home, "missing.jsonl")))
	require.Equal(t, purgeSummary{unverified: 1}, got)
	require.DirExists(t, kept)
}

func TestPurgeStaleResidentsStops(t *testing.T) {
	skipPurgeOnWindows(t)
	for _, stopped := range []bool{false, true} {
		home := t.TempDir()
		_, id := oldSession(t, home, "")
		purgeChild(t, home, id)
		purgeChild(t, home, id)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		gate := newGate(t)
		gate.EXPECT().WithOpenSessions(mock.Anything).RunAndReturn(func(fn func([]string)) error {
			if stopped {
				return daemon.ErrStopping
			}
			fn(nil)
			cancel()
			return nil
		}).Once()

		want := purgeSummary{deleted: 1}
		if stopped {
			want = purgeSummary{}
		}
		require.Equal(t, want, purgeStaleResidents(ctx, home, gate))
		entries, err := os.ReadDir(filepath.Join(home, "subagents"))
		require.NoError(t, err)
		require.Len(t, entries, 2-want.deleted)
	}
}

func TestDaemonPurgesStaleResidentsOnFirstSession(t *testing.T) {
	skipPurgeOnWindows(t)
	home := sessionAssemblyEnv(t)
	server := sessionAssemblyProvider(t)
	_, id := oldSession(t, home, "")
	gone := purgeChild(t, home, id)
	kept := purgeChild(t, home, residentRuntimeScopePrefix+uuid.NewString())

	// A daemon that never opens a session never purges, and stops cleanly.
	idle := startFactoryDaemon(t, home, daemonTestSocket(t))
	idle.stop()
	waitPurged(t, idle.server)
	require.DirExists(t, gone)

	// The job goroutine ends with its pass, while the daemon keeps serving.
	// A second start has nothing left to do.
	for range 2 {
		td := startFactoryDaemon(t, home, daemonTestSocket(t))
		c := dialTestDaemon(t, td.socket)
		_, err := c.Create(factoryTestCtx(t), createSpecFor(t, server))
		require.NoError(t, err)
		waitPurged(t, td.server)
		require.NoDirExists(t, gone)
		require.DirExists(t, kept)
		_, err = c.List(factoryTestCtx(t))
		require.NoError(t, err)
		td.stop()
	}
}

// Nothing is purged before a session is open: a client's first request may
// resume a long quiet session.
func TestPurgeWaitsForFirstSession(t *testing.T) {
	skipPurgeOnWindows(t)
	home := t.TempDir()
	path, id := oldSession(t, home, "")
	_, closedID := oldSession(t, home, "")
	kept, gone := purgeChild(t, home, id), purgeChild(t, home, closedID)
	now := time.Now()
	gate := openSessions(t, path)

	synctest.Test(t, func(t *testing.T) {
		// The bubble's clock starts in the past; move it to the files' time.
		time.Sleep(time.Until(now))
		opened, reconciled, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
		go func() {
			defer close(done)
			afterFirstSession(t.Context(), opened, func() <-chan struct{} { return reconciled }, func(ctx context.Context) {
				purgeStaleResidents(ctx, home, gate)
			})
		}()
		synctest.Wait()
		require.DirExists(t, gone, "purged before the first session")

		close(opened)
		synctest.Wait()
		require.DirExists(t, gone, "purged while the session still reconciles")

		close(reconciled)
		<-done
		require.DirExists(t, kept)
		require.NoDirExists(t, gone)
	})
}

func TestPurgeEndsWhenStoppedBeforeFirstSession(t *testing.T) {
	for _, isOpen := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			opened, done := make(chan struct{}), make(chan struct{})
			if isOpen {
				close(opened)
			}
			go func() {
				defer close(done)
				never := func() <-chan struct{} { return make(chan struct{}) }
				afterFirstSession(ctx, opened, never, func(context.Context) { t.Error("purged too early") })
			}()
			synctest.Wait()
			cancel()
			<-done
		})
	}
}

func TestDaemonPurgeKeepsChildrenOfFirstResumedSession(t *testing.T) {
	skipPurgeOnWindows(t)
	home := sessionAssemblyEnv(t)
	server := sessionAssemblyProvider(t)
	path, id := oldSession(t, home, "")
	_, closedID := oldSession(t, home, "")
	kept, gone := purgeChild(t, home, id), purgeChild(t, home, closedID)

	td := startFactoryDaemon(t, home, daemonTestSocket(t))
	spec := createSpecFor(t, server)
	spec.ResumePath = path
	_, err := dialTestDaemon(t, td.socket).Create(factoryTestCtx(t), spec)
	require.NoError(t, err)
	waitPurged(t, td.server)
	require.DirExists(t, kept)
	require.NoDirExists(t, gone)
}

func waitPurged(t *testing.T, s *daemonServer) {
	t.Helper()
	select {
	case <-s.purgeDone:
	case <-factoryTestCtx(t).Done():
		t.Fatal("purge goroutine still running")
	}
}

// The daemon's own registry protects a session opened after the scan, even
// when its file looks as quiet as before.
func TestDaemonPurgeKeepsSessionResumedAfterScan(t *testing.T) {
	skipPurgeOnWindows(t)
	home := sessionAssemblyEnv(t)
	server := sessionAssemblyProvider(t)
	rootPath, rootID := oldSession(t, home, "")
	forkPath, _ := oldSession(t, home, rootPath)
	kept := purgeChild(t, home, rootID)

	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	gate := newMockOpenSessionGate(t)
	ready, done := make(chan struct{}), make(chan error, 1)
	socket := daemonTestSocket(t)
	s, err := newDaemonServer(daemonServerOptions{Home: home, SocketPath: socket, Version: "test", Ready: ready, purgeGate: gate})
	require.NoError(t, err)
	gate.EXPECT().Generation().RunAndReturn(func() uint64 { return s.daemon.Generation() })
	gate.EXPECT().WithOpenSessions(mock.Anything).RunAndReturn(func(fn func([]string)) error {
		once.Do(func() {
			close(entered)
			<-release
		})
		return s.daemon.WithOpenSessions(fn)
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer func() { cancel(); <-done }()
	go func() { done <- s.run(ctx) }()
	deadline := factoryTestCtx(t)
	<-ready
	c := dialTestDaemon(t, socket)
	_, err = c.Create(deadline, createSpecFor(t, server))
	require.NoError(t, err)
	<-entered
	spec := createSpecFor(t, server)
	spec.ResumePath = forkPath
	info, err := c.Create(deadline, spec)
	require.NoError(t, err)
	require.NotEmpty(t, info.SessionPath)
	old := time.Now().Add(-8 * 24 * time.Hour)
	require.NoError(t, os.Chtimes(forkPath, old, old))
	close(release)
	waitPurged(t, s)
	require.DirExists(t, kept)
}

func TestDaemonPurgeDoesNotDelayReadinessAndShutdownWaits(t *testing.T) {
	skipPurgeOnWindows(t)
	home := sessionAssemblyEnv(t)
	server := sessionAssemblyProvider(t)
	_, id := oldSession(t, home, "")
	purgeChild(t, home, id)
	purgeChild(t, home, id)

	entered, release := make(chan struct{}), make(chan struct{})
	gate := newGate(t)
	gate.EXPECT().WithOpenSessions(mock.Anything).RunAndReturn(func(fn func([]string)) error {
		close(entered)
		<-release
		fn(nil)
		return nil
	}).Once()

	ready, done := make(chan struct{}), make(chan error, 1)
	socket := daemonTestSocket(t)
	s, err := newDaemonServer(daemonServerOptions{Home: home, SocketPath: socket, Version: "test", Ready: ready, purgeGate: gate})
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() { done <- s.run(ctx) }()
	deadline := factoryTestCtx(t)
	wait := func(ch chan struct{}) {
		select {
		case <-ch:
		case <-deadline.Done():
			t.Fatal("daemon not ready or purge not started")
		}
	}
	wait(ready)
	c := dialTestDaemon(t, socket)
	_, err = c.Create(deadline, createSpecFor(t, server))
	require.NoError(t, err)
	wait(entered)
	// The held purge blocks neither readiness nor session creation.
	_, err = c.Create(deadline, createSpecFor(t, server))
	require.NoError(t, err)

	cancel()
	// A bounded negative check, as nothing signals that run is blocked: run
	// must still be waiting for the purge. It cannot fail a daemon that does
	// wait, however slow the machine.
	select {
	case <-done:
		t.Fatal("run returned while the purge was running")
	case <-time.After(300 * time.Millisecond):
	}
	close(release)
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-deadline.Done():
		t.Fatal("daemon did not stop")
	}
	// The cancelled pass deleted nothing further.
	entries, err := os.ReadDir(filepath.Join(home, "subagents"))
	require.NoError(t, err)
	require.Len(t, entries, 2)
}
