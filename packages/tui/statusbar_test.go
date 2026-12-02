package tui

import (
	"fmt"
	"strings"
	"testing"

	"github.com/bnema/zut/packages/provider"
)

func plainRows(rows []string) []string {
	out := make([]string, len(rows))
	for idx, row := range rows {
		out[idx] = stripANSI(row)
	}
	return out
}

// isolateHome points the home directory at an empty temp dir so cwd
// shortening does not depend on the developer's environment.
func isolateHome(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	prev := osUserHome
	osUserHome = func() string { return home }
	t.Cleanup(func() { osUserHome = prev })
}

func fullStatusParams(cols int) StatusBarParams {
	return StatusBarParams{
		Theme: Dark, Provider: "openai-codex", Model: "gpt-6-astra", Reasoning: "medium", ModelProfile: 1, Cols: cols,
		Usage: provider.Usage{InputTokens: 261_000, OutputTokens: 34_000, CacheReadTokens: 12_000_000,
			CacheMeasuredPromptTokens: 1000, CacheMeasuredReadTokens: 979, CostUSD: 8.522},
		Subscription: true, ContextUsed: 155_000, ContextMax: 500_000, WeeklyUsage: "weekly:69%",
		CWD: "/tmp/x", Busy: true, Spinner: "⠋", Activity: "Working", Elapsed: "3s",
	}
}

func TestStatusBarLayout(t *testing.T) {
	isolateHome(t)
	sb := StatusBar(fullStatusParams(100))
	above, below := plainRows(sb.Above), plainRows(sb.Below)
	if len(above) != 1 || !strings.HasPrefix(above[0], "  ⠋ Working · 3s   ") || !strings.HasSuffix(above[0], "   ctx 31%/500k · weekly 69%") || visibleWidth(above[0]) != 100 {
		t.Fatalf("above = %q", above)
	}
	if len(below) != 2 {
		t.Fatalf("below = %q, want session and location rows", below)
	}
	if !strings.HasPrefix(below[0], "  [1] openai-codex/gpt-6-astra:medium ") || !strings.HasSuffix(below[0], "↑261k ↓34k R12M C98% · $8.52") || !strings.Contains(below[0], "C98%") {
		t.Fatalf("session row = %q", below[0])
	}
	if below[1] != "  /tmp/x" {
		t.Fatalf("location row = %q", below[1])
	}
	for _, row := range append(sb.Above, sb.Below...) {
		if visibleWidth(row) > 100 {
			t.Fatalf("row overflows: %q", stripANSI(row))
		}
	}
}

func TestStatusBarRightAlignsToEdge(t *testing.T) {
	for _, cols := range []int{90, 140} {
		sb := StatusBar(fullStatusParams(cols))
		for _, row := range append(sb.Above, sb.Below[0]) {
			if w := visibleWidth(row); w != cols {
				t.Fatalf("cols %d: aligned row width = %d: %q", cols, w, stripANSI(row))
			}
		}
	}
}

func TestStatusBarIdleKeepsMetersAbove(t *testing.T) {
	p := fullStatusParams(100)
	p.Busy = false
	above := plainRows(StatusBar(p).Above)
	if len(above) != 1 || !strings.HasSuffix(above[0], "ctx 31%/500k · weekly 69%") {
		t.Fatalf("idle above = %q, want meters only", above)
	}
}

func TestStatusBarNarrowKeepsEveryValue(t *testing.T) {
	isolateHome(t)
	for _, cols := range []int{20, 24, 30, 40, 64, 80} {
		for _, busy := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d/busy=%t", cols, busy), func(t *testing.T) {
				sb := StatusBar(StatusBarParams{
					Theme: Dark, Provider: "openai-codex", Model: "gpt-5.5", Reasoning: "minimum", Cols: cols,
					Busy: busy, Spinner: "⠋", Activity: "Working", Elapsed: "3s",
					CWD: "/tmp/x", FastMode: true, WeeklyUsage: "weekly:69%",
					GoalStatus: "active", PlanCurrent: 2, PlanTotal: 3, NoYolo: true, Locked: true,
					Usage: provider.Usage{InputTokens: 84_000, OutputTokens: 1_500, CacheReadTokens: 123_000,
						CacheWriteTokens: 2_000, CacheMeasuredPromptTokens: 209_000, CacheMeasuredReadTokens: 123_000, CostUSD: 0.525},
					ContextUsed: 209_000, ContextMax: 272_000, AutoCompacting: true,
				})
				rows := append(append([]string(nil), sb.Above...), sb.Below...)
				plain := strings.Join(plainRows(rows), "\n")
				for _, want := range []string{
					"openai-codex/", "gpt-5.5:minimal", "fast mode", "↑84k", "↓1.5k", "R123k", "C59%", "W2.0k", "$0.53",
					"weekly 69%", "ctx 77%/272k", "(auto)", "goal active", "plan 2/3", "/tmp/x",
					"yolo mode disabled", "jailed",
				} {
					if !strings.Contains(plain, want) {
						t.Fatalf("missing %q in %q", want, plain)
					}
				}
				for _, row := range rows {
					if width := visibleWidth(row); width > cols {
						t.Fatalf("line width = %d, want <= %d: %q", width, cols, stripANSI(row))
					}
					if strings.HasPrefix(strings.TrimSpace(stripANSI(row)), "·") {
						t.Fatalf("wrapped row starts with a separator: %q", stripANSI(row))
					}
				}
				if busy && !strings.HasPrefix(stripANSI(sb.Above[0]), "  ⠋ Work") {
					t.Fatalf("activity must lead the above slot: %q", plainRows(sb.Above))
				}
			})
		}
	}
}

