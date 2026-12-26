package modes

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/mattn/go-runewidth"

	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/agent/session/sessiontest"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/tui"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// btwFork is the mocked forked daemon session behind a /btw dialog.
type btwFork struct {
	port      *sessiontest.Port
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
		port:      sessiontest.NewPort(t),
		events:    make(chan session.Event, 16),
		submitted: make(chan session.Input, 1),
		released:  make(chan struct{}),
		updated:   make(chan struct{}, 1),
	}
	spec := session.CreateSpec{CWD: "/w", Headless: true, NoAdvisor: true}
	client.EXPECT().Create(mock.Anything, spec).Return(session.Info{ID: "b1"}, nil).Once()
	client.EXPECT().Attach(mock.Anything, session.ID("b1")).Return(f.port, nil).Once()
	f.port.MockStatePort.EXPECT().Subscribe(mock.Anything, mock.Anything).Return((<-chan session.Event)(f.events), nil).Once()
	if seed != "" {
		f.port.MockTurnPort.EXPECT().Submit(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, in session.Input) error {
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

func TestBtwDialogBlockSpacingAndCursor(t *testing.T) {
	tool := tui.ToolCallView{ID: "tool", Name: "bash", Args: "printf hello", RawJSONBuf: `{"command":"printf hello"}`, Result: "hello\n", Done: true}
	spin := newSpinner(tui.Dark)
	spin.Start()
	tests := []struct {
		name        string
		turns       []btwTurn
		note        string
		loading     bool
		spin        *spinner
		editorValue string
		cursorRow   int
		cursorCol   int
	}{
		{name: "empty dialog"},
		{name: "tool only", turns: []btwTurn{{User: "question", Tools: []tui.ToolCallView{tool}}}},
		{name: "tool then spinner", turns: []btwTurn{{User: "question", Tools: []tui.ToolCallView{tool}}}, loading: true, spin: spin},
		{name: "tool then next turn", turns: []btwTurn{{User: "question", Tools: []tui.ToolCallView{tool}}, {User: "next"}}},
		{name: "tool then error", turns: []btwTurn{{User: "question", Tools: []tui.ToolCallView{tool}, Err: "failed"}}},
		{name: "tool then assistant then error", turns: []btwTurn{{User: "question", Tools: []tui.ToolCallView{tool}, Assistant: "partial", Err: "failed"}}},
		{name: "note above existing turns", turns: []btwTurn{{User: "question", Tools: []tui.ToolCallView{tool}}}, note: "private note"},
		{
			name: "wrapping multiline note and wrapped editor cursor", turns: []btwTurn{{User: "question", Tools: []tui.ToolCallView{tool}}},
			note:        "first line of a private note that wraps across several rows\nsecond line of the note",
			editorValue: "first editor line that wraps at this narrow width\nsecond editor line with the cursor at its end",
			cursorRow:   1, cursorCol: len("second editor line with the cursor at its end"),
		},
		{name: "loading without spinner", turns: []btwTurn{{User: "question", Tools: []tui.ToolCallView{tool}}}, loading: true},
		{name: "parallel tools", turns: []btwTurn{{User: "question", Tools: []tui.ToolCallView{tool, {ID: "tool-2", Name: "bash", Args: "printf again", RawJSONBuf: `{"command":"printf again"}`, Result: "again\n", Done: true}}}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := &btwDialog{
				active: true, theme: tui.Dark, toolView: &tui.View{Theme: tui.Dark},
				editor: tui.NewEditor(""), turns: tt.turns, note: tt.note,
				loading: tt.loading, spin: tt.spin,
			}
			width := 80
			if tt.editorValue != "" {
				width = 40
			}
			d.editor.SetValue(tt.editorValue)
			d.editor.CursorR = tt.cursorRow
			d.editor.CursorC = tt.cursorCol
			rows := padDialogFrame(d.Render(tui.Dark, width))
			for idx := 1; idx < len(rows); idx++ {
				if btwBlankRow(rows[idx]) && btwBlankRow(rows[idx-1]) {
					t.Fatalf("consecutive blank rows at %d:\n%q", idx, rows)
				}
				// Bubbles and tool headers start right after a separator.
				plain := stripANSIBytes(rows[idx])
				bubbleTop := strings.TrimSpace(plain) == "▌" && idx+1 < len(rows) && strings.Contains(stripANSIBytes(rows[idx+1]), "▌ question")
				if (bubbleTop || strings.Contains(plain, "▌ bash printf")) && !btwBlankRow(rows[idx-1]) {
					t.Fatalf("block at %d has no blank row above it:\n%q", idx, rows)
				}
			}
			cursorRow, cursorCol := d.CursorPos(width)
			d.configureEditorLocked(tui.Dark)
			editorRows, editorVisualRow, editorVisualCol := d.editor.Render(width - 2)
			editorRow := -1
			for idx := 0; idx+len(editorRows) <= len(rows); idx++ {
				matched := true
				for editorIdx, editorLine := range editorRows {
					if rows[idx+editorIdx] != "  "+editorLine {
						matched = false
						break
					}
				}
				if matched {
					editorRow = idx
					break
				}
			}
			if editorRow < 0 {
				t.Fatalf("editor rows not found in real padded render:\n%q", rows)
			}
			wantRow, wantCol := editorRow+editorVisualRow, editorVisualCol+2
			if cursorRow != wantRow || cursorCol != wantCol {
				t.Fatalf("cursor = (%d, %d), want editor position (%d, %d):\n%q", cursorRow, cursorCol, wantRow, wantCol, rows)
			}
			if tt.editorValue != "" {
				if sourceRows := strings.Count(tt.editorValue, "\n") + 1; len(editorRows) <= sourceRows || editorVisualRow <= tt.cursorRow {
					t.Fatalf("editor fixture did not wrap: %d rows, cursor row %d", len(editorRows), editorVisualRow)
				}
				if noteRows := wrapDialogTextRows("  "+tt.note, width); len(noteRows) <= strings.Count(tt.note, "\n")+1 {
					t.Fatalf("note fixture did not wrap: %q", noteRows)
				}
			}
		})
	}
}

func btwPlainRows(rows []string) []string {
	plain := make([]string, len(rows))
	for idx, row := range rows {
		plain[idx] = stripANSIBytes(row)
	}
	return plain
}

func TestBtwDialogSanitizesRemoteTextAndClipsRows(t *testing.T) {
	const width = 40
	d := &btwDialog{
		active: true, theme: tui.Dark, toolView: &tui.View{Theme: tui.Dark},
		editor: tui.NewEditor(""), loading: true, spin: newSpinner(tui.Dark),
		note:  "note\x1b[2J\x1b[999;999H\x1b]0;title\x07\x00\nkept",
		turns: []btwTurn{{User: "question", Err: "error\nred\x1b[?25l\x01\nnext"}},
	}
	rows := d.Render(tui.Dark, width)
	for idx, row := range rows {
		for _, forbidden := range []string{"\x1b[2J", "\x1b[999;999H", "\x1b[?25l"} {
			if strings.Contains(row, forbidden) {
				t.Fatalf("raw row %d retained forbidden CSI %q: %q", idx, forbidden, row)
			}
		}
		if strings.ContainsAny(row, "\x00\x01\x07") {
			t.Fatalf("row %d retained a control character: %q", idx, row)
		}
		// Raw input escapes are gone; only this renderer's ANSI CSI styling
		// may remain. OSC sequences from note/error must never reach output.
		if strings.Contains(row, "\x1b]") {
			t.Fatalf("row %d retained an OSC escape: %q", idx, row)
		}
		plain := stripANSIBytes(row)
		if strings.Contains(plain, "Preparing request") || strings.Contains(plain, "ask anything") {
			if got := runewidth.StringWidth(plain); got > width {
				t.Fatalf("spinner/hint row %d width = %d, want <= %d: %q", idx, got, width, row)
			}
		}
	}
	plain := btwPlainRows(rows)
	joined := strings.Join(plain, "\n")
	for _, want := range []string{"note", "kept", "error", "red", "next"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("sanitized output lost %q:\n%s", want, joined)
		}
	}
	var noteRows, errorRows bool
	for idx := 0; idx+1 < len(plain); idx++ {
		if strings.Contains(plain[idx], "note") && strings.Contains(plain[idx+1], "kept") {
			noteRows = true
		}
		if strings.Contains(plain[idx], "error") && strings.Contains(plain[idx+1], "red") {
			errorRows = true
		}
	}
	if !noteRows || !errorRows {
		t.Fatalf("sanitization did not preserve multiline text:\n%s", joined)
	}
	if strings.Contains(joined, "[2J") || strings.Contains(joined, "[999;999H") || strings.Contains(joined, "[?25l") || strings.Contains(joined, "title") {
		t.Fatalf("escape payload leaked into output:\n%s", joined)
	}
}

func TestBtwDialogClipsEmptyHint(t *testing.T) {
	const width = 24
	d := &btwDialog{active: true, theme: tui.Dark, toolView: &tui.View{Theme: tui.Dark}, editor: tui.NewEditor("")}
	rows := d.Render(tui.Dark, width)
	if len(rows) < 2 || !strings.Contains(stripANSIBytes(rows[1]), "ask anything") {
		t.Fatalf("empty-dialog hint not found: %q", rows)
	}
	if got := runewidth.StringWidth(stripANSIBytes(rows[1])); got > width {
		t.Fatalf("hint width = %d, want <= %d: %q", got, width, rows[1])
	}
}

func TestBtwDialogStoresPlanUpdatesCopyOnWrite(t *testing.T) {
	view := &tui.View{Theme: tui.Dark}
	explanation := "old"
	view.PlanUpdates = map[string]core.PlanUpdate{"existing": {Explanation: &explanation}}
	d := &btwDialog{active: true, generation: 1, toolView: view, turns: []btwTurn{{User: "plan", Tools: []tui.ToolCallView{{ID: "plan-call", Name: "plan", Args: "raw plan", RawJSONBuf: `{"plan":[{"step":"raw plan"}]}`, Done: true}}}}}
	previous := view.PlanUpdates
	update := core.PlanUpdate{Plan: []core.PlanStep{{Step: "inspect", Status: core.PlanInProgress}}}
	d.handleAgentEvent(0, 1, core.EvPlanUpdate{CallID: "plan-call", Update: update})
	if view.PlanRevision != 1 {
		t.Fatalf("PlanRevision = %d, want 1", view.PlanRevision)
	}
	if !reflect.DeepEqual(view.PlanUpdates["plan-call"], update) {
		t.Fatalf("plan snapshot = %#v, want %#v", view.PlanUpdates["plan-call"], update)
	}
	if _, ok := previous["plan-call"]; ok {
		t.Fatal("previous published plan map was mutated")
	}
	if got := view.PlanUpdates["existing"].Explanation; got == nil || *got != "old" {
		t.Fatal("existing plan snapshot was lost")
	}
	rows := d.Render(tui.Dark, 80)
	if joined := stripANSIBytes(strings.Join(rows, "\n")); !strings.Contains(joined, "inspect") || strings.Contains(joined, "raw plan") {
		t.Fatalf("plan tool did not render its snapshot:\n%s", joined)
	}
}

func TestRefreshLivePathTracksPartialAndCompletedFields(t *testing.T) {
	for _, tc := range []struct {
		name     string
		toolName string
		deltas   []string
		want     []string
	}{
		{
			name: "write path remains live while content streams", toolName: "write",
			deltas: []string{`{"path":"/tmp/ex`, `ample.go","content":"first`, ` second`},
			want:   []string{"/tmp/ex", "/tmp/example.go", "/tmp/example.go"},
		},
		{
			name: "read path remains live", toolName: "read",
			deltas: []string{`{"path":"/tmp/re`, `ad.go","offset":1`},
			want:   []string{"/tmp/re", "/tmp/read.go"},
		},
		{
			name: "edit path remains live", toolName: "edit",
			deltas: []string{`{"path":"/tmp/ed`, `it.go","edits":[`},
			want:   []string{"/tmp/ed", "/tmp/edit.go"},
		},
		{
			name: "file path fallback", toolName: "extension",
			deltas: []string{`{"file_path":"/tmp/ex`, `ample.go","content":"first`},
			want:   []string{"/tmp/ex", "/tmp/example.go"},
		},
		{
			name: "bash skips path extraction", toolName: "bash",
			deltas: []string{`{"command":"printf ", "path":"not-a-real-key"`},
			want:   []string{""},
		},
		{
			name: "unknown tool retains generic extraction", toolName: "extension",
			deltas: []string{`{"path":"/tmp/extension`, `.go"`},
			want:   []string{"/tmp/extension", "/tmp/extension.go"},
		},
		{
			name: "complete path replaces partial file path", toolName: "extension",
			deltas: []string{`{"file_path":"/tmp/fallback`, `.go","path":"/tmp/preferred.go"`},
			want:   []string{"/tmp/fallback", "/tmp/preferred.go"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tool := &tui.ToolCallView{ID: "call", Name: tc.toolName}
			for idx, delta := range tc.deltas {
				tool.RawJSONBuf += delta
				refreshLivePath(tool)
				if tool.LivePath != tc.want[idx] {
					t.Fatalf("delta %d LivePath = %q, want %q", idx, tool.LivePath, tc.want[idx])
				}
			}
			tool.RawJSONBuf = `{"path":"later","file_path":"later"`
			refreshLivePath(tool)
			if tool.LivePath != tc.want[len(tc.want)-1] {
				t.Fatalf("LivePath changed after extraction: %q", tool.LivePath)
			}
		})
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
	i := NewInteractive(InteractiveConfig{Theme: tui.Dark, Port: sessiontest.NewPort(t)})
	d := i.btwDialog
	mainResp := make(chan core.ConfirmDecision, 1)
	i.confirmDialog.Enqueue(&confirmRequest{toolName: "main", resp: mainResp})
	i.confirmDialog.Blur()
	fork := openBtwFork(t, d, "use the echo tool", i.invalidate)
	answered := make(chan core.ConfirmDecision, 1)
	fork.port.MockRequestPort.EXPECT().AnswerConfirmation(mock.Anything, "c1", mock.Anything).RunAndReturn(func(_ context.Context, _ string, dec core.ConfirmDecision) error {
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
