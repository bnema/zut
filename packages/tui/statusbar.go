package tui

import (
	"fmt"
	"strings"

	"github.com/bnema/zut/packages/provider"
	"github.com/mattn/go-runewidth"
)

// StatusBarParams groups the session state shown around the main input.
type StatusBarParams struct {
	Theme        Theme
	Provider     string
	Model        string
	Reasoning    string // "" means thinking off
	ModelProfile int    // 1–9 identifies the active model/reasoning favorite
	FastMode     bool   // show the provider's opt-in fast tier when enabled
	// Busy is true while a turn runs. Spinner is its current frame,
	// Activity the plain operation label, and Elapsed the turn duration.
	Busy        bool
	Spinner     string
	Activity    string
	Elapsed     string
	CWD         string
	Locked      bool   // jail on?
	NoYolo      bool   // confirmation mode enabled?
	GoalStatus  string // autonomous goal lifecycle, empty when none
	PlanCurrent int    // one-based in-progress plan step; 0 hides plan progress
	PlanTotal   int

	// Cumulative session usage and cost.
	Usage provider.Usage
	// Subscription is true when the credential is an OAuth token (claude
	// pro/max, chatgpt plus/pro) rather than a paid api key. The cost is
	// still an API-equivalent figure, not an actual charge.
	Subscription bool

	// WeeklyUsage is the account's remaining weekly allowance, already
	// formatted by the caller as "label:value" (empty when unavailable).
	WeeklyUsage string

	// Last turn's input+cache tokens (approximates current live context).
	ContextUsed int
	ContextMax  int // model's context window; 0 disables the percentage

	// AutoCompacting appends "(auto)" to the context figure while a
	// model-triggered condense pass runs.
	AutoCompacting bool

	Cols int // terminal width; drives alignment and wrapping
}

// StatusChrome holds the status rows that surround the main input.
type StatusChrome struct {
	// Above is the activity row: what is happening now on the left, and
	// live meters (context, weekly allowance, goal, plan) on the right.
	Above []string
	// Below holds the session row (profile, provider/model, reasoning, fast
	// mode on the left; tokens and cost on the right) and the location row
	// (cwd on the left; mode tags on the right).
	Below []string
}

// StatusBar renders the status rows for the slots around the input:
//
//	⠹ Waiting for model to respond · 2m31s          ctx 9%/500k · weekly 90%
//	✖ notice (rendered by the caller between activity and input)
//	> input
//	[1] anthropic/claude-opus:medium     ↑36 ↓5.1k R557k C94% W35k · $1.08
//	~/dev/projects                                                  jailed
//
// Each row keeps its right side flush with the terminal edge and wraps
// item by item when both sides no longer fit.
func StatusBar(p StatusBarParams) StatusChrome {
	th := p.Theme
	cols := p.Cols

	session := ChromeRow{
		Left:  []ChromeGroup{statusModel(p), {fastModeLabel(p)}},
		Right: statusUsage(p),
	}
	location := ChromeRow{
		Left:  []ChromeGroup{{mutedOrEmpty(th, statusText(shortenHome(p.CWD)))}},
		Right: []ChromeGroup{statusTags(p)},
	}
	var below []string
	below = append(below, session.Render(th, cols)...)
	below = append(below, location.Render(th, cols)...)
	return StatusChrome{Above: activityRows(p), Below: below}
}

// minActivityLabel is the label width kept when the activity shares its row
// with the meters. Whether they share a row depends only on this constant,
// the meters, and the terminal width, never on the current label, so the
// row count stays fixed while the label changes during a turn.
const minActivityLabel = 24

// activityRows renders the spinner, label, and elapsed time on the left and
// the meters on the right. A label that does not fit is shortened with "…"
// rather than wrapped.
func activityRows(p StatusBarParams) []string {
	th := p.Theme
	cols := p.Cols
	meters := ChromeRow{Right: statusMeters(p)}
	if !p.Busy {
		return meters.Render(th, cols)
	}
	sep := " " + chromeSeparator(th) + " "
	spinner := th.FGColor(th.Assistant, statusText(p.Spinner)) + " "
	elapsed := ""
	if p.Elapsed != "" {
		elapsed = sep + th.FGColor(th.Muted, statusText(p.Elapsed))
	}
	activity := statusText(p.Activity)
	busy := func(labelWidth int) string {
		label := activity
		if labelWidth >= 0 && runewidth.StringWidth(label) > labelWidth {
			label = runewidth.Truncate(label, labelWidth, "…")
		}
		return spinner + th.FGColor(th.Assistant, label) + elapsed
	}
	avail := cols - visibleWidth(chromePad)
	right := joinChromeGroups(th, meters.Right)
	if cols <= 0 {
		return ChromeRow{Left: []ChromeGroup{{busy(-1)}}, Right: meters.Right}.Render(th, cols)
	}
	fixed := visibleWidth(busy(0))
	gap := 0
	if right != "" {
		gap = len(chromePad)
	}
	if rest := avail - fixed - gap - visibleWidth(right); right == "" || rest >= minActivityLabel {
		return ChromeRow{Left: []ChromeGroup{{busy(max(rest, 1))}}, Right: meters.Right}.Render(th, cols)
	}
	row := chromePad + busy(max(avail-fixed, 1))
	if visibleWidth(row) > cols {
		row = truncateToWidth(row, cols)
	}
	rows := []string{row}
	return append(rows, meters.Render(th, cols)...)
}

