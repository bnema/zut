package modes

import (
	"bytes"
	"context"
	"testing"

	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/agent/session/sessionmocks"
	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/tui"
	"github.com/stretchr/testify/require"
)

func renderStatusFrame(t *testing.T, i *Interactive) string {
	t.Helper()
	var out bytes.Buffer
	i.rend = tui.NewRenderer(&out)
	i.rend.Resize(200, 24)
	i.publishEditorView()
	i.redraw()
	return out.String()
}

// The no-yolo tag and subscription cost estimate follow session Info, from
// the snapshot and then from InfoEvent updates. The compact status bar shows
// a subscription's $0.00 estimate; API-key sessions show no cost until spent.
func TestStatusBadgesFollowSessionInfo(t *testing.T) {
	port := sessionmocks.NewMockPort(t)
	usage := provider.Usage{InputTokens: 10}
	info := session.Info{ID: "s1", CWD: "/w", Run: session.RunStateIdle, NoYolo: true, AuthMethod: "oauth", Usage: usage}
	i := newQueuePortInteractive(t, port, session.Snapshot{Info: info}, InteractiveConfig{Theme: tui.Dark, Terminal: &alertTestTerminal{}})
	frame := renderStatusFrame(t, i)
	require.Contains(t, frame, "yolo mode disabled")
	require.Contains(t, frame, "$0.00")

	info.NoYolo, info.AuthMethod = false, "apikey"
	i.handleSessionEvent(context.Background(), session.Event{Seq: 2, Kind: session.EvInfo, Data: session.InfoEvent{Info: info}})
	frame = renderStatusFrame(t, i)
	require.NotContains(t, frame, "yolo mode disabled")
	require.NotContains(t, frame, "$")
	require.Contains(t, frame, "/w")
}

// A --no-session session (reported in Info) keeps the Finder closed.
func TestFinderRejectedWhenInfoSessionsDisabled(t *testing.T) {
	port := sessionmocks.NewMockPort(t)
	i := newQueuePortInteractive(t, port, session.Snapshot{Info: session.Info{ID: "s1", SessionsDisabled: true}}, InteractiveConfig{})
	i.runSlash(context.Background(), "/find")
	require.False(t, i.finder.Active())
	require.Equal(t, "sessions are disabled by --no-session", statusErrOf(i))
}