func TestStatusBarVeryNarrowModel(t *testing.T) {
	for _, busy := range []bool{false, true} {
		sb := StatusBar(StatusBarParams{Theme: Dark, Model: "模型-with-long-name", Reasoning: "max", Busy: busy, Spinner: "⠋", Activity: "Working", Cols: 10})
		for _, line := range append(sb.Above, sb.Below...) {
			if visibleWidth(line) > 10 {
				t.Fatalf("model overflows narrow terminal: %q", line)
			}
		}
	}
}

func TestStatusBarNoCWD(t *testing.T) {
	sb := StatusBar(StatusBarParams{Theme: Dark, Model: "gpt-5.4", Cols: 200})
	if len(sb.Above) != 0 || len(sb.Below) != 1 {
		t.Fatalf("empty cwd and meters: want only the session row, got %q / %q", sb.Above, sb.Below)
	}
}

func TestStatusBarShowsFastMode(t *testing.T) {
	for _, cols := range []int{200, 20} {
		sb := StatusBar(StatusBarParams{Theme: Dark, Model: "gpt-5.6-luna", FastMode: true, CWD: "/tmp/x", Cols: cols})
		status := strings.Join(sb.Below, "\n")
		if !strings.Contains(stripANSI(status), "fast mode") || !strings.Contains(status, Dark.FGColor(Dark.Muted, "fast mode")) {
			t.Fatalf("fast mode should be visible and muted: %q", sb.Below)
		}
	}
}

func TestStatusBarReasoningSuffix(t *testing.T) {
	for _, tc := range []struct{ level, want string }{
		{"medium", "openai-codex/gpt-test:medium"}, {"minimum", "openai-codex/gpt-test:minimal"},
		{"xhigh", "openai-codex/gpt-test:xhigh"}, {"", "openai-codex/gpt-test"}, {"off", "openai-codex/gpt-test"},
	} {
		sb := StatusBar(StatusBarParams{Theme: Dark, Provider: "openai-codex", Model: "gpt-test", Reasoning: tc.level, Cols: 200})
		if got := stripANSI(sb.Below[0]); strings.TrimRight(got, " ") != "  "+tc.want {
			t.Fatalf("reasoning %q: got %q, want %q", tc.level, got, tc.want)
		}
	}
}

func TestStatusBarOmitsCacheRatioWhenCacheDetailsAreUnavailable(t *testing.T) {
	sb := StatusBar(StatusBarParams{
		Theme: Dark, Provider: "compatible", Model: "model", Cols: 200,
		Usage: provider.Usage{InputTokens: 84_000, CacheReadTokens: 123_000},
	})
	if plain := stripANSI(strings.Join(sb.Below, "\n")); strings.Contains(plain, " C") {
		t.Fatalf("status bar = %q, want no cache ratio without measured details", plain)
	}
}

func TestStatusLabelValueOmitsEmptyStyledSegments(t *testing.T) {
	want := Dark.FGColor(Dark.Muted, "goal:") + Dark.FGColor(Dark.FG, "paused")
	if got := statusLabelValue(Dark, "goal:", "paused", Dark.FG); got != want {
		t.Fatalf("status label/value = %q, want %q", got, want)
	}
}

func TestStatusBarHighlightsValuesForDarkAndLightThemes(t *testing.T) {
	for _, th := range []Theme{Dark, Light} {
		sb := StatusBar(StatusBarParams{
			Theme: th, Model: "gpt-5.6-sol", Reasoning: "low", WeeklyUsage: "weekly:16%",
			GoalStatus: "paused", PlanCurrent: 2, PlanTotal: 3, ContextUsed: 33, ContextMax: 100, Cols: 200,
		})
		status := strings.Join(append(sb.Above, sb.Below...), "\n")
		muted, value := func(s string) string { return th.FGColor(th.Muted, s) }, func(s string) string { return th.FGColor(th.FG, s) }
		for _, want := range []string{
			muted(":") + value("low"),
			muted("weekly ") + value("16%"),
			muted("goal ") + value("paused"),
			muted("plan ") + value("2/3"),
			muted("ctx ") + value("33%") + muted("/100"),
		} {
			if !strings.Contains(status, want) {
				t.Fatalf("status bar omitted highlighted value %q: %q", want, status)
			}
		}
	}
}