// statusText makes a raw status value (path, provider, model, label) safe to
// measure and draw on one row: escapes and controls are dropped and line
// breaks become spaces.
func statusText(s string) string { return sanitizeLine(s, terminalTabStop) }

func mutedOrEmpty(th Theme, s string) string {
	if s == "" {
		return ""
	}
	return th.FGColor(th.Muted, s)
}

// statusModel renders "[n] provider/model:reasoning". When that does not fit
// the terminal, the profile and provider become their own wrap unit so the
// model and reasoning level stay readable.
func statusModel(p StatusBarParams) ChromeGroup {
	th := p.Theme
	prefix := ""
	if p.ModelProfile >= 1 && p.ModelProfile <= 9 {
		prefix = fmt.Sprintf("[%d] ", p.ModelProfile)
	}
	if provider := statusText(p.Provider); provider != "" {
		prefix += provider + "/"
	}
	model := renderStatusModel(th, statusText(p.Model), statusText(reasoningLevelLabel(p.Reasoning)))
	if prefix == "" {
		return ChromeGroup{model}
	}
	full := th.FGColor(th.Muted, prefix) + model
	if p.Cols <= 0 || visibleWidth(chromePad+full) <= p.Cols {
		return ChromeGroup{full}
	}
	return ChromeGroup{th.FGColor(th.Muted, prefix), model}
}

func fastModeLabel(p StatusBarParams) string {
	if !p.FastMode {
		return ""
	}
	return p.Theme.FGColor(p.Theme.Muted, "fast mode")
}

// statusMeters returns the live meters shown at the right of the activity
// row. Context is colour-coded: warning above 70%, error above 90%.
func statusMeters(p StatusBarParams) []ChromeGroup {
	th := p.Theme
	var groups []ChromeGroup
	if ctx, color := contextUsage(th, p.ContextUsed, p.ContextMax); ctx != "" {
		if color == th.Muted {
			color = th.FG
		}
		value, suffix := ctx, ""
		if p.ContextMax > 0 {
			value = fmt.Sprintf("%.0f%%", float64(p.ContextUsed)/float64(p.ContextMax)*100)
			suffix = "/" + formatTokens(p.ContextMax)
		}
		group := ChromeGroup{statusLabelValueSuffix(th, "ctx ", value, suffix, color)}
		if p.AutoCompacting {
			group = append(group, th.FGColor(th.Muted, "(auto)"))
		}
		groups = append(groups, group)
	}
	if weekly := statusText(p.WeeklyUsage); weekly != "" {
		if label, value, ok := strings.Cut(weekly, ":"); ok {
			groups = append(groups, ChromeGroup{statusLabelValue(th, label+" ", value, th.FG)})
		} else {
			groups = append(groups, ChromeGroup{th.FGColor(th.Muted, weekly)})
		}
	}
	if goal := statusText(p.GoalStatus); goal != "" {
		groups = append(groups, ChromeGroup{statusLabelValue(th, "goal ", goal, th.FG)})
	}
	if p.PlanCurrent > 0 && p.PlanTotal > 0 {
		groups = append(groups, ChromeGroup{statusLabelValue(th, "plan ", fmt.Sprintf("%d/%d", p.PlanCurrent, p.PlanTotal), th.FG)})
	}
	return groups
}

// statusUsage splits cumulative usage into a token/cache group and a cost
// group.
func statusUsage(p StatusBarParams) []ChromeGroup {
	th := p.Theme
	var tokens, cost ChromeGroup
	for _, part := range UsageStatsParts(UsageStatsParams{Usage: p.Usage, Subscription: p.Subscription, Compact: true}) {
		if strings.HasPrefix(part, "$") {
			cost = append(cost, th.FGColor(th.Muted, part))
			continue
		}
		tokens = append(tokens, th.FGColor(th.Muted, part))
	}
	return []ChromeGroup{tokens, cost}
}

func statusTags(p StatusBarParams) ChromeGroup {
	th := p.Theme
	var tags ChromeGroup
	if p.NoYolo {
		tags = append(tags, th.FGColor(th.Muted, "yolo mode disabled"))
	}
	if p.Locked {
		tags = append(tags, th.FGColor(th.Muted, "jailed"))
	}
	return tags
}

func renderStatusModel(th Theme, model, reasoning string) string {
	rendered := th.FGColor(th.Muted, model)
	if reasoning == "" {
		return rendered
	}
	valueColor := th.FG
	if reasoning == "max" {
		valueColor = th.ThinkingMax
	}
	return rendered + statusLabelValue(th, ":", reasoning, valueColor)
}
