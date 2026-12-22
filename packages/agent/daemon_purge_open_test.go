package agent

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/bnema/zut/packages/agent/daemon"
	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/core"
)

// A session opened without credentials, or with --no-session, does not report
// the transcript it was asked to resume.
func TestDaemonPurgeKeepsUnopenedResumedTranscript(t *testing.T) {
	skipPurgeOnWindows(t)
	for _, tt := range []struct {
		name string
		// spec asks a daemon session for the transcript at path.
		spec func(keyless, keyed []string, path string) session.CreateSpec
	}{
		{name: "resume without credentials", spec: func(keyless, _ []string, path string) session.CreateSpec {
			return session.CreateSpec{Args: keyless, ResumePath: path}
		}},
		{name: "resume with no-session", spec: func(_, keyed []string, path string) session.CreateSpec {
			return session.CreateSpec{Args: append(keyed, "--no-session"), ResumePath: path}
		}},
		{name: "session flag without credentials", spec: func(keyless, _ []string, path string) session.CreateSpec {
			return session.CreateSpec{Args: append(keyless, "--session", path), Headless: true}
		}},
		{name: "continue without credentials", spec: func(keyless, _ []string, _ string) session.CreateSpec {
			return session.CreateSpec{Args: append(keyless, "--continue"), Headless: true}
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			home := sessionAssemblyEnv(t)
			t.Setenv("OPENAI_API_KEY", "")
			server := sessionAssemblyProvider(t)
			path, id := oldSession(t, home, "")
			meta := sessionMeta(t, home, path)
			_, closedID := oldSession(t, home, "")
			kept, gone := purgeChild(t, home, id), purgeChild(t, home, closedID)

			td := startFactoryDaemon(t, home, daemonTestSocket(t))
			spec := tt.spec(sessionAssemblyKeylessArgs(server), sessionAssemblyArgs(server), path)
			spec.CWD, spec.Env = meta.CWD, []string{}
			info, err := dialTestDaemon(t, td.socket).Create(factoryTestCtx(t), spec)
			require.NoError(t, err)
			require.Empty(t, info.SessionPath, "the transcript was opened; the case tests nothing")
			waitPurged(t, td.server)
			require.DirExists(t, kept)
			require.NoDirExists(t, gone)
		})
	}
}

// setSessionParent links the header of an old session to parent.
func setSessionParent(t *testing.T, path, parent string) {
	t.Helper()
	info, err := os.Stat(path)
	require.NoError(t, err)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	data = bytes.Replace(data, []byte(`"id":`), []byte(`"parent":"`+parent+`","id":`), 1)
	require.NoError(t, os.WriteFile(path, data, 0o600))
	require.NoError(t, os.Chtimes(path, info.ModTime(), info.ModTime()))
}

func sessionMeta(t *testing.T, home, path string) core.SessionMeta {
	t.Helper()
	meta, err := core.ManagedSessionMeta(t.Context(), home, path)
	require.NoError(t, err)
	return meta
}

// The daemon's job stays blocked, purging nothing, until it has a session.
func TestDaemonPurgeJobWaitsForASession(t *testing.T) {
	skipPurgeOnWindows(t)
	home := sessionAssemblyEnv(t)
	_, id := oldSession(t, home, "")
	child := purgeChild(t, home, id)
	now := time.Now()
	gate := newGate(t)

	synctest.Test(t, func(t *testing.T) {
		// The bubble's clock starts in the past; move it to the files' time.
		time.Sleep(time.Until(now))
		s, err := newDaemonServer(daemonServerOptions{Home: home, SocketPath: "unused", purgeGate: gate})
		require.NoError(t, err)
		defer s.factory.closePool()
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			s.purgeOnce(ctx)
		}()
		synctest.Wait()
		require.DirExists(t, child)
		cancel()
		<-done
		require.DirExists(t, child)
	})
}

