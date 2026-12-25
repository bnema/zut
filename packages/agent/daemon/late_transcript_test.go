package daemon

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/bnema/zut/packages/agent/internal/flock"
	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/agent/session/sessionmocks"
)

// lateSession registers a session without a transcript, holding preLocked.
func lateSession(t *testing.T, preLocked string) (*Daemon, *testSession, *mockLateTranscriptSource, chan struct{}) {
	t.Helper()
	d := New(nil)
	ctx, cancel := context.WithCancel(context.Background())
	d.ctx = ctx // A running daemon; Run is not needed to register.
	t.Cleanup(func() { cancel(); d.wg.Wait() })
	s := newTestSession(t, "s1")
	s.info.SessionPath = ""
	source := newMockLateTranscriptSource(t)
	opened := make(chan struct{})
	source.EXPECT().TranscriptOpened().Return(opened).Once()
	lock, err := lockSessionFile(preLocked)
	require.NoError(t, err)
	h := struct {
		*sessionmocks.MockHandle
		*mockLateTranscriptSource
	}{s.h, source}
	d.opMu.Lock()
	defer d.opMu.Unlock()
	require.NoError(t, d.register(h, session.CreateSpec{CWD: "/w/s1"}, preLocked, lock))
	return d, s, source, opened
}

func within[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(10 * time.Second):
		t.Fatal("the daemon did not take up the new transcript")
		panic("unreachable")
	}
}

func TestLateTranscriptIsRegisteredAndLocked(t *testing.T) {
	for _, preLocked := range []bool{false, true} {
		t.Run(map[bool]string{false: "new file", true: "requested file already locked"}[preLocked], func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "late.jsonl")
			requested := ""
			if preLocked {
				requested = path
			}
			d, _, source, opened := lateSession(t, requested)
			read := make(chan struct{}, 1)
			source.EXPECT().TranscriptPath().RunAndReturn(func() string { read <- struct{}{}; return path }).Once()
			require.NoError(t, os.WriteFile(path, nil, 0o600))
			generation := d.Generation()

			close(opened)
			within(t, read)
			// The path is read under opMu, so this waits for the registration.
			var open []string
			require.NoError(t, d.WithOpenSessions(func(paths []string) { open = paths }))
			require.Equal(t, []string{normParentPath(path)}, open)
			require.Greater(t, d.Generation(), generation)
			_, err := flock.TryLock(path + ".lock")
			require.ErrorIs(t, err, flock.ErrBusy)

			d.opMu.Lock()
			require.Equal(t, session.ID("s1"), d.sessionOn(path))
			_, err = d.forkSpec(session.CreateSpec{Fork: &session.ForkSpec{ParentPath: path}})
			require.NoError(t, err)
			require.NoError(t, d.closeLocked("s1", "test", ""))
			d.opMu.Unlock()
			released, err := flock.TryLock(path + ".lock")
			require.NoError(t, err, "closing releases the lock")
			require.NoError(t, released.Close())
		})
	}
}

func TestLateTranscriptReportsLockFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "late.jsonl")
	other, err := flock.TryLock(path + ".lock")
	require.NoError(t, err)
	t.Cleanup(func() { _ = other.Close() })
	_, _, source, opened := lateSession(t, "")
	reported := make(chan error, 1)
	source.EXPECT().TranscriptPath().Return(path).Once()
	source.EXPECT().ReportTranscriptError(mock.Anything).Run(func(err error) { reported <- err }).Once()

	close(opened)
	require.ErrorIs(t, within(t, reported), ErrSessionFileBusy)
}
