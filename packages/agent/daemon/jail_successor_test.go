package daemon

import (
	"context"
	"os"
	"testing"

	"github.com/bnema/zut/packages/agent/daemonproto"
	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/agent/session/sessionmocks"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func jailedPtr(v bool) *bool { return &v }

// /clear carries the predecessor's live jail into the successor's spec,
// whichever way the user last set it.
func TestDaemonClearKeepsLiveJail(t *testing.T) {
	for _, live := range []bool{true, false} {
		s1, s2 := newTestSession(t, "s1"), newTestSession(t, "s2")
		f := sessionmocks.NewMockFactory(t)
		f.EXPECT().Create(mock.Anything, mock.Anything).Return(s1.h, nil).Once()
		specs := make(chan session.CreateSpec, 1)
		f.EXPECT().Create(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, spec session.CreateSpec) (session.Handle, error) {
			specs <- spec
			return s2.h, nil
		}).Once()
		r := startDaemon(t, f, t.TempDir(), Options{})
		a := dial(t, r.sock)
		// The launch spec says the opposite, so only live state can win.
		require.NoError(t, a.call(t, daemonproto.CreateRequest{Type: "create", Spec: session.CreateSpec{CWD: "/w", Jail: jailedPtr(!live)}}, nil))
		require.NoError(t, a.call(t, daemonproto.AttachRequest{Type: "attach", Session: "s1", Controlling: true}, nil))
		recv(t, s1.attach)
		s1.set(func(i *session.Info) { i.Jailed = jailedPtr(live) })
		require.NoError(t, a.call(t, daemonproto.ClearRequest{Type: "clear", Session: "s1"}, nil))
		got := recv(t, specs)
		require.NotNil(t, got.Jail, "live=%v", live)
		require.Equal(t, live, *got.Jail)
	}
}

// A fork (/fork, /tree, /btw) takes the parent's live jail and ignores the
// client's value; without Info.Jailed the parent's launch value is used.
func TestDaemonForkKeepsParentJail(t *testing.T) {
	s1, s2, s3 := newTestSession(t, "s1"), newTestSession(t, "s2"), newTestSession(t, "s3")
	require.NoError(t, os.WriteFile(s1.h.Info().SessionPath, nil, 0o600))
	f := sessionmocks.NewMockFactory(t)
	f.EXPECT().Create(mock.Anything, mock.Anything).Return(s1.h, nil).Once()
	specs := make(chan session.CreateSpec, 2)
	for _, h := range []*testSession{s2, s3} {
		f.EXPECT().Create(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, spec session.CreateSpec) (session.Handle, error) {
			specs <- spec
			return h.h, nil
		}).Once()
	}
	r := startDaemon(t, f, t.TempDir(), Options{})
	a := dial(t, r.sock)
	require.NoError(t, a.call(t, daemonproto.CreateRequest{Type: "create", Spec: session.CreateSpec{CWD: "/w", Jail: jailedPtr(false)}}, nil))
	parent := s1.h.Info().SessionPath

	s1.set(func(i *session.Info) { i.Jailed = jailedPtr(true) })
	fork := session.CreateSpec{CWD: "/w", Jail: jailedPtr(false), Fork: &session.ForkSpec{ParentPath: parent, UpToMessage: 1}}
	require.NoError(t, a.call(t, daemonproto.CreateRequest{Type: "create", Spec: fork}, nil))
	got := recv(t, specs)
	require.NotNil(t, got.Jail)
	require.True(t, *got.Jail, "a fork cannot unjail its parent")

	s1.set(func(i *session.Info) { i.Jailed = nil })
	require.NoError(t, a.call(t, daemonproto.CreateRequest{Type: "create", Spec: session.CreateSpec{CWD: "/w", Fork: &session.ForkSpec{ParentPath: parent}}}, nil))
	got = recv(t, specs)
	require.NotNil(t, got.Jail)
	require.False(t, *got.Jail, "unknown live state falls back to the parent's launch jail")
}
