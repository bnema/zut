package tui

import (
	"fmt"
	"strings"
	"testing"

	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
)

// planTestMessages builds the assistant tool_use + tool result pair a plan call
// leaves in the transcript. Rendering reads the checklist from the snapshot map
// keyed by the call id, not from these arguments.
func planTestMessages(callID, name, args string) []provider.Message {
	return []provider.Message{
		{Role: provider.RoleAssistant, Content: []provider.Content{
			provider.ToolCallBlock{ID: callID, Name: name, Arguments: []byte(args)},
		}},
		{Role: provider.RoleTool, Content: []provider.Content{
			provider.ToolResultBlock{CallID: callID, Content: []provider.Content{provider.TextBlock{Text: "Plan updated"}}},
		}},
	}
}

func planTestUpdate(count int) core.PlanUpdate {
	plan := make([]core.PlanStep, count)
	for idx := range plan {
		status := core.PlanPending
		switch idx {
		case 0:
			status = core.PlanCompleted
		case 1:
			status = core.PlanInProgress
		}
		plan[idx] = core.PlanStep{Step: fmt.Sprintf("Step %d with enough text to exercise the layout", idx+1), Status: status}
	}
	return core.PlanUpdate{Plan: plan}
}

func plainPlanRows(rows []string) []string {
	plain := make([]string, len(rows))
	for idx, row := range rows {
		plain[idx] = stripANSI(row)
	}
	return plain
}

func requirePlanText(t *testing.T, rows []string, want, reject []string) {
	t.Helper()
	plain := strings.Join(plainPlanRows(rows), "\n")
	for _, text := range want {
		if !strings.Contains(plain, text) {
			t.Errorf("plan omitted %q:\n%s", text, plain)
		}
	}
	for _, text := range reject {
		if strings.Contains(plain, text) {
			t.Errorf("plan unexpectedly contains %q:\n%s", text, plain)
		}
	}
}

func TestViewRendersPlanSnapshotAsToolBlock(t *testing.T) {
	callID := "plan-1"
	explanation := "Finished discovery"
	view := &View{
		Theme:    Dark,
		Messages: planTestMessages(callID, "plan", `{"action":"set"}`),
		PlanUpdates: map[string]core.PlanUpdate{
			callID: {
				Explanation: &explanation,
				Plan: []core.PlanStep{
					{Step: "Map the implementation", Status: core.PlanCompleted},
					{Step: "Add the built-in tool", Status: core.PlanInProgress},
					{Step: "Verify the behavior", Status: core.PlanPending},
				},
			},
		},
	}

	rows := view.Build(80)
	requirePlanText(t, rows,
		[]string{"  ▌ plan 1/3 done", "      Finished discovery", "      ✓ 1. Map the implementation", "      ◌ 2. Add the built-in tool", "      □ 3. Verify the behavior"},
		[]string{"Plan updated"})
}

func TestViewRendersLegacyUpdatePlanSnapshotFromMap(t *testing.T) {
	callID := "legacy-1"
	view := &View{
		Theme:    Dark,
		Messages: planTestMessages(callID, "update_plan", `{"plan":[{"step":"Implement","status":"in_progress"}]}`),
		PlanUpdates: map[string]core.PlanUpdate{
			callID: {Plan: []core.PlanStep{{Step: "Implement", Status: core.PlanInProgress}}},
		},
	}
	requirePlanText(t, view.Build(60), []string{"▌ plan 0/1 done", "◌ 1. Implement"}, []string{"□ Implement"})
}

func TestViewRendersLivePlanFromSnapshot(t *testing.T) {
	view := &View{
		Theme: Dark,
		PlanUpdates: map[string]core.PlanUpdate{
			"plan-1": {Plan: []core.PlanStep{{Step: "Implement", Status: core.PlanInProgress}}},
		},
	}
	rows := view.RenderToolCall(ToolCallView{
		ID: "plan-1", Name: "plan",
		RawJSONBuf: `{"action":"update","index":1,"status":"in_progress"}`,
		Done:       true,
	}, 50)
	requirePlanText(t, rows, []string{"▌ plan 0/1 done", "◌ 1. Implement"}, []string{"plan:", "Plan updated"})
}

