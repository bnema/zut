package daemon

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/agent/session/sessionmocks"
)

// The purge relies on Generation moving whenever the open sessions change.
func TestGenerationMovesWithOpenSessions(t *testing.T) {
	forgotten, closed := newTestSession(t, "forgotten"), newTestSession(t, "closed")
	factory := sessionmocks.NewMockFactory(t)
	factory.EXPECT().Create(mock.Anything, mock.Anything).Return(forgotten.h, nil).Once()
	factory.EXPECT().Create(mock.Anything, mock.Anything).Return(closed.h, nil).Once()
	d := New(factory)
	// A running daemon; Run is not needed for these calls.
	d.ctx, d.sessCtx = t.Context(), t.Context()

	moved := func(step string, change func()) {
		t.Helper()
		before := d.Generation()
		change()
		require.NotEqual(t, before, d.Generation(), step)
	}
	moved("register", func() {
		_, err := d.create(session.CreateSpec{CWD: "/w"})
		require.NoError(t, err)
	})
	_, err := d.create(session.CreateSpec{CWD: "/w"})
	require.NoError(t, err)
	moved("forget", func() { d.forget(d.lookup("forgotten"), "exit") })
	newPath := filepath.Join(t.TempDir(), "new.jsonl")
	closed.h.MockWorkspacePort.EXPECT().ChangeCWD(mock.Anything, "/w/next").RunAndReturn(func(context.Context, string) error {
		closed.set(func(i *session.Info) { i.SessionPath = newPath })
		return nil
	}).Once()
	moved("cwd change", func() {
		require.NoError(t, d.changeCWD(t.Context(), &client{d: d}, "closed", "/w/next"))
	})
	moved("close", func() {
		d.opMu.Lock()
		defer d.opMu.Unlock()
		require.NoError(t, d.closeLocked("closed", "test", ""))
	})
}
