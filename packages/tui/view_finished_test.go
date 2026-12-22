package tui

import (
	"bytes"
	"encoding/json"
	"image"
	"image/png"
	"strings"
	"testing"
	"time"

	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
)

type finishedParityCase struct {
	name       string
	call       provider.ToolCallBlock
	result     provider.ToolResultBlock
	plan       *core.PlanUpdate
	preview    string
	livePath   string
	wantHeader string
}

func TestFinishedLiveAndTranscriptParity(t *testing.T) {
	imageBlock := finishedTestImage(t)
	longLine := strings.Repeat("x", 1000)
	activity := &provider.ToolActivity{Steps: []provider.ToolStep{{Name: "read", Target: "a.go"}}}
	plan := core.PlanUpdate{Plan: []core.PlanStep{{Step: "one", Status: core.PlanCompleted}}}
	subagentResult := `{"agents":[{"agent_id":"e18e0285-1234","state":"idle","profile":"worker"}],"total":1}`

	cases := []finishedParityCase{
		{
			name:   "read long first line and offset",
			call:   provider.ToolCallBlock{ID: "read", Name: "read", Arguments: json.RawMessage(`{"path":"a.go","offset":7}`)},
			result: provider.ToolResultBlock{CallID: "read", Content: []provider.Content{provider.TextBlock{Text: longLine + "\nb\nc"}}},
		},
		{
			name:   "bash multiline",
			call:   provider.ToolCallBlock{ID: "bash", Name: "bash", Arguments: json.RawMessage(`{"command":"printf 'a\\nb'"}`)},
			result: provider.ToolResultBlock{CallID: "bash", Content: []provider.Content{provider.TextBlock{Text: "$ printf 'a\\nb'\n\na\nb\n\n[exit 0]"}}},
		},
		{
			name:   "empty bash success",
			call:   provider.ToolCallBlock{ID: "empty-ok", Name: "bash", Arguments: json.RawMessage(`{"command":"true"}`)},
			result: provider.ToolResultBlock{CallID: "empty-ok"}, preview: "$ true\nstreaming",
		},
		{
			name:   "empty bash failure multiline command",
			call:   provider.ToolCallBlock{ID: "empty-err", Name: "bash", Arguments: json.RawMessage(`{"command":"first\nsecond"}`)},
			result: provider.ToolResultBlock{CallID: "empty-err", IsError: true}, preview: "$ first\nsecond\nstreaming",
		},
		{
			name:       "read with LivePath fallback",
			call:       provider.ToolCallBlock{ID: "read-fallback", Name: "read", Arguments: json.RawMessage(`{"path":"a.go","offset":7}`)},
			result:     provider.ToolResultBlock{CallID: "read-fallback", Content: []provider.Content{provider.TextBlock{Text: "foo\n"}}},
			livePath:   "a.go",
			wantHeader: "read a.go:7-",
		},
		{
			name:   "write",
			call:   provider.ToolCallBlock{ID: "write", Name: "write", Arguments: json.RawMessage(`{"path":"a.go","content":"package main\n"}`)},
			result: provider.ToolResultBlock{CallID: "write", Content: []provider.Content{provider.TextBlock{Text: "package main\n"}}, Context: provider.ToolContext{Mutates: []string{"a.go"}}},
		},
		{
			name:       "multiple mutated files",
			call:       provider.ToolCallBlock{ID: "multi", Name: "ast", Arguments: json.RawMessage(`{"path":"src","pattern":"old($A)","rewrite":"new($A)"}`)},
			result:     provider.ToolResultBlock{CallID: "multi", Content: []provider.Content{provider.TextBlock{Text: "-old\n+new\n"}}, Context: provider.ToolContext{Mutates: []string{"src/a.go", "src/b.go"}}},
			wantHeader: "2 files changed",
		},
		{
			name:   "edit diff",
			call:   provider.ToolCallBlock{ID: "edit", Name: "edit", Arguments: json.RawMessage(`{"path":"a.go","edits":[{"oldText":"old","newText":"new"}]}`)},
			result: provider.ToolResultBlock{CallID: "edit", Content: []provider.Content{provider.TextBlock{Text: "--- a/a.go\n+++ b/a.go\n@@ -1 +1 @@\n-old\n+new\n"}}, Context: provider.ToolContext{Mutates: []string{"a.go"}}},
		},
		{
			name:   "failed edit",
			call:   provider.ToolCallBlock{ID: "edit-fail", Name: "edit", Arguments: json.RawMessage(`{"path":"a.go","edits":[{"oldText":"old","newText":"new"}]}`)},
			result: provider.ToolResultBlock{CallID: "edit-fail", IsError: true, Content: []provider.Content{provider.TextBlock{Text: "old text not found"}}},
		},
		{
			name:   "codemode activity",
			call:   provider.ToolCallBlock{ID: "code", Name: "codemode", Arguments: json.RawMessage(`{"title":"Fix","code":"print('ok')"}`)},
			result: provider.ToolResultBlock{CallID: "code", Activity: activity, Timing: &provider.ToolTiming{Duration: 2 * time.Second}, Content: []provider.Content{provider.TextBlock{Text: "files changed:\n  a.go +1 -1"}}},
		},
		{
			name:   "plan",
			call:   provider.ToolCallBlock{ID: "plan", Name: "plan", Arguments: json.RawMessage(`{"action":"set"}`)},
			result: provider.ToolResultBlock{CallID: "plan", Content: []provider.Content{provider.TextBlock{Text: "Plan updated"}}}, plan: &plan,
		},
		{
			name:   "subagent",
			call:   provider.ToolCallBlock{ID: "subagent", Name: "subagent", Arguments: json.RawMessage(`{"action":"status"}`)},
			result: provider.ToolResultBlock{CallID: "subagent", Content: []provider.Content{provider.TextBlock{Text: subagentResult}}},
		},
		{
			name:   "subagent spawn",
			call:   provider.ToolCallBlock{ID: "subagent-spawn", Name: "subagent", Arguments: json.RawMessage(subagentTestSpawnArgs())},
			result: provider.ToolResultBlock{CallID: "subagent-spawn", Content: []provider.Content{provider.TextBlock{Text: subagentTestSpawnOutput()}}},
		},
		{
			name:   "subagent error",
			call:   provider.ToolCallBlock{ID: "subagent-error", Name: "subagent", Arguments: json.RawMessage(`{"action":"stop","agent_id":"e18e0285"}`)},
			result: provider.ToolResultBlock{CallID: "subagent-error", IsError: true, Content: []provider.Content{provider.TextBlock{Text: `subagent: no such agent "e18e0285"`}}},
		},
		{
			name:   "subagent long fallback",
			call:   provider.ToolCallBlock{ID: "subagent-fallback", Name: "subagent", Arguments: json.RawMessage(`{"action":"status"}`)},
			result: provider.ToolResultBlock{CallID: "subagent-fallback", Content: []provider.Content{provider.TextBlock{Text: strings.Repeat("first line with enough words to wrap\nsecond line\n\n", 12) + "last line"}}},
		},
		{
			name:   "image only",
			call:   provider.ToolCallBlock{ID: "image", Name: "read", Arguments: json.RawMessage(`{"path":"image.png"}`)},
			result: provider.ToolResultBlock{CallID: "image", Content: []provider.Content{imageBlock}},
		},
		{
			name:   "text and image",
			call:   provider.ToolCallBlock{ID: "both", Name: "read", Arguments: json.RawMessage(`{"path":"image.png"}`)},
			result: provider.ToolResultBlock{CallID: "both", Content: []provider.Content{provider.TextBlock{Text: "caption"}, imageBlock}},
		},
		{
			name:     "nested path is not a source path",
			call:     provider.ToolCallBlock{ID: "nested", Name: "mcp__fs__search", Arguments: json.RawMessage(`{"options":{"path":"a.go"},"query":"x"}`)},
			result:   provider.ToolResultBlock{CallID: "nested", Content: []provider.Content{provider.TextBlock{Text: "package main\nfunc x() {}\n"}}},
			livePath: "a.go",
		},
		{
			name:   "generic without arguments",
			call:   provider.ToolCallBlock{ID: "generic", Name: "custom"},
			result: provider.ToolResultBlock{CallID: "generic", Content: []provider.Content{provider.TextBlock{Text: "result"}}},
		},
		{
			name:   "blank only output",
			call:   provider.ToolCallBlock{ID: "blank", Name: "bash", Arguments: json.RawMessage(`{"command":"true"}`)},
			result: provider.ToolResultBlock{CallID: "blank", Content: []provider.Content{provider.TextBlock{Text: strings.Repeat("\n", 15)}}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, expand := range []bool{false, true} {
				for _, width := range []int{40, 100} {
					live, final := finishedParityViews(tc)
					live.ExpandAll, final.ExpandAll = expand, expand
					liveRows := live.RenderToolCall(finishedParityToolCall(tc), width)
					finalRows := final.renderMessage(final.Messages[1], width, false)
					if strings.Join(liveRows, "\n") != strings.Join(finalRows, "\n") {
						t.Fatalf("expand=%v width=%d rows differ\nlive:\n%s\nfinal:\n%s", expand, width, strings.Join(liveRows, "\n"), strings.Join(finalRows, "\n"))
					}
					if tc.wantHeader != "" && !strings.Contains(stripANSI(strings.Join(liveRows, "\n")), tc.wantHeader) {
						t.Fatalf("expand=%v width=%d: missing header %q in:\n%s", expand, width, tc.wantHeader, stripANSI(strings.Join(liveRows, "\n")))
					}
				}
			}
		})
	}
}