// TestViewRendersCompactPlanLineWithoutSnapshot covers a plan call whose
// arguments are still streaming, before execution materialized any checklist.
func TestViewRendersCompactPlanLineWithoutSnapshot(t *testing.T) {
	view := &View{Theme: Dark}
	for _, tt := range []struct {
		name string
		raw  string
		want string
	}{
		{name: "action known", raw: `{"action":"update"`, want: "  ▌ plan update"},
		{name: "action incomplete", raw: `{"action":"up`, want: "  ▌ plan up"},
		{name: "action unknown", raw: `{"steps":[`, want: "  ▌ plan"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rows := view.RenderToolCall(ToolCallView{ID: "plan-" + tt.name, Name: "plan", RawJSONBuf: tt.raw}, 50)
			if got := plainPlanRows(rows); len(got) != 1 || got[0] != tt.want {
				t.Fatalf("compact plan rows = %q, want one %q row", got, tt.want)
			}
		})
	}
}

func TestViewRenderSnapshotsPreservePlanMetadata(t *testing.T) {
	callID := "plan-1"
	messages := planTestMessages(callID, "plan", `{"action":"set"}`)
	seed := func() *View {
		return &View{
			Theme:            Dark,
			Messages:         messages,
			MessagesRevision: 7,
			toolPathRevision: 7,
			toolCallNames:    map[string]string{callID: "plan"},
			PlanUpdates: map[string]core.PlanUpdate{
				callID: {Plan: []core.PlanStep{{Step: "Implement", Status: core.PlanInProgress}}},
			},
		}
	}
	assertChecklist := func(t *testing.T, view *View) {
		t.Helper()
		requirePlanText(t, view.Build(50), []string{"▌ plan 0/1 done", "◌ 1. Implement"}, []string{"Plan updated"})
	}

	original := seed()
	assertChecklist(t, original.CloneForRender())

	owner := &View{Theme: Dark, Messages: messages, MessagesRevision: 7}
	owner.AdoptRenderCacheFrom(seed())
	assertChecklist(t, owner)
}

// TestViewCloneForRenderCopiesPlanSnapshots pins the deep copy: the render
// goroutine reads the clone while the live view keeps mutating its own map.
func TestViewCloneForRenderCopiesPlanSnapshots(t *testing.T) {
	callID := "plan-1"
	view := &View{
		Theme: Dark,
		PlanUpdates: map[string]core.PlanUpdate{
			callID: {Plan: []core.PlanStep{{Step: "one", Status: core.PlanPending}}},
		},
	}
	clone := view.CloneForRender()

	entry := view.PlanUpdates[callID]
	entry.Plan[0].Step = "changed"
	view.PlanUpdates[callID] = entry
	view.PlanUpdates["plan-2"] = core.PlanUpdate{}

	if got := clone.PlanUpdates[callID]; len(got.Plan) != 1 || got.Plan[0].Step != "one" {
		t.Fatalf("clone shares a plan slice with the source: %#v", got)
	}
	if _, ok := clone.PlanUpdates["plan-2"]; ok {
		t.Fatalf("clone observed a map insertion made after it was cloned")
	}
}

// TestViewPlanSnapshotsNotSharedWithRenderGoroutine is the -race guard for the
// render clone: the goroutine renders from its own copy of the map while the
// live view writes new snapshots.
func TestViewPlanSnapshotsNotSharedWithRenderGoroutine(t *testing.T) {
	callID := "plan-1"
	view := &View{
		Theme:       Dark,
		Messages:    planTestMessages(callID, "plan", `{"action":"set"}`),
		PlanUpdates: map[string]core.PlanUpdate{callID: {Plan: []core.PlanStep{{Step: "one", Status: core.PlanPending}}}},
	}
	clone := view.CloneForRender()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 25; i++ {
			_ = clone.Build(60)
		}
	}()
	for i := 0; i < 500; i++ {
		view.PlanUpdates[callID] = core.PlanUpdate{
			Plan: []core.PlanStep{{Step: fmt.Sprintf("step-%d", i), Status: core.PlanInProgress}},
		}
	}
	<-done
}

// TestViewPlanWithoutSnapshotFallsBackToToolChrome covers a plan call that
// produced no checklist: a failed call, or a read such as show.
func TestViewPlanWithoutSnapshotFallsBackToToolChrome(t *testing.T) {
	callID := "plan-1"
	view := &View{Theme: Dark, Messages: planTestMessages(callID, "plan", `{"action":"show"}`)}
	requirePlanText(t, view.Build(60), []string{"Plan updated"}, []string{"(no steps)"})
}