func TestStatusBarWeeklyStates(t *testing.T) {
	for _, tc := range []struct{ weekly, want string }{{"weekly:?", "weekly ?"}, {"", ""}} {
		sb := StatusBar(StatusBarParams{Theme: Dark, Model: "m", WeeklyUsage: tc.weekly, ContextUsed: 1, ContextMax: 100, Cols: 80})
		plain := stripANSI(strings.Join(sb.Above, "\n"))
		if tc.want != "" && !strings.Contains(plain, tc.want) || tc.want == "" && strings.Contains(plain, "weekly") {
			t.Fatalf("weekly %q rendered %q", tc.weekly, plain)
		}
	}
}

func TestStatusBarSanitizesRawValues(t *testing.T) {
	sb := StatusBar(StatusBarParams{Theme: Dark, Provider: "evil\x1b[2J", Model: "m\nx", CWD: "/work/a\tb", Cols: 80})
	for _, row := range sb.Below {
		plain := stripANSI(row)
		if strings.ContainsAny(plain, "\n\t\x1b") || strings.Contains(row, "\x1b[2J") {
			t.Fatalf("raw control reached the status row: %q", row)
		}
	}
}

func TestStatusBarPreservesColonBearingModelWhenNarrow(t *testing.T) {
	th := Dark
	th.ThinkingMax = Color256(201)
	sb := StatusBar(StatusBarParams{Theme: th, Model: "anthropic.claude:0", Reasoning: "max", WeeklyUsage: "weekly:16%", Cols: 25})
	status := strings.Join(sb.Below, "\n")
	if !strings.Contains(status, th.FGColor(th.Muted, "anthropic.claude:0")) ||
		!strings.Contains(status, statusLabelValue(th, ":", "max", th.ThinkingMax)) {
		t.Fatalf("colon-bearing model or reasoning styling was lost: %q", sb.Below)
	}
}

func TestStatusBarUsesReasoningMaxThemeColor(t *testing.T) {
	th := Dark
	th.ThinkingMax = Color256(201)
	for _, cols := range []int{200, 25} {
		sb := StatusBar(StatusBarParams{Theme: th, Model: "gpt-5.6-sol", Reasoning: "max", Cols: cols, WeeklyUsage: "weekly:0%"})
		if !strings.Contains(sb.Below[0], "\x1b[38;5;201m") || !strings.Contains(stripANSI(sb.Below[0]), "gpt-5.6-sol:max") {
			t.Fatalf("max reasoning style missing: %q", sb.Below)
		}
	}
}

func TestStatusBarContextWarningsAndCompaction(t *testing.T) {
	for _, tc := range []struct {
		used  int
		color TerminalColor
	}{{75, Dark.Warning}, {95, Dark.Error}} {
		sb := StatusBar(StatusBarParams{Theme: Dark, Model: "model", ContextUsed: tc.used, ContextMax: 100, AutoCompacting: true, Cols: 200})
		want := statusLabelValueSuffix(Dark, "ctx ", fmt.Sprintf("%d%%", tc.used), "/100", tc.color) + " " + Dark.FGColor(Dark.Muted, "(auto)")
		if len(sb.Above) != 1 || !strings.Contains(sb.Above[0], want) {
			t.Fatalf("context warning missing: %q", sb.Above)
		}
	}
}

func TestStatusBarTagsSitRightOfCWD(t *testing.T) {
	isolateHome(t)
	sb := StatusBar(StatusBarParams{Theme: Dark, Model: "gpt-5.5", CWD: "/tmp/x", NoYolo: true, Locked: true, Cols: 60})
	location := stripANSI(sb.Below[len(sb.Below)-1])
	if !strings.HasPrefix(location, "  /tmp/x ") || !strings.HasSuffix(location, "yolo mode disabled jailed") || visibleWidth(location) != 60 {
		t.Fatalf("location row = %q", location)
	}
}

func TestStatusBarActivityRowCountIgnoresLabel(t *testing.T) {
	labels := []string{"Preparing request", "Running tool: read", "Waiting for claude-opus-5-5 to respond", "Receiving response from a-very-long-provider-model-name-indeed"}
	for _, cols := range []int{40, 60, 80, 100, 160} {
		p := fullStatusParams(cols)
		p.GoalStatus, p.PlanCurrent, p.PlanTotal = "active", 2, 5
		want := -1
		for _, label := range labels {
			p.Activity = label
			above := StatusBar(p).Above
			if want < 0 {
				want = len(above)
			}
			if len(above) != want {
				t.Fatalf("cols %d: %q renders %d activity rows, want %d", cols, label, len(above), want)
			}
			for _, row := range above {
				if visibleWidth(row) > cols {
					t.Fatalf("cols %d: activity row overflows: %q", cols, stripANSI(row))
				}
			}
			if plain := stripANSI(above[0]); !strings.Contains(plain, "3s") {
				t.Fatalf("cols %d: elapsed time lost for %q: %q", cols, label, plain)
			}
		}
	}
}
