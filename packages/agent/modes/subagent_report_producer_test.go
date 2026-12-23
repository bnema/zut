package modes

import (
	"strings"
	"testing"

	"github.com/bnema/zut/packages/agent/subagents"
	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/tui"
	"github.com/stretchr/testify/assert"
)

// The TUI recognises reports by shape because it cannot import the producer.
// These cases fail when the two drift apart.
func TestSubagentReportParsesProducerOutput(t *testing.T) {
	t.Setenv("ZUT_TOOL_ARG_WIDTH", "120")
	const (
		idA = "aaaaaaaa-1111-2222-3333-444444444444"
		idB = "bbbbbbbb-1111-2222-3333-444444444444"
		idC = "cccccccc-1111-2222-3333-444444444444"
	)
	longTask := "## Sample heading\n\n- step (one)\n- step 2) two — done\n\n```go\nfunc f() {}\n```\n" + strings.Repeat("detail ", 400)
	completion := func(id, status, task, errText, summary string, undelivered ...string) subagents.Completion {
		return subagents.Completion{AgentID: id, TurnID: "turn", Status: status, Task: task, Error: errText, Summary: summary, Undelivered: undelivered}
	}
	one := func(state string, details ...string) []string {
		return append(append([]string{"aaaaaaaa · " + state}, details...), "ctrl+o: details")
	}
	for _, tt := range []struct {
		name   string
		batch  []subagents.Completion
		active []string
		header string
		rows   []string
	}{
		{
			name:   "completed",
			batch:  []subagents.Completion{completion(idA, "completed", "Fix it", "", "All good.")},
			header: "subagent report aaaaaaaa · Fix it",
			rows:   one("completed"),
		},
		{
			name:   "failed",
			batch:  []subagents.Completion{completion(idA, "failed", "Fix it", "provider unavailable", "half")},
			header: "subagent report aaaaaaaa · Fix it ✗",
			rows:   one("failed", "error: provider unavailable"),
		},
		{
			name:   "interrupted",
			batch:  []subagents.Completion{completion(idA, "interrupted", "Fix it", "context canceled", "")},
			header: "subagent report aaaaaaaa · Fix it ⊘",
			rows:   one("interrupted", "error: context canceled"),
		},
		{
			name:   "dropped",
			batch:  []subagents.Completion{completion(idA, subagents.CompletionDropped, "add\ntests", "journal full", "")},
			header: "subagent report aaaaaaaa · add tests ⊘",
			rows:   one("dropped", "queued follow-up never started: add tests", "error: journal full"),
		},
		{
			name:   "undelivered",
			batch:  []subagents.Completion{completion(idA, "completed", "Fix it", "", "ok", "first", "second\nline")},
			header: "subagent report aaaaaaaa · Fix it",
			rows:   one("completed", "undelivered: 2 follow-ups"),
		},
		{
			name: "several agents with active siblings",
			batch: []subagents.Completion{
				completion(idA, "completed", "One", "", "ok"),
				completion(idB, "failed", "Two", "boom", ""),
			},
			active: []string{idC},
			header: "subagent report · 2 agents",
			rows:   []string{"✓ aaaaaaaa   completed  One", "✗ bbbbbbbb   failed     Two", "  error: boom", "ctrl+o: details"},
		},
		{
			name:   "long markdown task",
			batch:  []subagents.Completion{completion(idA, "completed", longTask, "", "ok")},
			header: "subagent report aaaaaaaa · ## Sample heading",
			rows:   one("completed"),
		},
		{
			name:   "multi-line summary and error",
			batch:  []subagents.Completion{completion(idA, "failed", "Fix it", "request failed (status 500):\nupstream (eu) gone", "line one\n- x: completed\n\n  undelivered: nothing")},
			header: "subagent report aaaaaaaa · Fix it ✗",
			rows:   one("failed", "error: request failed (status 500): upstream (eu) gone"),
		},
		{
			name:   "empty task and summary",
			batch:  []subagents.Completion{completion(idA, "completed", "", "", "")},
			header: "subagent report aaaaaaaa",
			rows:   one("completed"),
		},
	} {
		for name, instruction := range map[string]string{"with instruction": "Do the next thing.", "without instruction": ""} {
			t.Run(tt.name+"/"+name, func(t *testing.T) {
				text := subagents.FormatCompletionUpdateWithActive(tt.batch, tt.active, instruction)
				view := &tui.View{Theme: tui.Dark, Messages: []provider.Message{jumpTextMsg(provider.RoleUser, text)}}
				var got []string
				for _, row := range view.Build(100) {
					if row = strings.TrimRight(stripANSIBytes(row), " "); row != "" {
						got = append(got, row)
					}
				}
				want := []string{"  ▌ " + tt.header}
				for _, row := range tt.rows {
					want = append(want, "      "+row)
				}
				assert.Equal(t, want, got)
			})
		}
	}
}