func TestViewFailedPlanCallStaysGeneric(t *testing.T) {
	for _, tt := range []struct {
		name   string
		render func(*View) []string
	}{
		{
			name: "transcript",
			render: func(view *View) []string {
				messages := planTestMessages("plan-1", "plan", `{"action":"update"}`)
				messages[1].Content[0] = provider.ToolResultBlock{
					CallID: "plan-1", IsError: true,
					Content: []provider.Content{provider.TextBlock{Text: "plan: invalid update"}},
				}
				view.Messages = messages
				return view.Build(60)
			},
		},
		{
			name: "live",
			render: func(view *View) []string {
				return view.RenderToolCall(ToolCallView{
					ID: "plan-1", Name: "plan", Args: "update", Done: true, Error: true,
					RawJSONBuf: `{"action":"update"}`, Result: "plan: invalid update",
				}, 60)
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			view := &View{
				Theme: Dark,
				PlanUpdates: map[string]core.PlanUpdate{
					"plan-1": {Plan: []core.PlanStep{{Step: "must not render", Status: core.PlanPending}}},
				},
			}
			plain := strings.Join(plainPlanRows(tt.render(view)), "\n")
			if !strings.Contains(plain, "▌ plan") || !strings.Contains(plain, "plan: invalid update") || strings.Contains(plain, "must not render") {
				t.Fatalf("failed plan did not use generic rendering:\n%s", plain)
			}
			if tt.name == "transcript" && !strings.Contains(plain, "error") {
				t.Fatalf("failed transcript plan omitted the generic error row:\n%s", plain)
			}
		})
	}
}

func TestViewRendersEmptyPlanSnapshot(t *testing.T) {
	callID := "plan-1"
	view := &View{
		Theme:       Dark,
		Messages:    planTestMessages(callID, "plan", `{"action":"clear"}`),
		PlanUpdates: map[string]core.PlanUpdate{callID: {}},
	}
	requirePlanText(t, view.Build(40), []string{"  ▌ plan", "      (no steps)"}, []string{"0/0", "no steps provided"})
}

// TestViewCachedPlanRowInvalidatesOnRevision guards GO-009: PlanRevision is part
// of the render-cache key so a late or changed snapshot invalidates a message
// row that already rendered a checklist. Without it the cached path serves the
// old steps forever.
func TestViewCachedPlanRowInvalidatesOnRevision(t *testing.T) {
	callID := "plan-1"
	view := &View{
		Theme:            Dark,
		MessagesRevision: 1,
		Messages:         planTestMessages(callID, "plan", `{"action":"update"}`),
		PlanUpdates: map[string]core.PlanUpdate{
			callID: {Plan: []core.PlanStep{{Step: "old step", Status: core.PlanInProgress}}},
		},
	}

	first := stripANSI(strings.Join(view.Build(60), "\n"))
	if !strings.Contains(first, "old step") {
		t.Fatalf("first render = %q", first)
	}

	view.PlanUpdates = map[string]core.PlanUpdate{
		callID: {Plan: []core.PlanStep{{Step: "new step", Status: core.PlanInProgress}}},
	}
	view.PlanRevision++

	second := stripANSI(strings.Join(view.Build(60), "\n"))
	if strings.Contains(second, "old step") {
		t.Fatalf("second render reused the cached checklist: %q", second)
	}
	if !strings.Contains(second, "new step") {
		t.Fatalf("second render omitted the new checklist: %q", second)
	}
}

// TestViewRendersOnlyChangedPlanSteps guards the compact display: an update
// snapshot lists only the steps it touched, numbered by their place in the
// checklist, with a completed/total counter, instead of the full list.
func TestViewRendersOnlyChangedPlanSteps(t *testing.T) {
	callID := "plan-1"
	view := &View{
		Theme:    Dark,
		Messages: planTestMessages(callID, "plan", `{"action":"update"}`),
		PlanUpdates: map[string]core.PlanUpdate{
			callID: {
				Plan: []core.PlanStep{
					{Step: "Map the implementation", Status: core.PlanCompleted},
					{Step: "Add the built-in tool", Status: core.PlanCompleted},
					{Step: "Verify the behavior", Status: core.PlanInProgress},
					{Step: "Open the MR", Status: core.PlanPending},
				},
				Changed: []int{1, 2},
			},
		},
	}

	rows := view.Build(60)
	requirePlanText(t, rows, []string{"▌ plan 2/4 done", "✓ 2. Add the built-in tool", "◌ 3. Verify the behavior"}, []string{"Map the implementation", "Open the MR"})
	view.ExpandAll = true
	requirePlanText(t, view.Build(60), []string{"✓ 1. Map the implementation", "✓ 2. Add the built-in tool", "◌ 3. Verify the behavior", "□ 4. Open the MR"}, nil)
}

