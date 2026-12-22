package modes

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/agent/session/sessionmocks"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/tui"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// btwFork is the mocked forked daemon session behind a /btw dialog.
type btwFork struct {
	port      *sessionmocks.MockPort
	events    chan session.Event
	submitted chan session.Input
	released  chan struct{}
	updated   chan struct{}
}

// openBtwFork opens d on a mocked fork and waits until it is attached. A
// non-empty seed must reach the fork's Submit. Cleanup closes the dialog and
// waits for the fork to be released.
func openBtwFork(t *testing.T, d *btwDialog, seed string, invalidate func()) *btwFork {
	t.Helper()
	client := newMockSessionClient(t)
	f := &btwFork{
		port:      sessionmocks.NewMockPort(t),
		events:    make(chan session.Event, 16),
		submitted: make(chan session.Input, 1),
		released:  make(chan struct{}),
		updated:   make(chan struct{}, 1),
	}
	spec := session.CreateSpec{CWD: "/w", Headless: true, NoAdvisor: true}
	client.EXPECT().Create(mock.Anything, spec).Return(session.Info{ID: "b1"}, nil).Once()
	client.EXPECT().Attach(mock.Anything, session.ID("b1")).Return(f.port, nil).Once()
	f.port.EXPECT().Subscribe(mock.Anything, mock.Anything).Return((<-chan session.Event)(f.events), nil).Once()
	if seed != "" {
		f.port.EXPECT().Submit(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, in session.Input) error {
			f.submitted <- in
			return nil
		}).Once()
	}
	client.EXPECT().Close(mock.Anything, session.ID("b1"), btwRemoteCloseReason).RunAndReturn(func(context.Context, session.ID, string) error {
		close(f.released)
		return nil
	}).Once()
	t.Cleanup(func() {
		d.Close()
		close(f.events)
		waitSignal(t, f.released, "Close(forked session)")
	})

	d.OpenPort(tui.Dark, client, spec, 5*time.Second, t.TempDir(), seed, true, func() {
		if invalidate != nil {
			invalidate()
		}
		select {
		case f.updated <- struct{}{}:
		default:
		}
	})
	f.waitUpdate(t, "fork attachment", func() bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		return d.remote != nil && d.remote.port != nil
	})
	if seed != "" {
		select {
		case in := <-f.submitted:
			require.Equal(t, seed, in.Text)
		case <-time.After(5 * time.Second):
			t.Fatal("seed was not submitted to the forked session")
		}
	}
	return f
}

// agent sends one agent event on the fork's stream.
func (f *btwFork) agent(ev core.AgentEvent) {
	f.events <- session.Event{Kind: session.EvAgent, Agent: ev}
}

// echoToolTurn streams one completed echo tool call followed by a reply.
func (f *btwFork) echoToolTurn(result core.ToolResult) {
	args := json.RawMessage(`{"text":"hello"}`)
	f.agent(core.EvToolUseStart{ID: "tool-1", Name: "echo"})
	f.agent(core.EvToolUseArgs{ID: "tool-1", Delta: string(args)})
	f.agent(core.EvToolUseEnd{ID: "tool-1"})
	f.agent(core.EvToolCall{ID: "tool-1", Name: "echo", Args: args})
	f.agent(core.EvToolResult{ID: "tool-1", Result: result})
	f.agent(core.EvTextDelta{Delta: "tool finished"})
	f.agent(core.EvDone{})
}

