package tui

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/bnema/zut/packages/core"
)

// renderPlanUpdate draws one plan call using the same header and body columns
// as other tools. An add or update lists only the steps it touched unless the
// view is expanded; other actions list the whole checklist.
func (v *View) renderPlanUpdate(update core.PlanUpdate, width int) []string {
	changed := planChangedIndices(update)
	completed := 0
	for _, step := range update.Plan {
		if step.Status == core.PlanCompleted {
			completed++
		}
	}
	label := "plan"
	if len(update.Plan) > 0 {
		label += fmt.Sprintf(" %d/%d done", completed, len(update.Plan))
	}
	lines := []string{toolHeaderLine(v.Theme, label, "", width)}
	inner := flatToolBodyRenderWidth(width)
	var body []string
	if update.Explanation != nil {
		if explanation := strings.TrimSpace(sanitizeLine(*update.Explanation, codeTabStop)); explanation != "" {
			body = append(body, v.planExplanationRows(explanation, inner)...)
		}
	}
	if len(update.Plan) == 0 {
		body = append(body, "    "+v.Theme.FGColor(v.Theme.Muted, "(no steps)"))
	} else {
		indices := changed
		if v.ExpandAll || indices == nil {
			indices = make([]int, len(update.Plan))
			for idx := range indices {
				indices[idx] = idx
			}
		}
		visible := indices
		hidden := 0
		if !v.ExpandAll && len(visible) > ToolCollapsePreview {
			start := planWindowStart(update.Plan, indices)
			start = min(start, len(indices)-ToolCollapsePreview)
			visible = indices[start : start+ToolCollapsePreview]
			hidden = len(indices) - len(visible)
		}
		body = append(body, v.planStepRows(update.Plan, indices, visible, inner)...)
		if hidden > 0 {
			body = append(body, toolCollapseFooter(v.Theme, hidden, len(indices)))
		}
	}
	return append(lines, v.liveRows(body, width)...)
}

// planExplanationRows keeps a collapsed explanation to one row and wraps it
// in the expanded view.
func (v *View) planExplanationRows(text string, width int) []string {
	wrapped := []string{truncateWithEllipsis(text, max(1, width-4))}
	if v.ExpandAll {
		wrapped = wrapLine(text, max(1, width-4), "")
	}
	rows := make([]string, 0, len(wrapped))
	for _, row := range wrapped {
		rows = append(rows, "    "+v.Theme.FGColor(v.Theme.Muted, Italic(row)))
	}
	return rows
}

// planWindowStart keeps the first in-progress step visible, or else the first
// pending one, with one preceding step of context when the collapsed listing
// needs a window.
func planWindowStart(plan []core.PlanStep, indices []int) int {
	for _, status := range []core.PlanStepStatus{core.PlanInProgress, core.PlanPending} {
		for pos, idx := range indices {
			if plan[idx].Status == status {
				return max(0, pos-1)
			}
		}
	}
	return 0
}

// planStepRows renders one row per step when collapsed. Expanded rows wrap
// with continuations aligned under the step text.
func (v *View) planStepRows(plan []core.PlanStep, listed, visible []int, width int) []string {
	widest := 0
	for _, idx := range listed {
		widest = max(widest, len(strconv.Itoa(idx+1)))
	}
	// Decide once for the listing, so every row is numbered or none is. The
	// narrow fallback removes numbers uniformly rather than clipping them.
	numbered := width-4-2-(widest+2) >= planMinStepWidth
	var rows []string
	for _, idx := range visible {
		step := plan[idx]
		marker := "□"
		markerStyle := v.Theme.FGColor(v.Theme.Muted, marker)
		textStyle := func(text string) string { return v.Theme.FGColor(v.Theme.Muted, text) }
		switch step.Status {
		case core.PlanCompleted:
			marker = "✓"
			markerStyle = v.Theme.FGColor(v.Theme.Tool, marker)
		case core.PlanInProgress:
			marker = "◌"
			markerStyle = v.Theme.FGColor(v.Theme.Accent, marker)
			textStyle = func(text string) string { return v.Theme.FGColor(v.Theme.Accent, Bold(text)) }
		}
		number := ""
		if numbered {
			number = fmt.Sprintf("%*d. ", widest, idx+1)
		}
		prefix := marker + " " + number
		indent := strings.Repeat(" ", visibleWidth(prefix))
		textWidth := max(1, width-4-visibleWidth(prefix))
		text := sanitizeLine(step.Step, codeTabStop)
		wrapped := []string{truncateWithEllipsis(text, textWidth)}
		if v.ExpandAll {
			wrapped = wrapLine(text, textWidth, "")
		}
		rows = append(rows, "    "+markerStyle+" "+textStyle(number+wrapped[0]))
		for _, continuation := range wrapped[1:] {
			rows = append(rows, "    "+textStyle(indent+continuation))
		}
	}
	return rows
}

// planMinStepWidth is the narrowest step-text column that still gets a step
// number.
const planMinStepWidth = 8

// planChangedIndices returns the valid, in-range step indices an add or update
// touched, or nil when the whole checklist should be shown: a full-list action,
// a call that touched every step, or a snapshot whose indices do not fit its
// plan.
func planChangedIndices(update core.PlanUpdate) []int {
	// Touching every step (for example the first add) is the full list.
	if len(update.Changed) == 0 || len(update.Changed) >= len(update.Plan) {
		return nil
	}
	for _, idx := range update.Changed {
		if idx < 0 || idx >= len(update.Plan) {
			return nil
		}
	}
	return update.Changed
}

// isPlanToolName reports whether a tool name is a plan checklist tool. It
// accepts the legacy update_plan name too, so a pre-rename transcript's
// replayed snapshots keep rendering as checklists.
func isPlanToolName(name string) bool {
	return name == "plan" || name == "update_plan"
}

// renderPlanCompact is the live-overlay fallback for a plan call whose
// checklist snapshot does not exist yet: the arguments are still streaming, so
// there is nothing to render but the action being invoked.
func (v *View) renderPlanCompact(tc ToolCallView, width int) []string {
	action, _, _ := ExtractPartialStringField(tc.RawJSONBuf, "action")
	label := "plan"
	if action != "" {
		label += " " + action
	}
	return []string{toolHeaderLine(v.Theme, label, "", width)}
}