func finishedParityViews(tc finishedParityCase) (*View, *View) {
	planUpdates := map[string]core.PlanUpdate{}
	if tc.plan != nil {
		planUpdates[tc.call.ID] = *tc.plan
	}
	live := &View{Theme: Dark, PlanUpdates: planUpdates}
	final := &View{
		Theme: Dark, PlanUpdates: planUpdates,
		Messages: []provider.Message{
			{Role: provider.RoleAssistant, Content: []provider.Content{tc.call}},
			{Role: provider.RoleTool, Content: []provider.Content{tc.result}},
		},
	}
	final.refreshToolPaths()
	return live, final
}

func finishedParityToolCall(tc finishedParityCase) ToolCallView {
	return ToolCallView{
		ID: tc.call.ID, Name: tc.call.Name, Args: ShortArgs(tc.call.Name, tc.call.Arguments),
		RawJSONBuf: string(tc.call.Arguments), Result: toolBlocksText(tc.result.Content), Content: tc.result.Content,
		Done: true, Error: tc.result.IsError, Preview: tc.preview, Activity: tc.result.Activity,
		Timing: tc.result.Timing, LivePath: tc.livePath, MutatedFiles: tc.result.Context.Mutates,
	}
}

func finishedTestImage(t *testing.T) provider.ImageBlock {
	t.Helper()
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, image.NewRGBA(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatal(err)
	}
	return provider.ImageBlock{MimeType: "image/png", Data: encoded.Bytes()}
}