// waitUpdate checks the condition after each notification from the real
// attach/event paths. Coalescing notifications is safe: state is already applied.
func (f *btwFork) waitUpdate(t *testing.T, what string, ready func() bool) {
	t.Helper()
	timeout := time.NewTimer(5 * time.Second)
	defer timeout.Stop()
	for !ready() {
		select {
		case <-f.updated:
		case <-timeout.C:
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func (f *btwFork) waitIdle(t *testing.T, d *btwDialog) {
	t.Helper()
	f.waitUpdate(t, "fork turn completion", func() bool { return !d.Loading() })
}

func echoResult() core.ToolResult {
	return core.ToolResult{Content: []provider.Content{provider.TextBlock{Text: "hello"}}}
}

func TestBtwToolExpansionUsesSideChatView(t *testing.T) {
	result := strings.Repeat("output line\n", tui.ToolCollapseLines+10)
	d := &btwDialog{
		active:   true,
		toolView: &tui.View{Theme: tui.Dark},
		turns: []btwTurn{{
			User: "show output",
			Tools: []tui.ToolCallView{{
				ID: "tool-1", Name: "bash", Result: result, Done: true,
			}},
		}},
		editor: tui.NewEditor(""),
	}

	if rendered := strings.Join(d.Render(tui.Dark, 80), "\n"); !strings.Contains(rendered, "ctrl+o to expand") {
		t.Fatalf("long /btw tool result was not initially collapsed:\n%s", rendered)
	}
	d.ToggleToolExpansion()
	if rendered := strings.Join(d.Render(tui.Dark, 80), "\n"); strings.Contains(rendered, "ctrl+o to expand") {
		t.Fatalf("long /btw tool result remained collapsed after expansion:\n%s", rendered)
	}
}

func TestBtwCtrlOTogglesSideViewDuringConfirmation(t *testing.T) {
	resp := make(chan core.ConfirmDecision, 1)
	confirm := newConfirmDialog()
	confirm.Enqueue(&confirmRequest{toolName: "bash", resp: resp})
	btw := &btwDialog{active: true, toolView: &tui.View{}}
	i := &Interactive{
		view:          &tui.View{},
		btwDialog:     btw,
		confirmDialog: confirm,
		dirty:         make(chan struct{}, 1),
	}

	i.handleKey(context.Background(), tui.Key{Kind: tui.KeyCtrlO})
	if !btw.toolView.ExpandAll {
		t.Fatal("ctrl+o did not expand /btw tool output during confirmation")
	}
	if i.view.ExpandAll {
		t.Fatal("ctrl+o expanded the main view instead of the active /btw view")
	}
	if !confirm.Active() {
		t.Fatal("ctrl+o closed the confirmation dialog")
	}
	select {
	case decision := <-resp:
		t.Fatalf("ctrl+o unexpectedly answered confirmation: %+v", decision)
	default:
	}
}

func TestBtwDialogRendersForkToolTurn(t *testing.T) {
	d := newBtwDialog()
	fork := openBtwFork(t, d, "use the echo tool", nil)
	fork.echoToolTurn(echoResult())
	fork.waitIdle(t, d)

	d.mu.Lock()
	if len(d.turns) != 1 {
		t.Fatalf("side-chat turns = %d, want 1", len(d.turns))
	}
	turn := d.turns[0]
	if turn.Assistant != "tool finished" {
		t.Fatalf("assistant = %q, want %q", turn.Assistant, "tool finished")
	}
	if len(turn.Tools) != 1 || !turn.Tools[0].Done || turn.Tools[0].Error {
		t.Fatalf("rendered tool state = %#v, want one successful completed tool", turn.Tools)
	}
	d.mu.Unlock()

	const paneWidth = 62
	rows := d.Render(tui.Dark, paneWidth)
	rendered := strings.Join(rows, "\n")
	plain := stripANSIBytes(rendered)
	if !strings.Contains(plain, "▌ echo") || strings.ContainsAny(plain, "┌└│") {
		t.Fatalf("/btw did not use the standard flat tool renderer:\n%s", rendered)
	}
	toolRow := -1
	for idx, row := range rows {
		if strings.Contains(stripANSIBytes(row), "▌ echo") {
			toolRow = idx
			break
		}
	}
	if toolRow < 1 || rows[toolRow-1] != "" {
		t.Fatalf("/btw tool header is not separated from the user bubble by a blank row:\n%s", rendered)
	}
	if cursorRow, _ := d.CursorPos(paneWidth); cursorRow != len(rows)-3 {
		t.Fatalf("cursor row = %d, want editor row %d after tool spacing change", cursorRow, len(rows)-3)
	}
}

func TestBtwActivityRendersFactDrivenLabel(t *testing.T) {
	d := &btwDialog{
		active:   true,
		loading:  true,
		theme:    tui.Dark,
		toolView: &tui.View{Theme: tui.Dark},
		spin:     newSpinner(tui.Dark),
		activity: newAgentActivity("anthropic", "claude-test"),
	}
	d.spin.Start()
	d.activity.apply(core.EvRequestStarted{Provider: "anthropic", Model: "claude-test", Scope: core.RetryScopeProvider, Attempt: 1, MaxAttempts: 3})

	rendered := strings.Join(d.Render(tui.Dark, 80), "\n")
	if !strings.Contains(rendered, "Sending request to anthropic") {
		t.Fatalf("/btw activity = %q, want factual request label", rendered)
	}
	if strings.Contains(rendered, "reticulating splines") || strings.Contains(rendered, "thinking") {
		t.Fatalf("/btw activity retained random spinner wording: %q", rendered)
	}
}

func TestBtwDialogIgnoresCallbacksFromPreviousGeneration(t *testing.T) {
	d := &btwDialog{
		active:     true,
		loading:    true,
		generation: 2,
		turns:      []btwTurn{{User: "new question"}},
		activity:   newAgentActivity("provider", "model"),
	}

	d.handleAgentEvent(0, 1, core.EvTextDelta{Delta: "stale response"})
	d.completeTurn(0, 1, "stale error")

	d.mu.Lock()
	defer d.mu.Unlock()
	if d.turns[0].Assistant != "" || d.turns[0].Err != "" {
		t.Fatalf("stale callback changed reopened turn: %#v", d.turns[0])
	}
	if !d.loading {
		t.Fatal("stale completion cleared the reopened dialog loading state")
	}
}

func TestBtwForkConfirmationTakesPriorityAndAnswersThroughFork(t *testing.T) {
	i := NewInteractive(InteractiveConfig{Theme: tui.Dark, Port: sessionmocks.NewMockPort(t)})
	d := i.btwDialog
	mainResp := make(chan core.ConfirmDecision, 1)
	i.confirmDialog.Enqueue(&confirmRequest{toolName: "main", resp: mainResp})
	i.confirmDialog.Blur()
	fork := openBtwFork(t, d, "use the echo tool", i.invalidate)
	answered := make(chan core.ConfirmDecision, 1)
	fork.port.EXPECT().AnswerConfirmation(mock.Anything, "c1", mock.Anything).RunAndReturn(func(_ context.Context, _ string, dec core.ConfirmDecision) error {
		answered <- dec
		return nil
	}).Once()

	fork.agent(core.EvToolUseStart{ID: "tool-1", Name: "echo"})
	fork.events <- session.Event{Kind: session.EvPending, Data: session.PendingEvent{Pending: session.PendingRequest{
		ID: "c1", Kind: "confirm", Confirm: &core.ToolCallConfirmation{ID: "tool-1", Name: "echo", Summary: "hello"},
	}}}
	sideConfirmationFirst := func() bool {
		i.confirmDialog.mu.Lock()
		defer i.confirmDialog.mu.Unlock()
		return len(i.confirmDialog.pending) > 0 && i.confirmDialog.pending[0].toolName == "echo"
	}
	fork.waitUpdate(t, "fork confirmation priority", sideConfirmationFirst)
	if !i.confirmDialog.Focused() {
		t.Fatal("fork confirmation did not focus the prioritized dialog")
	}

	d.mu.Lock()
	if len(d.turns) != 1 || len(d.turns[0].Tools) != 1 {
		d.mu.Unlock()
		t.Fatalf("side-chat tool state = %#v, want one live tool", d.turns)
	}
	if got, want := d.turns[0].Tools[0].Args, "hello"; got != want {
		d.mu.Unlock()
		t.Fatalf("side-chat confirmation summary = %q, want %q", got, want)
	}
	if got, want := d.activity.label(), "Waiting for approval: echo"; got != want {
		d.mu.Unlock()
		t.Fatalf("side-chat activity = %q, want %q", got, want)
	}
	d.mu.Unlock()

	i.confirmDialog.HandleKey(tui.Key{Kind: tui.KeyEnter})
	select {
	case dec := <-answered:
		require.True(t, dec.Allow)
	case <-time.After(5 * time.Second):
		t.Fatal("fork confirmation was not answered through the fork's port")
	}
	if i.confirmDialog.Focused() {
		t.Fatal("main confirmation regained focus instead of returning input to /btw")
	}
	i.confirmDialog.CancelAll("test complete")
	select {
	case <-mainResp:
	default:
		t.Fatal("main confirmation was not retained after resolving the side-chat call")
	}
	fork.agent(core.EvDone{})
	fork.waitIdle(t, d)
}

func TestBtwToolCallReplacesInvalidStreamedArgs(t *testing.T) {
	d := &btwDialog{
		active:     true,
		loading:    true,
		generation: 1,
		turns:      []btwTurn{{User: "q"}},
		activity:   newAgentActivity("provider", "model"),
	}
	args := json.RawMessage(`{"command":"pwd"}`)
	d.handleAgentEvent(0, 1, core.EvToolUseStart{ID: "t1", Name: "bash"})
	d.handleAgentEvent(0, 1, core.EvToolUseArgs{ID: "t1", Delta: `{"command":"pw`})
	d.handleAgentEvent(0, 1, core.EvToolCall{ID: "t1", Name: "bash", Args: args})

	d.mu.Lock()
	defer d.mu.Unlock()
	require.Len(t, d.turns[0].Tools, 1)
	require.JSONEq(t, string(args), d.turns[0].Tools[0].RawJSONBuf)
}

func TestBtwInterruptedCodemodeStopsClock(t *testing.T) {
	d := &btwDialog{active: true, loading: true, generation: 1, turns: []btwTurn{{User: "q"}}}
	d.handleAgentEvent(0, 1, core.EvToolCall{ID: "p", Name: "codemode", Args: []byte(`{"title":"t","code":"x"}`)})
	d.handleAgentEvent(0, 1, core.EvToolExecutionStarted{ID: "p", Name: "codemode"})
	d.handleAgentEvent(0, 1, core.EvNestedToolStarted{ID: "p/1", ParentID: "p", Name: "bash", Target: "make"})
	if tool := d.turns[0].Tools[0]; len(tool.Running) != 1 || tool.StartedAt.IsZero() {
		t.Fatalf("live step not shown: %+v", tool)
	}
	d.completeTurn(0, 1, "interrupted")
	if tool := d.turns[0].Tools[0]; len(tool.Running) != 0 || !tool.StartedAt.IsZero() || len(d.nested) != 0 {
		t.Fatalf("interrupted tool still running: %+v, nested %v", tool, d.nested)
	}
}
