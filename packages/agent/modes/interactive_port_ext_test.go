package modes

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/bnema/zut/packages/agent/extproto"
	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/agent/session/sessiontest"
	"github.com/bnema/zut/packages/tui"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func extCatalogInfo(cmds ...session.ExtensionCommand) session.Info {
	return session.Info{ID: "s1", Run: session.RunStateIdle, ExtensionCommands: cmds}
}

func statusErrOf(i *Interactive) string {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.statusErr
}

// waitStatusErr re-checks the status line on each redraw request. The
// Interactive has no Run loop here, so the dirty channel only wakes the test;
// ReportError sets statusErr before it invalidates.
func waitStatusErr(t *testing.T, i *Interactive, want string) {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for statusErrOf(i) != want {
		select {
		case <-i.dirty:
		case <-timeout:
			t.Fatalf("status error = %q, want %q", statusErrOf(i), want)
		}
	}
}

// A catalogued extension command typed in the editor reaches the session.
func TestInteractivePortExtensionCommandRouted(t *testing.T) {
	port := sessiontest.NewPort(t)
	events := make(chan session.Event, 4)
	port.MockStatePort.EXPECT().Snapshot(mock.Anything).Return(session.Snapshot{Info: extCatalogInfo(session.ExtensionCommand{Name: "deploy", Description: "ship"})}, nil).Once()
	expectPortSubscribe(port, events, nil)
	called := make(chan struct{})
	port.MockExtensionPort.EXPECT().InvokeExtensionCommand(mock.Anything, "deploy", "prod now").RunAndReturn(func(context.Context, string, string) error { close(called); return nil }).Once()
	r, term := startPortKeys(t, port)
	loopBarrier(t, r.i)
	require.Len(t, r.i.SessionInfo().ExtensionCommands, 1)
	term.send("/deploy prod now\r")
	waitSignal(t, called, "InvokeExtensionCommand")
}

// The runSlash path routes the same way and surfaces RPC errors.
func TestRunSlashExtensionCommandErrorToStatus(t *testing.T) {
	port := sessiontest.NewPort(t)
	i := newQueuePortInteractive(t, port, session.Snapshot{Info: extCatalogInfo(session.ExtensionCommand{Name: "deploy"})}, InteractiveConfig{})
	port.MockExtensionPort.EXPECT().InvokeExtensionCommand(mock.Anything, "deploy", "").Return(errors.New("boom")).Once()
	i.runSlash(context.Background(), "/deploy")
	waitStatusErr(t, i, "extension /deploy: boom")
}

// A name missing from the catalog still reaches the session (an extension
// may have registered after the last Info); the session's refusal becomes
// the unknown-command status on both slash paths.
func TestUnknownCommandWithCatalogAsksSession(t *testing.T) {
	port := sessiontest.NewPort(t)
	i := newQueuePortInteractive(t, port, session.Snapshot{Info: extCatalogInfo(session.ExtensionCommand{Name: "deploy"})}, InteractiveConfig{})
	unknown := errors.New("zut daemon: unknown extension command: nope")
	port.MockExtensionPort.EXPECT().InvokeExtensionCommand(mock.Anything, "nope", "").Return(unknown).Once()
	i.runSlash(context.Background(), "/nope")
	waitStatusErr(t, i, "unknown command /nope — type /help to see the list")

	port.MockExtensionPort.EXPECT().InvokeExtensionCommand(mock.Anything, "nope", "arg").Return(unknown).Once()
	i.mu.Lock()
	i.statusErr = ""
	i.ed.SetValue("/nope arg")
	i.mu.Unlock()
	i.handleSubmit(context.Background())
	waitStatusErr(t, i, "unknown command /nope — type /help to see the list")

	// A late-registered command runs even though the catalog lacks it.
	called := make(chan struct{})
	port.MockExtensionPort.EXPECT().InvokeExtensionCommand(mock.Anything, "late", "").RunAndReturn(func(context.Context, string, string) error { close(called); return nil }).Once()
	i.runSlash(context.Background(), "/late")
	waitSignal(t, called, "InvokeExtensionCommand(late)")
}

