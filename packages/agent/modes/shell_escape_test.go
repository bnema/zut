package modes

import (
	"context"
	"testing"
	"time"

	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/agent/session/sessiontest"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/tui"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// newPortShellInteractive attaches an idle daemon session for shell escapes.
func newPortShellInteractive(t *testing.T) (*Interactive, *sessiontest.Port) {
	t.Helper()
	port := sessiontest.NewPort(t)
	port.MockStatePort.EXPECT().Snapshot(mock.Anything).Return(session.Snapshot{Info: session.Info{ID: "shell", Run: session.RunStateIdle}, Seq: 1}, nil).Once()
	port.MockStatePort.EXPECT().Subscribe(mock.Anything, uint64(0x1)).Return(make(chan session.Event), nil).Once()
	i := NewInteractive(InteractiveConfig{Port: port, CWD: t.TempDir()})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	require.NoError(t, i.attachPort(ctx))
	return i, port
}

func shellChunk(i *Interactive, chunk string) {
	i.handleSessionEvent(context.Background(), session.Event{Kind: session.EvShellOutput, Data: session.ShellOutputEvent{Chunk: chunk}})
}

func shellContext(i *Interactive) {
	i.handleSessionEvent(context.Background(), session.Event{Kind: session.EvAgent, Agent: core.EvUserMessage{Message: provider.Message{
		Role: provider.RoleUser, Meta: map[string]string{session.ShellEscapeMetaKey: "true"},
	}}})
}

func TestShellEscapeStreamsDaemonOutput(t *testing.T) {
	i, port := newPortShellInteractive(t)
	port.MockShellPort.EXPECT().RunShell(mock.Anything, "echo hi").Return(session.ShellResult{}, nil).Once()
	i.startShellEscape(t.Context(), "echo hi")
	runLoopCall(t, i)
	require.Equal(t, "shell command finished", i.statusOK)
	require.True(t, i.busy)
	require.True(t, i.shellRunning)
	shellChunk(i, "hi\x1b[3")
	require.Contains(t, i.buildChatLocked(80), "hi")
	shellChunk(i, "1m there\x1b[0m")
	require.Contains(t, i.buildChatLocked(80), "hi there")
	shellContext(i)
	require.False(t, i.shellRunning)
	require.False(t, i.busy)
	require.Empty(t, i.shellLive)
	require.Len(t, i.portMsgs, 1)
	shellChunk(i, "ignored")
	require.Empty(t, i.shellLive)
}

func TestShellEscapeFailsClosedOnOldDaemon(t *testing.T) {
	i, port := newPortShellInteractive(t)
	port.MockShellPort.EXPECT().RunShell(mock.Anything, "echo hi").Return(session.ShellResult{}, session.ErrUnknownRequest).Once()
	i.startShellEscape(t.Context(), "echo hi")
	runLoopCall(t, i)
	require.False(t, i.shellRunning)
	require.False(t, i.busy)
	require.Equal(t, "daemon too old for !commands; restart the daemon", statusErrOf(i))
}

func TestShellEscapeDropsCompletionAfterSessionSwitch(t *testing.T) {
	i, port := newPortShellInteractive(t)
	port.MockShellPort.EXPECT().RunShell(mock.Anything, "echo hi").Return(session.ShellResult{}, session.ErrBusy).Once()
	i.startShellEscape(t.Context(), "echo hi")
	next := sessiontest.NewPort(t)
	next.MockStatePort.EXPECT().Snapshot(mock.Anything).Return(session.Snapshot{Info: session.Info{ID: "next", Run: session.RunStateIdle}}, nil).Once()
	expectPortSubscribe(next, make(chan session.Event), nil)
	require.NoError(t, i.SwitchSession(t.Context(), "next", next))
	shellChunk(i, "ignored")
	runLoopCall(t, i)
	require.Empty(t, i.shellLive)
	require.Empty(t, statusErrOf(i))
	require.False(t, i.busy)
}

func TestShellEscapeDoesNotDrainUntilSessionIdle(t *testing.T) {
	i, port := newPortShellInteractive(t)
	port.MockShellPort.EXPECT().RunShell(mock.Anything, "echo hi").Return(session.ShellResult{}, nil).Once()
	i.startShellEscape(t.Context(), "echo hi")
	runLoopCall(t, i)
	info := func(run session.RunState) {
		i.handleSessionEvent(t.Context(), session.Event{Kind: session.EvInfo, Data: session.InfoEvent{Info: session.Info{ID: "shell", Run: run}}})
	}
	info(session.RunStateRunning)
	aborted := make(chan struct{})
	port.MockTurnPort.EXPECT().Abort(mock.Anything).RunAndReturn(func(context.Context) error { close(aborted); return nil }).Once()
	compacted := make(chan struct{})
	i.runSlash(t.Context(), "/compact")
	waitSignal(t, aborted, "Abort")
	shellContext(i)
	require.False(t, i.shellRunning)
	require.True(t, i.busy)
	require.Len(t, i.pendingSlashes, 1)
	port.MockTurnPort.EXPECT().Compact(mock.Anything).RunAndReturn(func(context.Context) error { close(compacted); return nil }).Once()
	info(session.RunStateIdle)
	waitSignal(t, compacted, "Compact after idle")
}

func TestShellEscapeCommand(t *testing.T) {
	cases := []struct {
		in      string
		wantCmd string
		wantOK  bool
	}{
		{"!ls -la", "ls -la", true},
		{"  !pwd", "pwd", true},
		{"!  go test ./...  ", "go test ./...", true},
		{"!", "", false},
		{"!   ", "", false},
		{"ls -la", "", false},
		{"/help", "", false},
		{"hello !world", "", false},
	}
	for _, c := range cases {
		cmd, ok := shellEscapeCommand(c.in)
		if ok != c.wantOK || cmd != c.wantCmd {
			t.Errorf("shellEscapeCommand(%q) = (%q,%v); want (%q,%v)",
				c.in, cmd, ok, c.wantCmd, c.wantOK)
		}
	}
}

// Esc during a running !command cancels the RunShell context; it never
// recalls queued input (no SlideBackQueued expectation on the mock), even
// though the daemon reports the session as running.
func TestShellEscapeEscCancelsRunShell(t *testing.T) {
	i, port := newPortShellInteractive(t)
	entered, cancelled := make(chan struct{}), make(chan struct{})
	port.MockShellPort.EXPECT().RunShell(mock.Anything, "sleep 100").RunAndReturn(func(ctx context.Context, _ string) (session.ShellResult, error) {
		close(entered)
		<-ctx.Done()
		close(cancelled)
		return session.ShellResult{Cancelled: true}, nil
	}).Once()
	// The test context releases the mock if Esc stops cancelling it.
	i.startShellEscape(t.Context(), "sleep 100")
	waitSignal(t, entered, "RunShell")
	i.mu.Lock()
	i.applyInfoLocked(session.Info{ID: "shell", Run: session.RunStateRunning})
	i.mu.Unlock()
	i.handleKey(context.Background(), tui.Key{Kind: tui.KeyEsc})
	waitSignal(t, cancelled, "RunShell context cancellation")
	runLoopCall(t, i)
	require.Equal(t, "shell command cancelled", statusErrOf(i))
	require.True(t, i.shellRunning)
	shellContext(i)
	i.mu.Lock()
	require.False(t, i.shellRunning)
	i.mu.Unlock()
	port.MockQueuePort.AssertNotCalled(t, "SlideBackQueued", mock.Anything)
}

func TestShellEscapeFinishesAfterResnapshot(t *testing.T) {
	for _, order := range []string{"reply first", "snapshot first"} {
		t.Run(order, func(t *testing.T) {
			i, port := newPortShellInteractive(t)
			release := make(chan struct{})
			port.MockShellPort.EXPECT().RunShell(mock.Anything, "echo hi").RunAndReturn(func(ctx context.Context, _ string) (session.ShellResult, error) {
				select {
				case <-release:
					return session.ShellResult{}, nil
				case <-ctx.Done():
					return session.ShellResult{}, ctx.Err()
				}
			}).Once()
			snap := session.Snapshot{Seq: 3, Info: session.Info{ID: "shell", Run: session.RunStateIdle}, Messages: []provider.Message{{Role: provider.RoleUser, Meta: map[string]string{session.ShellEscapeMetaKey: "true"}}}}
			port.MockStatePort.EXPECT().Snapshot(mock.Anything).Return(snap, nil).Once()
			i.startShellEscape(t.Context(), "echo hi")
			reply := func() { close(release); runLoopCall(t, i) }
			hydrate := func() {
				i.handleSessionEvent(t.Context(), session.Event{Seq: 2, Kind: session.EvMessagesReplaced})
				select {
				case res := <-i.sessionResults:
					require.False(t, i.applySessionResult(t.Context(), res))
				case <-time.After(5 * time.Second):
					t.Fatal("missing resnapshot")
				}
			}
			if order == "reply first" {
				reply()
			} else {
				hydrate()
			}
			require.True(t, i.shellRunning)
			require.True(t, i.busy)
			if order == "reply first" {
				hydrate()
			} else {
				reply()
			}
			require.False(t, i.shellRunning)
			require.False(t, i.busy)
		})
	}
}
