package modes

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bnema/zut/packages/agent/extproto"
	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/agent/session/sessionmocks"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/tui"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func btwPendingConfirm(id string, call core.ToolCallConfirmation) session.Event {
	return session.Event{Kind: session.EvPending, Data: session.PendingEvent{Pending: session.PendingRequest{ID: id, Kind: "confirm", Confirm: &call}}}
}

func TestBtwForkConfirmationAttachesDiffBeforeDecision(t *testing.T) {
	i := NewInteractive(InteractiveConfig{Theme: tui.Dark, Port: sessionmocks.NewMockPort(t)})
	i.toolCalls["call-1"] = &tui.ToolCallView{ID: "call-1", Name: "edit"}
	btw, dialog := i.btwDialog, i.confirmDialog
	fork := openBtwFork(t, btw, "edit it", i.invalidate)
	answered := make(chan core.ConfirmDecision, 1)
	fork.port.EXPECT().AnswerConfirmation(mock.Anything, "c1", mock.Anything).RunAndReturn(func(_ context.Context, _ string, d core.ConfirmDecision) error {
		answered <- d
		return nil
	}).Once()
	fork.agent(core.EvToolUseStart{ID: "call-1", Name: "edit"})
	fork.events <- btwPendingConfirm("c1", core.ToolCallConfirmation{ID: "call-1", Name: "edit", Summary: "sample.go", Content: "-old\n+new\n"})

	require.Eventually(t, dialog.Active, 5*time.Second, time.Millisecond, "confirmation dialog did not open")
	i.mu.Lock()
	mainPreview := i.toolCalls["call-1"].Preview
	i.mu.Unlock()
	if mainPreview != "" {
		t.Fatalf("main tool preview = %q, want side-chat confirmation to leave it untouched", mainPreview)
	}
	btw.mu.Lock()
	btwPreview := btw.turns[0].Tools[0].Preview
	btw.mu.Unlock()
	if btwPreview != "-old\n+new\n" {
		t.Fatalf("/btw tool preview = %q", btwPreview)
	}
	combined := strings.Join(renderBtwConfirmation(tui.Dark, 80, btw, dialog), "\n")
	for _, want := range []string{"btw - side chat", "old", "new", "confirm tool call"} {
		if !strings.Contains(combined, want) {
			t.Fatalf("combined /btw confirmation missing %q:\n%s", want, combined)
		}
	}

	dialog.HandleKey(tui.Key{Kind: tui.KeyEnter})
	select {
	case got := <-answered:
		if !got.Allow {
			t.Fatalf("confirmation decision = %+v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("confirmation was not answered through the fork")
	}
	fork.agent(core.EvDone{})
	waitBtwIdle(t, btw)
}

func TestBtwForkConfirmationRejectsClosedSideChatGeneration(t *testing.T) {
	i := NewInteractive(InteractiveConfig{Theme: tui.Dark, Port: sessionmocks.NewMockPort(t)})
	d := i.btwDialog
	openBtwFork(t, d, "", nil)
	d.mu.Lock()
	rem, generation := d.remote, d.generation
	d.mu.Unlock()
	d.Close()

	// A request from the closed fork never reaches the main dialog.
	d.handleRemotePending(rem, generation, btwPendingConfirm("c1", core.ToolCallConfirmation{ID: "call-1", Name: "edit"}))
	if i.confirmDialog.Active() {
		t.Fatal("stale side-chat confirmation activated the main dialog")
	}
}

func TestBtwCloseCancelsSideChatConfirmation(t *testing.T) {
	i := NewInteractive(InteractiveConfig{Theme: tui.Dark, Port: sessionmocks.NewMockPort(t)})
	d := i.btwDialog
	mainResp := make(chan core.ConfirmDecision, 1)
	i.confirmDialog.Enqueue(&confirmRequest{toolName: "main", resp: mainResp})
	fork := openBtwFork(t, d, "", nil)
	fork.events <- btwPendingConfirm("c1", core.ToolCallConfirmation{ID: "call-1", Name: "edit"})
	require.Eventually(t, func() bool {
		i.confirmDialog.mu.Lock()
		defer i.confirmDialog.mu.Unlock()
		return len(i.confirmDialog.pending) == 2
	}, 5*time.Second, time.Millisecond, "side-chat confirmation did not enter the queue")

	// The strict fork port has no AnswerConfirmation expectation: closing
	// retracts the prompt without answering it through the fork.
	d.Close()
	i.confirmDialog.mu.Lock()
	pending := append([]*confirmRequest(nil), i.confirmDialog.pending...)
	i.confirmDialog.mu.Unlock()
	if len(pending) != 1 || pending[0].toolName != "main" {
		t.Fatalf("pending after /btw close = %d, want only the main confirmation", len(pending))
	}
	select {
	case decision := <-mainResp:
		t.Fatalf("closing /btw answered the main confirmation: %+v", decision)
	default:
	}
}

func newConfirmationInputInteractive(t *testing.T) *Interactive {
	t.Helper()
	// /btw forks the attached session; the fork itself is not under test.
	client := newMockSessionClient(t)
	client.EXPECT().Create(mock.Anything, mock.Anything).Return(session.Info{}, errors.New("fork not under test")).Maybe()
	i := NewInteractive(InteractiveConfig{
		Theme:    tui.Dark,
		Terminal: tui.NewProcTerm(),
		Port:     sessionmocks.NewMockPort(t),
		Client:   client,
	})
	i.portInfo.SessionPath = filepath.Join(t.TempDir(), "s.jsonl")
	return i
}

func enqueueConfirmation(i *Interactive) <-chan core.ConfirmDecision {
	resp := make(chan core.ConfirmDecision, 1)
	i.confirmDialog.Enqueue(&confirmRequest{toolName: "bash", preview: "pwd", resp: resp})
	return resp
}

func TestConfirmDialogSlashOpensBtwBeforeDecision(t *testing.T) {
	i := newConfirmationInputInteractive(t)
	resp := enqueueConfirmation(i)

	i.handleKey(context.Background(), tui.Key{Kind: tui.KeyRune, Rune: '/'})
	if got := i.ed.Value(); got != "/" {
		t.Fatalf("editor = %q, want slash command input", got)
	}
	if i.confirmDialog.Focused() {
		t.Fatal("confirmation retained focus after slash")
	}

	i.ed.SetValue("/btw")
	i.handleKey(context.Background(), tui.Key{Kind: tui.KeyEnter})
	if !i.btwDialog.Active() {
		t.Fatal("/btw did not open while confirmation was pending")
	}
	if i.confirmDialog.Focused() {
		t.Fatal("confirmation stole focus from /btw")
	}
	select {
	case decision := <-resp:
		t.Fatalf("/btw unexpectedly answered confirmation: %+v", decision)
	default:
	}

	i.handleKey(context.Background(), tui.Key{Kind: tui.KeyRune, Rune: 'x'})
	i.btwDialog.mu.Lock()
	btwInput := i.btwDialog.editor.Value()
	i.btwDialog.mu.Unlock()
	if btwInput != "x" {
		t.Fatalf("/btw editor = %q, want %q", btwInput, "x")
	}

	i.handleKey(context.Background(), tui.Key{Kind: tui.KeyEsc})
	if i.btwDialog.Active() {
		t.Fatal("esc did not close /btw")
	}
	if !i.confirmDialog.Focused() {
		t.Fatal("closing /btw did not restore confirmation focus")
	}
}

func TestConfirmDialogPrioritizesSideChatToolAndReturnsToSideChat(t *testing.T) {
	dialog := newConfirmDialog()
	mainResp := make(chan core.ConfirmDecision, 1)
	sideResp := make(chan core.ConfirmDecision, 1)
	dialog.Enqueue(&confirmRequest{toolName: "main", resp: mainResp})
	dialog.Blur()
	dialog.Enqueue(&confirmRequest{toolName: "side", resp: sideResp, returnToChild: true})

	dialog.mu.Lock()
	first := dialog.pending[0].toolName
	dialog.mu.Unlock()
	if first != "side" {
		t.Fatalf("first confirmation = %q, want side-chat tool", first)
	}
	if !dialog.Focused() {
		t.Fatal("side-chat tool confirmation did not take focus")
	}

	dialog.HandleKey(tui.Key{Kind: tui.KeyEnter})
	select {
	case decision := <-sideResp:
		if !decision.Allow {
			t.Fatalf("side-chat decision = %+v", decision)
		}
	default:
		t.Fatal("side-chat confirmation was not resolved")
	}
	if !dialog.Active() {
		t.Fatal("main confirmation was lost")
	}
	if dialog.Focused() {
		t.Fatal("main confirmation stole focus after side-chat tool decision")
	}
	select {
	case decision := <-mainResp:
		t.Fatalf("main confirmation was unexpectedly resolved: %+v", decision)
	default:
	}
}

func TestConfirmDialogEscCancelsSlashInputOnly(t *testing.T) {
	i := newConfirmationInputInteractive(t)
	resp := enqueueConfirmation(i)

	i.handleKey(context.Background(), tui.Key{Kind: tui.KeyRune, Rune: '/'})
	i.handleKey(context.Background(), tui.Key{Kind: tui.KeyRune, Rune: 'h'})
	i.handleKey(context.Background(), tui.Key{Kind: tui.KeyEsc})

	if !i.ed.IsEmpty() {
		t.Fatalf("editor was not cleared: %q", i.ed.Value())
	}
	if !i.confirmDialog.Focused() {
		t.Fatal("esc did not return focus to confirmation")
	}
	select {
	case decision := <-resp:
		t.Fatalf("esc from slash input answered confirmation: %+v", decision)
	default:
	}
}

func TestConfirmDialogHelpEscDismissesHelpOnly(t *testing.T) {
	i := newConfirmationInputInteractive(t)
	resp := enqueueConfirmation(i)

	i.handleKey(context.Background(), tui.Key{Kind: tui.KeyRune, Rune: '/'})
	i.ed.SetValue("/help")
	i.handleKey(context.Background(), tui.Key{Kind: tui.KeyEnter})

	if len(i.helpBlock) == 0 {
		t.Fatal("/help did not open while confirmation was pending")
	}
	if i.confirmDialog.Focused() {
		t.Fatal("confirmation stole focus from /help")
	}

	i.handleKey(context.Background(), tui.Key{Kind: tui.KeyEsc})

	if len(i.helpBlock) != 0 {
		t.Fatal("esc did not dismiss /help")
	}
	if !i.confirmDialog.Focused() {
		t.Fatal("dismissing /help did not restore confirmation focus")
	}
	select {
	case decision := <-resp:
		t.Fatalf("esc from /help answered confirmation: %+v", decision)
	default:
	}
}

func TestConfirmDialogExtensionNoteEscDismissesNoteOnly(t *testing.T) {
	i := newConfirmationInputInteractive(t)
	resp := enqueueConfirmation(i)

	i.Display("example", "command output")
	if len(i.extNotes) == 0 {
		t.Fatal("extension note was not displayed")
	}
	if i.confirmDialog.Focused() {
		t.Fatal("confirmation retained focus over extension note")
	}

	i.handleKey(context.Background(), tui.Key{Kind: tui.KeyEsc})

	if len(i.extNotes) != 0 {
		t.Fatal("esc did not dismiss extension note")
	}
	if !i.confirmDialog.Focused() {
		t.Fatal("dismissing extension note did not restore confirmation focus")
	}
	select {
	case decision := <-resp:
		t.Fatalf("esc from extension note answered confirmation: %+v", decision)
	default:
	}
}

func TestConfirmDialogExtensionPanelTakesAndReturnsFocus(t *testing.T) {
	i := newConfirmationInputInteractive(t)
	resp := enqueueConfirmation(i)

	i.OpenPanel("todo", extproto.PanelSpec{ID: "todos", Title: "Todos", Lines: []string{"one"}})
	if !i.extPanel.Active() {
		t.Fatal("extension panel did not open")
	}
	if i.confirmDialog.Focused() {
		t.Fatal("confirmation retained focus over extension panel")
	}

	sent := make(chan struct{})
	i.port.(*sessionmocks.MockPort).EXPECT().ExtensionPanelInput(mock.Anything, "todo", "todos", extproto.PanelKeyFromHost{Type: "panel_close", PanelID: "todos"}).
		RunAndReturn(func(context.Context, string, string, extproto.PanelKeyFromHost) error { close(sent); return nil }).Once()
	i.handleKey(context.Background(), tui.Key{Kind: tui.KeyEsc})
	waitSignal(t, sent, "ExtensionPanelInput(panel_close)")
	// The session closes the panel and publishes the close.
	i.handleSessionEvent(context.Background(), session.Event{Kind: session.EvExtPanel, Data: session.ExtPanelEvent{Op: "close", Panel: session.ExtPanel{Ext: "todo", Spec: extproto.PanelSpec{ID: "todos"}}}})
	if i.extPanel.Active() {
		t.Fatal("esc did not close extension panel")
	}
	if !i.confirmDialog.Focused() {
		t.Fatal("closing extension panel did not restore confirmation focus")
	}
	select {
	case decision := <-resp:
		t.Fatalf("extension panel answered confirmation: %+v", decision)
	default:
	}
}

func TestCancellingSlashDrainsPendingConfirmation(t *testing.T) {
	i := newConfirmationInputInteractive(t)
	resp := enqueueConfirmation(i)
	i.busy = true
	cancelled := make(chan struct{})
	i.cancelTurn = func() { close(cancelled) }
	aborted := make(chan struct{})
	i.port.(*sessionmocks.MockPort).EXPECT().Abort(mock.Anything).RunAndReturn(func(context.Context) error {
		close(aborted)
		return nil
	}).Once()

	i.runSlash(context.Background(), "/clear")
	waitSignal(t, cancelled, "local shell cancellation")
	waitSignal(t, aborted, "Abort")

	if i.confirmDialog.Active() {
		t.Fatal("confirmation remained active after turn cancellation")
	}
	select {
	case decision := <-resp:
		if decision.Allow || decision.Reason != "turn cancelled" {
			t.Fatalf("cancellation decision = %+v", decision)
		}
	default:
		t.Fatal("pending confirmation was not resolved")
	}
}

func TestConfirmDialogAllowsToolExpansion(t *testing.T) {
	resp := make(chan core.ConfirmDecision, 1)
	dialog := newConfirmDialog()
	dialog.Enqueue(&confirmRequest{
		toolName: "edit",
		preview:  "large edit",
		resp:     resp,
	})
	// Live write/edit bodies use a fixed tail window; a long bash
	// command is the live body that still collapses behind ctrl+o.
	args, err := json.Marshal(map[string]any{
		"command": strings.Repeat("echo value\n", 20),
	})
	if err != nil {
		t.Fatal(err)
	}
	view := &tui.View{
		ToolCalls: []tui.ToolCallView{{
			ID:         "call-1",
			Name:       "bash",
			RawJSONBuf: string(args),
		}},
	}
	i := &Interactive{
		view:          view,
		confirmDialog: dialog,
		dirty:         make(chan struct{}, 1),
	}
	if rendered := strings.Join(view.Build(80), "\n"); !strings.Contains(rendered, "ctrl+o to expand") {
		t.Fatalf("test preview was not initially collapsed:\n%s", rendered)
	}

	i.handleKey(context.Background(), tui.Key{Kind: tui.KeyCtrlO})

	if !i.view.ExpandAll {
		t.Fatal("ctrl+o did not expand tool previews while confirmation was active")
	}
	if rendered := strings.Join(view.Build(80), "\n"); strings.Contains(rendered, "ctrl+o to expand") {
		t.Fatalf("live bash preview remained collapsed after ctrl+o:\n%s", rendered)
	}
	if !dialog.Active() {
		t.Fatal("ctrl+o closed the confirmation dialog")
	}
	select {
	case decision := <-resp:
		t.Fatalf("ctrl+o unexpectedly answered confirmation: %+v", decision)
	default:
	}

	i.handleKey(context.Background(), tui.Key{Kind: tui.KeyCtrlO})
	if i.view.ExpandAll {
		t.Fatal("second ctrl+o did not collapse tool previews during confirmation")
	}
	if rendered := strings.Join(view.Build(80), "\n"); !strings.Contains(rendered, "ctrl+o to expand") {
		t.Fatalf("live edit preview remained expanded after second ctrl+o:\n%s", rendered)
	}
	if !dialog.Active() {
		t.Fatal("second ctrl+o closed the confirmation dialog")
	}
}