// An older daemon sends no catalog: the client still tries the RPC and maps
// the session's unknown-command refusal to the usual status line.
func TestOldDaemonWithoutCatalogTriesRPC(t *testing.T) {
	port := sessiontest.NewPort(t)
	i := newQueuePortInteractive(t, port, session.Snapshot{Info: session.Info{ID: "s1"}}, InteractiveConfig{})
	port.MockExtensionPort.EXPECT().InvokeExtensionCommand(mock.Anything, "nope", "x").Return(errors.New("zut daemon: unknown extension command: nope")).Once()
	i.runSlash(context.Background(), "/nope x")
	waitStatusErr(t, i, "unknown command /nope — type /help to see the list")

	called := make(chan struct{})
	port.MockExtensionPort.EXPECT().InvokeExtensionCommand(mock.Anything, "legacy", "").RunAndReturn(func(context.Context, string, string) error { close(called); return nil }).Once()
	i.runSlash(context.Background(), "/legacy")
	waitSignal(t, called, "InvokeExtensionCommand(legacy)")
	port.MockExtensionPort.EXPECT().InvokeExtensionCommand(mock.Anything, "legacy", "retry").Return(errors.New("timeout")).Once()
	i.runSlash(context.Background(), "/legacy retry")
	waitStatusErr(t, i, "extension /legacy: timeout")
}

// Completion lists the session catalog and follows InfoEvent replacements.
func TestSlashCompletionUsesSessionCatalog(t *testing.T) {
	port := sessiontest.NewPort(t)
	i := newQueuePortInteractive(t, port, session.Snapshot{Info: extCatalogInfo(session.ExtensionCommand{Name: "deploy", Description: "ship"})}, InteractiveConfig{})
	i.mu.Lock()
	i.refreshSuggesterLocked("/dep")
	require.Equal(t, []string{"/deploy"}, commandNames(i.suggest.matches("/dep")))
	i.applyInfoLocked(session.Info{ID: "s2"})
	i.refreshSuggesterLocked("/dep")
	require.Empty(t, commandNames(i.suggest.matches("/dep")))
	i.mu.Unlock()
}

func openTestPanel(i *Interactive) {
	i.handleSessionEvent(context.Background(), session.Event{Kind: session.EvExtPanel, Data: session.ExtPanelEvent{Op: "open", Panel: session.ExtPanel{Ext: "todo", Spec: extproto.PanelSpec{ID: "todos", Title: "Todos", Lines: []string{"one"}}}}})
}

// Keys typed into a focused panel are forwarded through the session.
func TestExtensionPanelKeyForwarded(t *testing.T) {
	port := sessiontest.NewPort(t)
	i := newQueuePortInteractive(t, port, session.Snapshot{Info: session.Info{ID: "s1"}}, InteractiveConfig{})
	openTestPanel(i)
	sent := make(chan extproto.PanelKeyFromHost, 2)
	port.MockExtensionPort.EXPECT().ExtensionPanelInput(mock.Anything, "todo", "todos", mock.Anything).RunAndReturn(func(_ context.Context, _, _ string, k extproto.PanelKeyFromHost) error {
		sent <- k
		return nil
	}).Twice()
	i.handleKey(context.Background(), tui.Key{Kind: tui.KeyRune, Rune: 'j'})
	i.handleKey(context.Background(), tui.Key{Kind: tui.KeyEnter})
	require.Equal(t, extproto.PanelKeyFromHost{Type: "panel_key", PanelID: "todos", Key: "rune", Text: "j"}, receivePanelKey(t, sent))
	require.Equal(t, extproto.PanelKeyFromHost{Type: "panel_key", PanelID: "todos", Key: "enter"}, receivePanelKey(t, sent))
	require.True(t, i.extPanel.Active(), "keys must not close the panel")
}

func receivePanelKey(t *testing.T, sent <-chan extproto.PanelKeyFromHost) extproto.PanelKeyFromHost {
	t.Helper()
	select {
	case key := <-sent:
		return key
	case <-time.After(5 * time.Second):
		t.Fatal("missing panel key")
		return extproto.PanelKeyFromHost{}
	}
}

// Escape asks the session to close the panel; the panel stays until the
// session publishes the close.
func TestExtensionPanelEscapeSendsClose(t *testing.T) {
	port := sessiontest.NewPort(t)
	i := newQueuePortInteractive(t, port, session.Snapshot{Info: session.Info{ID: "s1"}}, InteractiveConfig{})
	openTestPanel(i)
	sent := make(chan struct{})
	port.MockExtensionPort.EXPECT().ExtensionPanelInput(mock.Anything, "todo", "todos", extproto.PanelKeyFromHost{Type: "panel_close", PanelID: "todos"}).
		RunAndReturn(func(context.Context, string, string, extproto.PanelKeyFromHost) error { close(sent); return nil }).Once()
	i.handleKey(context.Background(), tui.Key{Kind: tui.KeyEsc})
	waitSignal(t, sent, "ExtensionPanelInput(panel_close)")
	require.True(t, i.extPanel.Active())
	i.handleSessionEvent(context.Background(), session.Event{Kind: session.EvExtPanel, Data: session.ExtPanelEvent{Op: "close", Panel: session.ExtPanel{Ext: "todo", Spec: extproto.PanelSpec{ID: "todos"}}}})
	require.False(t, i.extPanel.Active())
}