// What changes between the reads made outside the gate and the gate itself is
// noticed: by checking again, or by keeping the child.
func TestPurgeStaleResidentsChangeBeforeGate(t *testing.T) {
	skipPurgeOnWindows(t)
	for _, tt := range []struct {
		name string
		// change runs when the gate is first entered.
		change  func(t *testing.T, home, parent, child string)
		deleted bool
		failed  int
	}{
		{name: "fork by another process", change: func(t *testing.T, home, parent, _ string) {
			_, err := core.ForkSessionToCWD(t.Context(), parent, home, t.TempDir(), "test")
			require.NoError(t, err)
		}},
		{name: "parent written", change: func(t *testing.T, _, parent, _ string) {
			now := time.Now()
			require.NoError(t, os.Chtimes(parent, now, now))
		}},
		{name: "family header rewritten in place", change: func(t *testing.T, home, parent, _ string) {
			// Same file, directory and modification time: only reading the
			// header again shows that the parent is another session now.
			info, err := os.Stat(parent)
			require.NoError(t, err)
			data, err := os.ReadFile(parent)
			require.NoError(t, err)
			id := sessionMeta(t, home, parent).ID
			require.NoError(t, os.WriteFile(parent, bytes.Replace(data, []byte(id), []byte(uuid.NewString()), 1), 0o600))
			require.NoError(t, os.Chtimes(parent, info.ModTime(), info.ModTime()))
		}},
		{name: "lease taken", change: func(t *testing.T, _, _, child string) {
			holdPruneTestLock(t, filepath.Join(child, "owner.lock"))
		}},
		{name: "patch appears", change: func(t *testing.T, _, _, child string) {
			require.NoError(t, os.WriteFile(filepath.Join(child, "patch.diff"), []byte("diff"), 0o600))
		}},
		{name: "worktree appears", change: func(t *testing.T, _, _, child string) {
			require.NoError(t, os.Mkdir(filepath.Join(child, "worktree"), 0o700))
		}},
		{name: "quarantine appears", change: func(t *testing.T, _, _, child string) {
			require.NoError(t, os.WriteFile(filepath.Join(child, "quarantined.json"), []byte("{}"), 0o600))
		}},
		{name: "child journal touched", deleted: true, change: func(t *testing.T, _, _, child string) {
			now := time.Now()
			require.NoError(t, os.Chtimes(filepath.Join(child, "transcript.jsonl"), now, now))
		}},
		{name: "child journal appended", failed: 1, change: func(t *testing.T, _, _, child string) {
			f, err := os.OpenFile(filepath.Join(child, "transcript.jsonl"), os.O_APPEND|os.O_WRONLY, 0)
			require.NoError(t, err)
			_, err = f.WriteString("{partial")
			require.NoError(t, err)
			require.NoError(t, f.Close())
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			path, id := oldSession(t, home, "")
			child := purgeChild(t, home, id)
			changed := false
			gate := newGate(t)
			gate.EXPECT().WithOpenSessions(mock.Anything).RunAndReturn(func(fn func([]string)) error {
				if !changed {
					changed = true
					tt.change(t, home, path, child)
				}
				fn(nil)
				return nil
			})

			summary := purgeStaleResidents(t.Context(), home, gate)
			require.True(t, changed)
			if tt.deleted {
				require.Equal(t, purgeSummary{deleted: 1}, summary)
				require.NoDirExists(t, child)
				return
			}
			require.Zero(t, summary.deleted)
			require.Equal(t, tt.failed, summary.failed)
			require.DirExists(t, child)
		})
	}
}

// Stopping while the stores are listed for a child is not a doubt about it.
func TestPurgeStaleResidentsStoppedWhileListing(t *testing.T) {
	skipPurgeOnWindows(t)
	home := t.TempDir()
	_, id := oldSession(t, home, "")
	child := purgeChild(t, home, id)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	gate := newMockOpenSessionGate(t)
	// Read just before the listing.
	gate.EXPECT().Generation().RunAndReturn(func() uint64 { cancel(); return 0 }).Once()

	require.Equal(t, purgeSummary{}, purgeStaleResidents(ctx, home, gate))
	require.DirExists(t, child)
}

// Each kept child counts once, whether the scan or a deletion kept it, and
// however many attempts the deletion took.
func TestPurgeStaleResidentsCountsChildrenOnce(t *testing.T) {
	skipPurgeOnWindows(t)
	home := t.TempDir()
	cyclePath, cyclic := oldSession(t, home, "")
	setSessionParent(t, cyclePath, cyclic)
	path, id := oldSession(t, home, "")
	// Two kept by the scan, one by its deletion, one with no parent file.
	purgeChild(t, home, cyclic)
	purgeChild(t, home, cyclic)
	purgeChild(t, home, id)
	purgeChild(t, home, uuid.NewString())
	purgeChild(t, home, residentRuntimeScopePrefix+uuid.NewString())

	var generation uint64
	entered := 0
	gate := newMockOpenSessionGate(t)
	gate.EXPECT().Generation().RunAndReturn(func() uint64 { return generation })
	gate.EXPECT().WithOpenSessions(mock.Anything).RunAndReturn(func(fn func([]string)) error {
		if entered++; entered == 1 {
			generation++
			setSessionParent(t, path, id)
		}
		fn(nil)
		return nil
	}).Once()

	require.Equal(t, purgeSummary{unverified: 3, missing: 1}, purgeStaleResidents(t.Context(), home, gate))
}

