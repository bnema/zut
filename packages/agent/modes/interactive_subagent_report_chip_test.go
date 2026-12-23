package modes

import (
	"testing"

	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/agent/session/sessionmocks"
	"github.com/bnema/zut/packages/tui"
	"github.com/stretchr/testify/assert"
)

func TestSlidingInChipSummarizesSubagentReports(t *testing.T) {
	t.Setenv("ZUT_TOOL_ARG_WIDTH", "120")
	const a = "- aaaaaaaa-1111-2222-3333-444444444444: completed — Sample task\n  final: SECRET"
	const b = "\n- bbbbbbbb-1111-2222-3333-444444444444: failed (boom)"
	for _, tt := range []struct {
		name  string
		input session.Input
		want  string
	}{
		{"one", session.Input{Text: "[auto-subagents update]\n" + a, HostEvent: true}, "sliding in: subagent report aaaaaaaa · Sample task"},
		{"several", session.Input{Text: "[auto-subagents update]\n" + a + b, HostEvent: true}, "sliding in: subagent report · 2 agents"},
		{"repeated agent", session.Input{Text: "[auto-subagents update]\n" + a + "\n" + a, HostEvent: true}, "sliding in: subagent report · 2 reports"},
		{"typed by user", session.Input{Text: "[auto-subagents update]\n" + a}, "sliding in: [auto-subagents update]"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			term := &alertTestTerminal{}
			i := newQueuePortInteractive(t, sessionmocks.NewMockPort(t), session.Snapshot{
				Info:  session.Info{Run: session.RunStateRunning},
				Queue: []session.QueuedInput{{Input: tt.input}},
			}, InteractiveConfig{Theme: tui.Dark, Terminal: term})
			i.rend = tui.NewRenderer(term)
			i.rend.Resize(term.Size())
			i.redraw()
			plain := stripANSIBytes(term.String())
			assert.Contains(t, plain, tt.want)
		})
	}
}