// A failed close RPC still closes the panel locally and reports the error.
func TestExtensionPanelCloseFailureClosesLocally(t *testing.T) {
	port := sessiontest.NewPort(t)
	i := newQueuePortInteractive(t, port, session.Snapshot{Info: session.Info{ID: "s1"}}, InteractiveConfig{})
	openTestPanel(i)
	port.MockExtensionPort.EXPECT().ExtensionPanelInput(mock.Anything, "todo", "todos", extproto.PanelKeyFromHost{Type: "panel_close", PanelID: "todos"}).Return(errors.New("gone")).Once()
	i.handleKey(context.Background(), tui.Key{Kind: tui.KeyCtrlC})
	runLoopCall(t, i)
	require.False(t, i.extPanel.Active())
	require.Equal(t, "extension panel todo: gone", statusErrOf(i))
}

// Panel keys reach the session in typing order: the second send waits for
// the first to finish even while the first is blocked.
func TestExtensionPanelKeysKeepOrder(t *testing.T) {
	port := sessiontest.NewPort(t)
	i := newQueuePortInteractive(t, port, session.Snapshot{Info: session.Info{ID: "s1"}}, InteractiveConfig{})
	openTestPanel(i)
	firstStarted, releaseFirst, firstDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
	secondStarted := make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseFirst) })
	t.Cleanup(release)
	var overtook bool
	port.MockExtensionPort.EXPECT().ExtensionPanelInput(mock.Anything, "todo", "todos", extproto.PanelKeyFromHost{Type: "panel_key", PanelID: "todos", Key: "rune", Text: "a"}).
		RunAndReturn(func(context.Context, string, string, extproto.PanelKeyFromHost) error {
			close(firstStarted)
			<-releaseFirst
			close(firstDone)
			return nil
		}).Once()
	port.MockExtensionPort.EXPECT().ExtensionPanelInput(mock.Anything, "todo", "todos", extproto.PanelKeyFromHost{Type: "panel_key", PanelID: "todos", Key: "rune", Text: "b"}).
		RunAndReturn(func(context.Context, string, string, extproto.PanelKeyFromHost) error {
			select {
			case <-firstDone:
			default:
				overtook = true
			}
			close(secondStarted)
			return nil
		}).Once()
	i.handleKey(context.Background(), tui.Key{Kind: tui.KeyRune, Rune: 'a'})
	waitSignal(t, firstStarted, "first ExtensionPanelInput")
	// The second key is enqueued while the first send is still blocked.
	i.handleKey(context.Background(), tui.Key{Kind: tui.KeyRune, Rune: 'b'})
	i.mu.Lock()
	tail := i.panelInputTail
	i.mu.Unlock()
	select {
	case <-secondStarted:
		t.Fatal("second panel key was sent before the first finished")
	default:
	}
	release()
	waitSignal(t, secondStarted, "second ExtensionPanelInput")
	waitSignal(t, tail, "panel input completion")
	require.False(t, overtook, "second panel key started before the first returned")
}

func TestExtensionInsertSubmitPreservesDraft(t *testing.T) {
	ctx := context.Background()
	port := sessiontest.NewPort(t)
	i := newQueuePortInteractive(t, port, session.Snapshot{Info: extCatalogInfo()}, InteractiveConfig{})
	i.ed.SetValue("draft")
	insert := func(submit bool) {
		require.False(t, i.handleSessionEvent(ctx, session.Event{Kind: session.EvExtInsert, Data: session.ExtInsertEvent{Text: "/cd /x", Submit: submit}}))
	}
	insert(false)
	require.Equal(t, "draft/cd /x", i.ed.Value())
	i.ed.SetValue("draft")
	called := make(chan struct{})
	port.MockWorkspacePort.EXPECT().ChangeCWD(mock.Anything, "/x").RunAndReturn(func(context.Context, string) error {
		close(called)
		return nil
	}).Once()
	insert(true)
	waitSignal(t, called, "ChangeCWD")
	require.Equal(t, "draft", i.ed.Value())
}