// TestViewRendersFullPlanForOutOfRangeChanged keeps a corrupt snapshot visible:
// indices that do not fit the plan fall back to the full checklist.
func TestViewRendersFullPlanForOutOfRangeChanged(t *testing.T) {
	callID := "plan-1"
	view := &View{
		Theme:    Dark,
		Messages: planTestMessages(callID, "plan", `{"action":"update"}`),
		PlanUpdates: map[string]core.PlanUpdate{
			callID: {Plan: []core.PlanStep{
				{Step: "one", Status: core.PlanPending},
				{Step: "two", Status: core.PlanPending},
				{Step: "three", Status: core.PlanPending},
			}},
		},
	}
	for _, changed := range [][]int{{5}, {-1}} {
		update := view.PlanUpdates[callID]
		update.Changed = changed
		view.PlanUpdates[callID] = update
		view.PlanRevision++
		requirePlanText(t, view.Build(60), []string{"▌ plan 0/3 done", "□ 1. one", "□ 3. three"}, nil)
	}
}

func TestPlanBodyUsesToolBodyTextColumn(t *testing.T) {
	view := &View{Theme: Dark}
	explanation := "shared column"
	plan := plainPlanRows(view.renderPlanUpdate(core.PlanUpdate{
		Explanation: &explanation,
		Plan:        []core.PlanStep{{Step: "step", Status: core.PlanPending}},
	}, 80))
	codemode := plainPlanRows(view.renderCodemodeResult(&provider.ToolActivity{Files: 1}, nil, "", false, flatToolBodyRenderWidth(80)))
	codemode = plainPlanRows(view.liveRows(codemode, 80))

	// Plain four-space body rows from both renderers put their actual text
	// in the same column after liveRows applies the shared tool gutter.
	planColumn := strings.Index(plan[1], explanation)
	codemodeColumn := strings.Index(codemode[0], "1 file changed")
	if planColumn < 0 || planColumn != codemodeColumn {
		t.Fatalf("plan text column = %d, codemode = %d\nplan:\n%s\ncodemode:\n%s",
			planColumn, codemodeColumn, strings.Join(plan, "\n"), strings.Join(codemode, "\n"))
	}
	if want := "      □ 1. step"; plan[2] != want {
		t.Fatalf("plan body row = %q, want %q", plan[2], want)
	}
}

func TestPlanCollapsedAndExpandedRows(t *testing.T) {
	long := "A long step with enough separate words to wrap onto several rows when expanded"
	explanation := "An explanation with enough separate words to wrap when the plan is expanded"
	update := core.PlanUpdate{
		Explanation: &explanation,
		Plan: []core.PlanStep{
			{Step: long, Status: core.PlanInProgress},
			{Step: "second", Status: core.PlanPending},
		},
	}
	for _, tt := range []struct {
		name         string
		expand       bool
		width        int
		wantRows     int
		wantEllipsis bool
	}{
		{name: "collapsed", width: 40, wantRows: 4, wantEllipsis: true},
		{name: "expanded", expand: true, width: 40, wantRows: 8},
	} {
		t.Run(tt.name, func(t *testing.T) {
			view := &View{Theme: Dark, ExpandAll: tt.expand}
			rows := view.renderPlanUpdate(update, tt.width)
			plain := plainPlanRows(rows)
			if len(plain) != tt.wantRows {
				t.Fatalf("got %d rows, want %d:\n%s", len(plain), tt.wantRows, strings.Join(plain, "\n"))
			}
			if got := strings.Contains(strings.Join(plain, "\n"), "..."); got != tt.wantEllipsis {
				t.Fatalf("ellipsis = %v, want %v:\n%s", got, tt.wantEllipsis, strings.Join(plain, "\n"))
			}
			if tt.expand {
				// Rows 1-3 are the wrapped explanation, row 4 the first step,
				// rows 5-6 its continuations, and row 7 the second step.
				textByte := strings.Index(plain[4], "A long")
				textColumn := visibleWidth(plain[4][:max(0, textByte)])
				continuationIndent := strings.Repeat(" ", textColumn)
				for _, row := range plain[5:7] {
					continuation := strings.TrimPrefix(row, continuationIndent)
					if textByte < 0 || continuation == row || continuation == "" || strings.HasPrefix(continuation, " ") {
						t.Errorf("continuation is not aligned under step text at column %d: %q", textColumn, row)
					}
				}
			}
		})
	}
}

