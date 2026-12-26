package daemon

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/bnema/zut/packages/agent/internal/flock"
	"github.com/bnema/zut/packages/agent/session"
)

// When the new transcript's lock is held elsewhere, /cd still succeeded in the
// session: the daemon registers the new path as the live fork parent, releases
// the old lock, and reports the missing lock instead of hiding it.
func TestChangeCWDReportsLockFailureAndMovesParentPath(t *testing.T) {
	d := New(nil)
	d.ctx = t.Context() // A running daemon; Run is not needed for this call.
	s := newTestSession(t, "s1")
	oldPath := s.info.SessionPath
	newPath := filepath.Join(t.TempDir(), "new.jsonl")
	oldLock, err := lockSessionFile(oldPath)
	require.NoError(t, err)
	other, err := flock.TryLock(newPath + ".lock")
	require.NoError(t, err)
	t.Cleanup(func() { _ = other.Close() })
	s.h.MockWorkspacePort.EXPECT().ChangeCWD(mock.Anything, "/w/next").RunAndReturn(func(context.Context, string) error {
		s.set(func(i *session.Info) { i.SessionPath = newPath })
		return nil
	}).Once()
	e := &entry{id: "s1", h: s.h, lock: oldLock, parentPath: normParentPath(oldPath)}
	d.reg["s1"] = e
	c := &client{d: d}

	err = d.changeCWD(context.Background(), c, "s1", "/w/next")
	require.ErrorContains(t, err, "directory changed, but lock session file")
	require.ErrorIs(t, err, ErrSessionFileBusy)
	require.Equal(t, normParentPath(newPath), e.parentPath)
	require.Nil(t, e.lock)
	released, err := flock.TryLock(oldPath + ".lock")
	require.NoError(t, err, "the old transcript lock should be released")
	require.NoError(t, released.Close())
}