func TestExtensionSlashPreservesRawArgs(t *testing.T) {
	ctx := context.Background()
	for _, source := range []string{"typed", "extension"} {
		t.Run(source, func(t *testing.T) {
			port := sessiontest.NewPort(t)
			i := newQueuePortInteractive(t, port, session.Snapshot{Info: extCatalogInfo()}, InteractiveConfig{})
			const args = "  first  second\nthird\n"
			const text = "/deploy\n" + args
			called := make(chan struct{})
			port.MockExtensionPort.EXPECT().InvokeExtensionCommand(mock.Anything, "deploy", args).RunAndReturn(func(context.Context, string, string) error {
				close(called)
				return nil
			}).Once()
			if source == "typed" {
				i.ed.SetValue(text)
				require.False(t, i.handleSubmit(ctx))
				require.Empty(t, i.ed.Value())
			} else {
				require.False(t, i.handleSessionEvent(ctx, session.Event{Kind: session.EvExtInsert, Data: session.ExtInsertEvent{Text: text, Submit: true}}))
			}
			waitSignal(t, called, "InvokeExtensionCommand")
		})
	}
}

// Running residents keep the session busy, but Abort does not stop them, so a
// turn-cancelling command runs at once instead of parking.
func TestCancellingSlashRunsWhileOnlyResidentsRun(t *testing.T) {
	port := sessiontest.NewPort(t)
	client := newMockSessionClient(t)
	info := session.Info{ID: "s1", Run: session.RunStateRunning, Activity: session.Activity{Kind: session.ActivityKindWaitingResidents}}
	i := newQueuePortInteractive(t, port, session.Snapshot{Info: info}, InteractiveConfig{Client: client})
	cleared := make(chan struct{})
	client.EXPECT().Clear(mock.Anything, session.ID("s1")).RunAndReturn(func(context.Context, session.ID) (session.Info, error) {
		close(cleared)
		return session.Info{ID: "s2"}, nil
	}).Once()
	i.runSlash(context.Background(), "/clear")
	waitSignal(t, cleared, "Clear")
	require.Empty(t, i.pendingSlashes)
}

// A failed Abort leaves the turn running; the parked command is dropped and
// reported instead of firing later.
func TestCancellingSlashDroppedWhenAbortFails(t *testing.T) {
	port := sessiontest.NewPort(t)
	i := newQueuePortInteractive(t, port, session.Snapshot{Info: session.Info{ID: "s1", Run: session.RunStateRunning}}, InteractiveConfig{Client: newMockSessionClient(t)})
	port.MockTurnPort.EXPECT().Abort(mock.Anything).Return(errors.New("boom")).Once()
	i.runSlash(context.Background(), "/clear")
	require.Len(t, i.pendingSlashes, 1)
	runLoopCall(t, i)
	require.Empty(t, i.pendingSlashes)
	require.Equal(t, "abort: boom; command dropped", statusErrOf(i))
}

// A failed Abort drops only the commands parked before it; one parked later
// (with its own successful Abort) still runs. With nothing left to drop, the
// error is still shown.
func TestFailedAbortKeepsLaterParkedSlash(t *testing.T) {
	port := sessiontest.NewPort(t)
	i := newQueuePortInteractive(t, port, session.Snapshot{Info: session.Info{ID: "s1", Run: session.RunStateRunning}}, InteractiveConfig{Client: newMockSessionClient(t)})
	first, release := make(chan struct{}), make(chan struct{})
	port.MockTurnPort.EXPECT().Abort(mock.Anything).RunAndReturn(func(context.Context) error { close(first); <-release; return errors.New("boom") }).Once()
	i.runSlash(context.Background(), "/clear")
	waitSignal(t, first, "first Abort")
	second := make(chan struct{})
	port.MockTurnPort.EXPECT().Abort(mock.Anything).RunAndReturn(func(context.Context) error { close(second); return nil }).Once()
	i.runSlash(context.Background(), "/compact")
	waitSignal(t, second, "second Abort")
	close(release)
	runLoopCall(t, i)
	require.Len(t, i.pendingSlashes, 1)
	require.Equal(t, "/compact", i.pendingSlashes[0].cmd)

	// Esc empties the queue; a later failure then only reports.
	handled, _ := i.handleGlobalKey(context.Background(), tui.Key{Kind: tui.KeyEsc})
	require.True(t, handled)
	port.MockTurnPort.EXPECT().Abort(mock.Anything).Return(errors.New("late")).Once()
	i.runSlash(context.Background(), "/model")
	i.handleGlobalKey(context.Background(), tui.Key{Kind: tui.KeyEsc})
	runLoopCall(t, i)
	require.Equal(t, "abort: late", statusErrOf(i))
}