func TestPlanCollapsedWindowKeepsInProgressVisible(t *testing.T) {
	for _, tt := range []struct {
		name       string
		inProgress int
		skipFirst  bool // the first step is still pending
		wantFirst  int
		wantFooter string
	}{
		{name: "early", inProgress: 2, wantFirst: 2, wantFooter: "... (4 more lines, 14 total, ctrl+o to expand)"},
		{name: "middle", inProgress: 8, wantFirst: 5, wantFooter: "... (4 more lines, 14 total, ctrl+o to expand)"},
		{name: "late", inProgress: 12, wantFirst: 5, wantFooter: "... (4 more lines, 14 total, ctrl+o to expand)"},
		{name: "in progress after a skipped step", inProgress: 12, skipFirst: true, wantFirst: 5, wantFooter: "... (4 more lines, 14 total, ctrl+o to expand)"},
		{name: "all complete", inProgress: -1, wantFirst: 1, wantFooter: "... (4 more lines, 14 total, ctrl+o to expand)"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			update := planTestUpdate(14)
			for idx := range update.Plan {
				update.Plan[idx].Status = core.PlanCompleted
			}
			if tt.skipFirst {
				update.Plan[0].Status = core.PlanPending
			}
			if tt.inProgress >= 0 {
				update.Plan[tt.inProgress].Status = core.PlanInProgress
			}
			rows := plainPlanRows((&View{Theme: Dark}).renderPlanUpdate(update, 100))
			if len(rows) != 12 { // header, ten steps, footer
				t.Fatalf("got %d rows:\n%s", len(rows), strings.Join(rows, "\n"))
			}
			for pos, idx := 1, tt.wantFirst; pos <= 10; pos, idx = pos+1, idx+1 {
				fields := strings.Fields(rows[pos])
				if len(fields) < 2 || fields[1] != fmt.Sprintf("%d.", idx) {
					t.Errorf("row %d = %q, want step %d", pos, rows[pos], idx)
				}
			}
			if tt.inProgress >= 0 && !strings.Contains(rows[tt.inProgress+2-tt.wantFirst], "◌") {
				t.Errorf("in-progress step is not visible with its marker:\n%s", strings.Join(rows, "\n"))
			}
			if !strings.Contains(rows[11], tt.wantFooter) {
				t.Errorf("footer = %q, want %q", rows[11], tt.wantFooter)
			}
		})
	}
}

func TestPlanMarkersAndStylesAreDistinct(t *testing.T) {
	rows := (&View{Theme: Dark}).renderPlanUpdate(core.PlanUpdate{Plan: []core.PlanStep{
		{Step: "done", Status: core.PlanCompleted},
		{Step: "working", Status: core.PlanInProgress},
		{Step: "later", Status: core.PlanPending},
	}}, 80)
	completed, working, pending := rows[1], rows[2], rows[3]
	if !strings.Contains(completed, Dark.FGColor(Dark.Tool, "✓")) || !strings.Contains(completed, Dark.FGColor(Dark.Muted, "1. done")) {
		t.Errorf("completed row lacks green marker and muted text: %q", completed)
	}
	if !strings.Contains(working, Dark.FGColor(Dark.Accent, "◌")) || !strings.Contains(working, Dark.FGColor(Dark.Accent, Bold("2. working"))) {
		t.Errorf("in-progress row lacks accent marker and bold text: %q", working)
	}
	if !strings.Contains(pending, Dark.FGColor(Dark.Muted, "□")) || !strings.Contains(pending, Dark.FGColor(Dark.Muted, "3. later")) {
		t.Errorf("pending row lacks muted marker and text: %q", pending)
	}
}

