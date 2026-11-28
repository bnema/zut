package modes

import (
	"context"
	"testing"

	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/agent/session/sessionmocks"
	"github.com/bnema/zut/packages/tui"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// newPortShellInteractive attaches an idle daemon session for shell escapes.
func newPortShellInteractive(t *testing.T) (*Interactive, *sessionmocks.MockPort) {
	t.Helper()
	port := sessionmocks.NewMockPort(t)
	port.EXPECT().Snapshot(mock.Anything).Return(session.Snapshot{Info: session.Info{ID: "shell", Run: session.RunStateIdle}, Seq: 1}, nil).Once()
	port.EXPECT().Subscribe(mock.Anything, uint64(0x1)).Return(make(chan session.Event), nil).Once()
	i := NewInteractive(InteractiveConfig{Port: port, CWD: t.TempDir()})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	require.NoError(t, i.attachPort(ctx))
	return i, port
}

func TestShellEscapeStreamsDaemonOutput(t *testing.T) {
	testShellEscape(t, nil, "")
}

func TestShellEscapeFailsClosedOnOldDaemon(t *testing.T) {
	testShellEscape(t, session.ErrUnknownRequest, "daemon too old for !commands; restart the daemon")
}

func testShellEscape(t *testing.T, runErr error, wantError string) {
	i, port := newPortShellInteractive(t)
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	port.EXPECT().RunShell(mock.Anything, "echo hi").RunAndReturn(func(context.Context, string) (session.ShellResult, error) {
		close(entered)
		<-release
		return session.ShellResult{}, runErr
	}).Once()
	i.startShellEscape(context.Background(), "echo hi")
	waitSignal(t, entered, "RunShell")
	i.mu.Lock()
	require.True(t, i.shellRunning)
	if runErr == nil {
		i.applySessionViewEventLocked(session.Event{Kind: session.EvShellOutput, Data: session.ShellOutputEvent{Chunk: "hi"}})
		require.Equal(t, "$ echo hi\n\nhi", i.shellLive)
	}
	i.pendingIdleWork = append(i.pendingIdleWork, func() { close(done) })
	i.mu.Unlock()
	close(release)
	waitSignal(t, done, "shell completion")
	i.mu.Lock()
	defer i.mu.Unlock()
	require.False(t, i.shellRunning)
	require.Equal(t, wantError, i.statusErr)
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
	port.EXPECT().RunShell(mock.Anything, "sleep 100").RunAndReturn(func(ctx context.Context, _ string) (session.ShellResult, error) {
		close(entered)
		<-ctx.Done()
		close(cancelled)
		return session.ShellResult{Cancelled: true}, nil
	}).Once()
	i.startShellEscape(context.Background(), "sleep 100")
	waitSignal(t, entered, "RunShell")
	finished := make(chan struct{})
	i.mu.Lock()
	i.applyInfoLocked(session.Info{ID: "shell", Run: session.RunStateRunning})
	// Idle work runs after the shell goroutine clears shellRunning.
	i.pendingIdleWork = append(i.pendingIdleWork, func() { close(finished) })
	i.mu.Unlock()
	i.handleKey(context.Background(), tui.Key{Kind: tui.KeyEsc})
	waitSignal(t, cancelled, "RunShell context cancellation")
	waitSignal(t, finished, "shell completion")
	i.mu.Lock()
	require.False(t, i.shellRunning)
	require.Equal(t, "shell command cancelled", i.statusErr)
	i.mu.Unlock()
	port.AssertNotCalled(t, "SlideBackQueued", mock.Anything)
}