// A session opened or closed since the reads forces them again; a registry that
// never settles keeps the child.
func TestPurgeStaleResidentsRegistryChanged(t *testing.T) {
	skipPurgeOnWindows(t)
	for _, settles := range []bool{true, false} {
		home := t.TempDir()
		_, id := oldSession(t, home, "")
		child := purgeChild(t, home, id)
		var generation uint64
		entered := 0
		gate := newMockOpenSessionGate(t)
		gate.EXPECT().Generation().RunAndReturn(func() uint64 { return generation })
		gate.EXPECT().WithOpenSessions(mock.Anything).RunAndReturn(func(fn func([]string)) error {
			if entered++; entered == 1 || !settles {
				generation++
			}
			fn(nil)
			return nil
		})

		summary := purgeStaleResidents(t.Context(), home, gate)
		if settles {
			require.Equal(t, purgeSummary{deleted: 1}, summary)
			require.Equal(t, 2, entered)
			require.NoDirExists(t, child)
		} else {
			require.Equal(t, purgeSummary{}, summary)
			require.Equal(t, 3, entered)
			require.DirExists(t, child)
		}
	}
}

// A fork asked for without credentials holds the new transcript unreported.
func TestSessionFactoryRequestedTranscriptOfUnopenedFork(t *testing.T) {
	home := sessionAssemblyEnv(t)
	t.Setenv("OPENAI_API_KEY", "")
	server := sessionAssemblyProvider(t)
	path, _ := oldSession(t, home, "")
	f := newSessionFactory("test", home, nil, nil)
	h, err := f.Create(factoryTestCtx(t), session.CreateSpec{CWD: t.TempDir(), Env: []string{}, Args: sessionAssemblyKeylessArgs(server), Fork: &session.ForkSpec{ParentPath: path}})
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, h.Close(context.Background(), "test"))
		f.wait()
		f.closePool()
	})
	require.Empty(t, h.Info().SessionPath)
	requester, ok := h.(daemon.TranscriptRequester)
	require.True(t, ok)
	require.FileExists(t, requester.RequestedTranscript())
	require.NotEqual(t, path, requester.RequestedTranscript())
}

// The log carries counts only, and a pass with nothing to report none.
func TestDaemonPurgeLog(t *testing.T) {
	skipPurgeOnWindows(t)
	home := sessionAssemblyEnv(t)
	var log bytes.Buffer
	s, err := newDaemonServer(daemonServerOptions{Home: home, SocketPath: daemonTestSocket(t), Logger: slog.New(slog.NewTextHandler(&log, nil)), purgeGate: openSessions(t)})
	require.NoError(t, err)
	_, id := oldSession(t, home, "")
	purgeChild(t, home, residentRuntimeScopePrefix+uuid.NewString())
	s.purge(t.Context())
	require.Empty(t, log.String())

	// A parent whose session file is gone is kept on every start: alone, it
	// is nothing to report.
	missing := purgeChild(t, home, uuid.NewString())
	s.purge(t.Context())
	require.Empty(t, log.String())

	// A cycle is a doubt.
	path, cyclic := oldSession(t, home, "")
	setSessionParent(t, path, cyclic)
	unverified := purgeChild(t, home, cyclic)
	require.NoError(t, os.Mkdir(filepath.Join(home, "subagents", ".prune-left"), 0o700))
	gone := purgeChild(t, home, id)
	s.purge(t.Context())
	require.Contains(t, log.String(), "deleted=1 failed=0 kept_unverified=1 kept_parent_missing=1 leftover_staging=1")
	require.NotContains(t, log.String(), filepath.Base(unverified))
	require.NotContains(t, log.String(), filepath.Base(gone))
	require.NotContains(t, log.String(), filepath.Base(missing))
	require.NotContains(t, log.String(), home)
}

// A cleanup failure after the child was detached is a failure, whatever it wraps.
func TestPurgeStaleResidentsCountsCleanupFailure(t *testing.T) {
	skipPurgeOnWindows(t)
	home := t.TempDir()
	_, id := oldSession(t, home, "")
	purgeChild(t, home, id)
	gate := newGate(t)
	gate.EXPECT().WithOpenSessions(mock.Anything).RunAndReturn(func(fn func([]string)) error {
		fn(nil)
		staged, err := filepath.Glob(filepath.Join(home, "subagents", ".prune-*", "*"))
		require.NoError(t, err)
		require.Len(t, staged, 1)
		return os.RemoveAll(staged[0])
	}).Once()

	require.Equal(t, purgeSummary{failed: 1}, purgeStaleResidents(t.Context(), home, gate))
}
