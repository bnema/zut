package tui

import (
	"fmt"
	"strings"

	"github.com/bnema/zut/packages/provider"
)

// StatusBarParams groups the session state shown around the main input.
type StatusBarParams struct {
	Theme        Theme
	Provider     string
	Model        string
	Reasoning    string // "" means thinking off
	ModelProfile int    // 1–9 identifies the active model/reasoning favorite
	FastMode     bool   // show the provider's opt-in fast tier when enabled
	BusyPrefix   string // pre-styled spinner, activity label, and elapsed time
	CWD          string
	Locked       bool   // jail on?
	NoYolo       bool   // confirmation mode enabled?
	GoalStatus   string // autonomous goal lifecycle, empty when none
	PlanCurrent  int    // one-based in-progress plan step; 0 hides plan progress
	PlanTotal    int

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

	// Telegram is true when the telegram bridge mirrors this session.
	Telegram bool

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
//	> input
//	[1] anthropic/claude-opus:medium     ↑36 ↓5.1k R557k C94% W35k · $1.08
//	~/dev/projects                                                  jailed
//
// Each row keeps its right side flush with the terminal edge and wraps
// item by item when both sides no longer fit.
func StatusBar(p StatusBarParams) StatusChrome {
	th := p.Theme
	cols := p.Cols

	activity := ChromeRow{
		Left:  []ChromeGroup{{p.BusyPrefix}},
		Right: statusMeters(p),
	}
	session := ChromeRow{
		Left:  []ChromeGroup{{statusModel(p)}, {fastModeLabel(p)}},
		Right: statusUsage(p),
	}
	location := ChromeRow{
		Left:  []ChromeGroup{{mutedOrEmpty(th, shortenHome(p.CWD))}},
		Right: []ChromeGroup{statusTags(p)},
	}
	var below []string
	below = append(below, session.Render(th, cols)...)
	below = append(below, location.Render(th, cols)...)
	return StatusChrome{Above: activity.Render(th, cols), Below: below}
}

func mutedOrEmpty(th Theme, s string) string {
	if s == "" {
		return ""
	}
	return th.FGColor(th.Muted, s)
}

func statusModel(p StatusBarParams) string {
	th := p.Theme
	label := p.Model
	if p.Provider != "" {
		label = p.Provider + "/" + label
	}
	if p.ModelProfile >= 1 && p.ModelProfile <= 9 {
		label = fmt.Sprintf("[%d] %s", p.ModelProfile, label)
	}
	return renderStatusModel(th, label, reasoningLevelLabel(p.Reasoning))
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
		if p.AutoCompacting {
			suffix += " (auto)"
		}
		groups = append(groups, ChromeGroup{statusLabelValueSuffix(th, "ctx ", value, suffix, color)})
	}
	if p.WeeklyUsage != "" {
		if label, value, ok := strings.Cut(p.WeeklyUsage, ":"); ok {
			groups = append(groups, ChromeGroup{statusLabelValue(th, label+" ", value, th.FG)})
		} else {
			groups = append(groups, ChromeGroup{th.FGColor(th.Muted, p.WeeklyUsage)})
		}
	}
	if p.GoalStatus != "" {
		groups = append(groups, ChromeGroup{statusLabelValue(th, "goal ", p.GoalStatus, th.FG)})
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
	if p.Telegram {
		tags = append(tags, th.FGColor(th.Muted, "telegram connected"))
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