func TestPlanNarrowWidthsNeverOverflow(t *testing.T) {
	explanation := "Explanation with 界 wide Unicode and enough words to wrap"
	update := core.PlanUpdate{
		Explanation: &explanation,
		Plan: []core.PlanStep{
			{Step: "short", Status: core.PlanCompleted},
			{Step: "wide 界界界 text with enough words to wrap and a verylongunbrokenwordthatmustsplit", Status: core.PlanInProgress},
			{Step: "pending", Status: core.PlanPending},
		},
	}
	for _, expand := range []bool{false, true} {
		for width := 14; width <= 40; width++ {
			view := &View{Theme: Dark, ExpandAll: expand}
			for _, line := range view.renderPlanUpdate(update, width) {
				if got := visibleWidth(line); got > width {
					t.Fatalf("expand=%v width %d: row %q is %d cells", expand, width, stripANSI(line), got)
				}
			}
		}
	}
}

// TestPlanNumbersUniformly keeps a listing that crosses a digit boundary
// consistent: at every narrow width its rows are all numbered or all unnumbered,
// and mixed-width numbers are right-aligned.
func TestPlanNumbersUniformly(t *testing.T) {
	plan := make([]core.PlanStep, 12)
	for idx := range plan {
		plan[idx] = core.PlanStep{Step: fmt.Sprintf("s%d", idx+1), Status: core.PlanPending}
	}
	update := core.PlanUpdate{Plan: plan, Changed: []int{8, 9}}
	view := &View{Theme: Dark}
	for width := 14; width <= 40; width++ {
		lines := plainPlanRows(view.renderPlanUpdate(update, width))
		nine := strings.Contains(lines[1], "9. ") || strings.Contains(lines[1], " 9. ")
		ten := strings.Contains(lines[2], "10. ")
		if nine != ten {
			t.Fatalf("width %d mixes numbered and unnumbered rows: %q / %q", width, lines[1], lines[2])
		}
	}
	lines := plainPlanRows(view.renderPlanUpdate(update, 80))
	if !strings.Contains(lines[1], "□  9. s9") || !strings.Contains(lines[2], "□ 10. s10") {
		t.Fatalf("numbers are not right-aligned: %q / %q", lines[1], lines[2])
	}
}

// TestViewPlanTouchingEveryStepRendersFull keeps the first add, which touches
// every step, looking like a normal full checklist.
func TestViewPlanTouchingEveryStepRendersFull(t *testing.T) {
	view := &View{Theme: Dark}
	requirePlanText(t, view.renderPlanUpdate(core.PlanUpdate{
		Plan:    []core.PlanStep{{Step: "one", Status: core.PlanPending}, {Step: "two", Status: core.PlanPending}},
		Changed: []int{0, 1},
	}, 60), []string{"▌ plan 0/2 done", "□ 1. one", "□ 2. two"}, nil)
}

func TestPlanExpandAllInvalidatesMessageAndLiveCaches(t *testing.T) {
	update := core.PlanUpdate{Plan: []core.PlanStep{
		{Step: "A long step with enough separate words to wrap when expanded", Status: core.PlanPending},
		{Step: "second", Status: core.PlanPending},
	}}
	for _, tt := range []struct {
		name   string
		render func(*View) []string
	}{
		{
			name: "message hash cache",
			render: func(view *View) []string {
				view.Messages = planTestMessages("plan-1", "plan", `{"action":"set"}`)
				return view.Build(40)
			},
		},
		{
			name: "message revision cache",
			render: func(view *View) []string {
				view.Messages = planTestMessages("plan-1", "plan", `{"action":"set"}`)
				view.MessagesRevision = 1
				return view.Build(40)
			},
		},
		{
			name: "live cache",
			render: func(view *View) []string {
				return view.RenderToolCall(ToolCallView{ID: "plan-1", Name: "plan", Done: true}, 40)
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			view := &View{Theme: Dark, PlanUpdates: map[string]core.PlanUpdate{"plan-1": update}}
			collapsed := plainPlanRows(tt.render(view))
			view.ExpandAll = true
			expanded := plainPlanRows(tt.render(view))
			if len(expanded) <= len(collapsed) {
				t.Fatalf("ExpandAll reused cached rows: collapsed=%q expanded=%q", collapsed, expanded)
			}
		})
	}
}