// Typing the same command twice while it is parked runs it once on idle.
func TestCancellingSlashParkedOnce(t *testing.T) {
	port := sessiontest.NewPort(t)
	i := newQueuePortInteractive(t, port, session.Snapshot{Info: session.Info{ID: "s1", Run: session.RunStateRunning}}, InteractiveConfig{Client: newMockSessionClient(t)})
	aborted := make(chan struct{}, 2)
	port.MockTurnPort.EXPECT().Abort(mock.Anything).RunAndReturn(func(context.Context) error { aborted <- struct{}{}; return nil }).Twice()
	i.runSlash(context.Background(), "/clear")
	i.runSlash(context.Background(), "/clear")
	require.Len(t, i.pendingSlashes, 1)
	for range 2 {
		select {
		case <-aborted:
		case <-time.After(5 * time.Second):
			t.Fatal("Abort was not called")
		}
	}
}

// Esc discards a parked command without touching the running turn.
func TestEscDiscardsParkedSlash(t *testing.T) {
	port := sessiontest.NewPort(t)
	i := newQueuePortInteractive(t, port, session.Snapshot{Info: session.Info{ID: "s1", Run: session.RunStateRunning}}, InteractiveConfig{Client: newMockSessionClient(t)})
	aborted := make(chan struct{})
	port.MockTurnPort.EXPECT().Abort(mock.Anything).RunAndReturn(func(context.Context) error { close(aborted); return nil }).Once()
	i.runSlash(context.Background(), "/clear")
	waitSignal(t, aborted, "Abort")
	handled, done := i.handleGlobalKey(context.Background(), tui.Key{Kind: tui.KeyEsc})
	require.True(t, handled)
	require.False(t, done)
	require.Empty(t, i.pendingSlashes)
	// Idle no longer runs the dropped /clear (no Clear expectation).
	require.False(t, i.handleSessionEvent(context.Background(), session.Event{Kind: session.EvInfo, Data: session.InfoEvent{Info: session.Info{ID: "s1", Run: session.RunStateIdle}}}))
}

func TestCancellingSlashWaitsForSessionIdle(t *testing.T) {
	ctx := context.Background()
	for _, source := range []string{"typed", "autocomplete", "switched"} {
		t.Run(source, func(t *testing.T) {
			port := sessiontest.NewPort(t)
			client := newMockSessionClient(t)
			i := newQueuePortInteractive(t, port, session.Snapshot{Info: session.Info{ID: "s1", Run: session.RunStateRunning}}, InteractiveConfig{Client: client})
			aborted := make(chan struct{})
			port.MockTurnPort.EXPECT().Abort(mock.Anything).RunAndReturn(func(context.Context) error {
				close(aborted)
				return nil
			}).Once()

			if source == "autocomplete" {
				i.ed.SetValue("/cle")
				i.refreshSuggesterLocked(i.ed.Value())
				handled, done := i.handleSlashSuggestKey(ctx, tui.Key{Kind: tui.KeyEnter})
				require.True(t, handled)
				require.False(t, done)
			} else {
				i.ed.SetValue("/clear")
				require.False(t, i.handleSubmit(ctx))
			}
			require.Empty(t, i.ed.Value())
			waitSignal(t, aborted, "Abort")
			require.Equal(t, cancellingSlashStatus, i.statusOK)
			// No Clear expectation exists while the session is busy.
			i.handleSessionEvent(ctx, session.Event{Kind: session.EvInfo, Data: session.InfoEvent{Info: session.Info{ID: "s1", Run: session.RunStateCompacting}}})
			require.Len(t, i.pendingSlashes, 1)

			if source == "switched" {
				next := sessiontest.NewPort(t)
				snap := session.Snapshot{Seq: 2, Info: session.Info{ID: "s2", Run: session.RunStateIdle}}
				next.MockStatePort.EXPECT().Snapshot(mock.Anything).Return(snap, nil).Once()
				expectPortSubscribe(next, make(chan session.Event), nil)
				require.NoError(t, i.SwitchSession(ctx, "s2", next))
				i.handleSessionEvent(ctx, session.Event{Kind: session.EvInfo, Data: session.InfoEvent{Info: snap.Info}})
				require.Empty(t, i.pendingSlashes)
				client.AssertNotCalled(t, "Clear", mock.Anything, mock.Anything)
				return
			}

			cleared := make(chan struct{})
			client.EXPECT().Clear(mock.Anything, session.ID("s1")).RunAndReturn(func(context.Context, session.ID) (session.Info, error) {
				close(cleared)
				return session.Info{ID: "s2"}, nil
			}).Once()
			require.False(t, i.handleSessionEvent(ctx, session.Event{Kind: session.EvInfo, Data: session.InfoEvent{Info: extCatalogInfo()}}))
			waitSignal(t, cleared, "Clear")
			require.Empty(t, i.pendingSlashes)
		})
	}
}
