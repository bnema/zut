package modes

import (
	"strings"
	"testing"

	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/tui"
	"github.com/mattn/go-runewidth"
	"github.com/stretchr/testify/require"
)

// statusFrame renders the bottom band of a busy session with an error notice
// and returns its unstyled rows, blank rows included.
func statusFrame(t *testing.T, cols int, inputStyle string) []string {
	t.Helper()
	term := &alertTestTerminal{}
	yes := true
	i := NewInteractive(InteractiveConfig{
		Terminal: term, Model: "claude-opus-5-5", Provider: "anthropic", Reasoning: "medium",
		CWD: "/tmp/dev/projects", FastMode: &yes, TUIInputStyle: inputStyle,
	})
	i.mu.Lock()
	defer i.mu.Unlock()
	i.cfg.ActiveModelProfile = 1
	i.cumUsage = provider.Usage{InputTokens: 36, OutputTokens: 5100, CacheReadTokens: 557_000, CacheWriteTokens: 35_000, CostUSD: 1.08}
	i.lastCtxInput = 45_000
	i.goalStatus = "active"
	i.planCurrent, i.planTotal = 2, 5
	i.busy = true
	i.statusErr = "model refresh: connection refused"
	now := i.noticeNow()
	i.observeStatusLocked(now)
	status := tui.StatusBar(tui.StatusBarParams{
		Theme: i.cfg.Theme, Provider: i.cfg.Provider, Model: i.cfg.Model, Reasoning: i.cfg.Reasoning,
		ModelProfile: 1, FastMode: true, Busy: true, Spinner: "⠋", Activity: "Waiting for claude-opus-5-5 to respond",
		Elapsed: "2m31s", CWD: i.cfg.CWD, Locked: true, GoalStatus: "active", PlanCurrent: 2, PlanTotal: 5,
		Usage: i.cumUsage, WeeklyUsage: "weekly:90%", ContextUsed: 45_000, ContextMax: 500_000, Cols: cols,
	})
	ed, _, _ := i.ed.Render(cols)
	switch tui.NormalizeInputStyle(inputStyle) {
	case tui.InputStyleLines:
		ed = tui.InputLines(i.cfg.Theme, ed, cols)
	case tui.InputStyleBlock:
		ed = tui.InputBlock(i.cfg.Theme, ed, cols)
	}
	rows, _ := tui.ComposeChrome(tui.Chrome{
		Above:      append(status.Above, i.noticeLinesLocked(now, cols)...),
		Input:      ed,
		InputStyle: inputStyle,
		Below:      status.Below,
	})
	out := make([]string, len(rows))
	for n, row := range rows {
		out[n] = strings.TrimRight(stripANSIBytes(row), " ")
	}
	return out
}

// spread pads left and right to cols cells, as an aligned chrome row does.
func spread(left, right string, cols int) string {
	return left + strings.Repeat(" ", cols-runewidth.StringWidth(left)-runewidth.StringWidth(right)) + right
}

func TestStatusFrameLayout(t *testing.T) {
	for _, tc := range []struct {
		cols  int
		style string
		want  []string
	}{
		{160, tui.InputStylePlain, []string{
			"",
			spread("  ⠋ Waiting for claude-opus-5-5 to respond · 2m31s", "ctx 9%/500k · weekly 90% · goal active · plan 2/5", 160),
			"  ✖ model refresh: connection refused",
			"",
			"▌",
			"",
			spread("  [1] anthropic/claude-opus-5-5:medium · fast mode", "↑36 ↓5.1k R557k W35k · $1.08", 160),
			spread("  /tmp/dev/projects", "jailed", 160),
		}},
		{80, tui.InputStyleLines, []string{
			"",
			"  ⠋ Waiting for claude-opus-5-5 to respond · 2m31s",
			spread("", "ctx 9%/500k · weekly 90% · goal active · plan 2/5", 80),
			"  ✖ model refresh: connection refused",
			strings.Repeat("─", 80),
			"▌",
			strings.Repeat("─", 80),
			spread("  [1] anthropic/claude-opus-5-5:medium · fast mode", "↑36 ↓5.1k R557k W35k · $1.08", 80),
			spread("  /tmp/dev/projects", "jailed", 80),
		}},
		{40, tui.InputStyleBlock, []string{
			"",
			"  ⠋ Waiting for claude-opus-5-… · 2m31s",
			"  ctx 9%/500k · weekly 90% · goal active",
			"  plan 2/5",
			"  ✖ model refresh: connection refused",
			"",
			"▌",
			"▌ ▌",
			"▌",
			"",
			"  [1] anthropic/claude-opus-5-5:medium",
			"  fast mode",
			"  ↑36 ↓5.1k R557k W35k · $1.08",
			spread("  /tmp/dev/projects", "jailed", 40),
		}},
	} {
		got := statusFrame(t, tc.cols, tc.style)
		require.Equal(t, tc.want, got, "cols %d style %s:\n%s", tc.cols, tc.style, strings.Join(got, "\n"))
	}
}
