package modes

import (
	"context"
	"errors"
	"testing"

	"github.com/bnema/zut/packages/agent/extproto"
	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/agent/session/sessionmocks"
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

// A catalogued extension command typed in the editor reaches the session.
func TestInteractivePortExtensionCommandRouted(t *testing.T) {
	port := sessionmocks.NewMockPort(t)
	events := make(chan session.Event, 4)
	port.EXPECT().Snapshot(mock.Anything).Return(session.Snapshot{Info: extCatalogInfo(session.ExtensionCommand{Name: "deploy", Description: "ship"})}, nil).Once()
	expectPortSubscribe(port, events, nil)
	called := make(chan struct{})
	port.EXPECT().InvokeExtensionCommand(mock.Anything, "deploy", "prod now").RunAndReturn(func(context.Context, string, string) error { close(called); return nil }).Once()
	r, term := startPortKeys(t, port)
	waitFor(t, "catalog", func() bool { return len(r.i.SessionInfo().ExtensionCommands) == 1 })
	term.send("/deploy prod now\r")
	waitSignal(t, called, "InvokeExtensionCommand")
}

// The runSlash path routes the same way and surfaces RPC errors.
func TestRunSlashExtensionCommandErrorToStatus(t *testing.T) {
	port := sessionmocks.NewMockPort(t)
	i := newQueuePortInteractive(t, port, session.Snapshot{Info: extCatalogInfo(session.ExtensionCommand{Name: "deploy"})}, InteractiveConfig{})
	port.EXPECT().InvokeExtensionCommand(mock.Anything, "deploy", "").Return(errors.New("boom")).Once()
	i.runSlash(context.Background(), "/deploy")
	waitFor(t, "status error", func() bool { return statusErrOf(i) == "extension /deploy: boom" })
}

// With a catalog, an unknown name fails locally without any RPC (the mock
// has no InvokeExtensionCommand expectation).
func TestUnknownCommandWithCatalogSkipsRPC(t *testing.T) {
	port := sessionmocks.NewMockPort(t)
	i := newQueuePortInteractive(t, port, session.Snapshot{Info: extCatalogInfo(session.ExtensionCommand{Name: "deploy"})}, InteractiveConfig{})
	i.runSlash(context.Background(), "/nope")
	require.Equal(t, "unknown command: /nope", statusErrOf(i))
	i.mu.Lock()
	i.ed.SetValue("/nope arg")
	i.mu.Unlock()
	i.handleSubmit(context.Background())
	require.Equal(t, "unknown command /nope — type /help to see the list", statusErrOf(i))
	port.AssertNotCalled(t, "InvokeExtensionCommand", mock.Anything, mock.Anything, mock.Anything)
}

// An older daemon sends no catalog: the client still tries the RPC and maps
// the session's unknown-command refusal to the usual status line.
func TestOldDaemonWithoutCatalogTriesRPC(t *testing.T) {
	port := sessionmocks.NewMockPort(t)
	i := newQueuePortInteractive(t, port, session.Snapshot{Info: session.Info{ID: "s1"}}, InteractiveConfig{})
	port.EXPECT().InvokeExtensionCommand(mock.Anything, "nope", "x").Return(errors.New("zut daemon: unknown extension command: nope")).Once()
	i.runSlash(context.Background(), "/nope x")
	waitFor(t, "unknown status", func() bool { return statusErrOf(i) == "unknown command: /nope" })

	port.EXPECT().InvokeExtensionCommand(mock.Anything, "legacy", "").Return(nil).Once()
	i.runSlash(context.Background(), "/legacy")
	port.EXPECT().InvokeExtensionCommand(mock.Anything, "legacy", "").Return(errors.New("timeout")).Once()
	i.runSlash(context.Background(), "/legacy")
	waitFor(t, "rpc error", func() bool { return statusErrOf(i) == "extension /legacy: timeout" })
}

// Completion lists the session catalog and follows InfoEvent replacements.
func TestSlashCompletionUsesSessionCatalog(t *testing.T) {
	port := sessionmocks.NewMockPort(t)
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
	i.OpenPanel("todo", extproto.PanelSpec{ID: "todos", Title: "Todos", Lines: []string{"one"}})
}

// Keys typed into a focused panel are forwarded through the session.
func TestExtensionPanelKeyForwarded(t *testing.T) {
	port := sessionmocks.NewMockPort(t)
	i := newQueuePortInteractive(t, port, session.Snapshot{Info: session.Info{ID: "s1"}}, InteractiveConfig{})
	openTestPanel(i)
	sent := make(chan extproto.PanelKeyFromHost, 2)
	port.EXPECT().ExtensionPanelInput(mock.Anything, "todo", "todos", mock.Anything).RunAndReturn(func(_ context.Context, _, _ string, k extproto.PanelKeyFromHost) error {
		sent <- k
		return nil
	}).Twice()
	i.handleKey(context.Background(), tui.Key{Kind: tui.KeyRune, Rune: 'j'})
	i.handleKey(context.Background(), tui.Key{Kind: tui.KeyEnter})
	require.Equal(t, extproto.PanelKeyFromHost{Type: "panel_key", PanelID: "todos", Key: "rune", Text: "j"}, <-sent)
	require.Equal(t, extproto.PanelKeyFromHost{Type: "panel_key", PanelID: "todos", Key: "enter"}, <-sent)
	require.True(t, i.extPanel.Active(), "keys must not close the panel")
}

// Escape asks the session to close the panel; the panel stays until the
// session publishes the close.
func TestExtensionPanelEscapeSendsClose(t *testing.T) {
	port := sessionmocks.NewMockPort(t)
	i := newQueuePortInteractive(t, port, session.Snapshot{Info: session.Info{ID: "s1"}}, InteractiveConfig{})
	openTestPanel(i)
	sent := make(chan struct{})
	port.EXPECT().ExtensionPanelInput(mock.Anything, "todo", "todos", extproto.PanelKeyFromHost{Type: "panel_close", PanelID: "todos"}).
		RunAndReturn(func(context.Context, string, string, extproto.PanelKeyFromHost) error { close(sent); return nil }).Once()
	i.handleKey(context.Background(), tui.Key{Kind: tui.KeyEsc})
	waitSignal(t, sent, "ExtensionPanelInput(panel_close)")
	require.True(t, i.extPanel.Active())
	i.handleSessionEvent(context.Background(), session.Event{Kind: session.EvExtPanel, Data: session.ExtPanelEvent{Op: "close", Panel: session.ExtPanel{Ext: "todo", Spec: extproto.PanelSpec{ID: "todos"}}}})
	require.False(t, i.extPanel.Active())
}

// A failed close RPC still closes the panel locally and reports the error.
func TestExtensionPanelCloseFailureClosesLocally(t *testing.T) {
	port := sessionmocks.NewMockPort(t)
	i := newQueuePortInteractive(t, port, session.Snapshot{Info: session.Info{ID: "s1"}}, InteractiveConfig{})
	openTestPanel(i)
	port.EXPECT().ExtensionPanelInput(mock.Anything, "todo", "todos", extproto.PanelKeyFromHost{Type: "panel_close", PanelID: "todos"}).Return(errors.New("gone")).Once()
	i.handleKey(context.Background(), tui.Key{Kind: tui.KeyCtrlC})
	runLoopCall(t, i)
	require.False(t, i.extPanel.Active())
	require.Equal(t, "extension panel todo: gone", statusErrOf(i))
}
