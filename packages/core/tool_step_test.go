package core

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/bnema/zut/packages/provider"
)

func TestNestedStep(t *testing.T) {
	exit := 1
	text := func(s string) []provider.Content { return []provider.Content{provider.TextBlock{Text: s}} }
	for _, tc := range []struct {
		name   string
		args   string
		result ToolResult
		denied bool
		want   provider.ToolStep
	}{
		{"edit", `{"path":"a.go"}`, ToolResult{Details: map[string]any{"diff": "@@ -1,2 +1,3 @@\n a\n-b\n+c\n+d\n"}}, false,
			provider.ToolStep{Target: "a.go", Added: 2, Removed: 1, Diff: "@@ -1,2 +1,3 @@\n a\n-b\n+c\n+d\n"}},
		{"ast", `{"path":"src"}`, ToolResult{Details: map[string]any{"diff": "--- a/src/a.sql\n+++ b/src/a.sql\n@@ -1 +1 @@\n--- foo\n+++ foo\n--- a/src/b.go\n+++ b/src/b.go\n@@ -1,0 +2 @@\n+x\n"}}, false,
			provider.ToolStep{Target: "src", Added: 2, Removed: 1, Diff: "--- a/src/a.sql\n+++ b/src/a.sql\n@@ -1 +1 @@\n--- foo\n+++ foo\n--- a/src/b.go\n+++ b/src/b.go\n@@ -1,0 +2 @@\n+x\n"}},
		{"newline", `{"path":"a"}`, ToolResult{Details: map[string]any{"diff": "@@ -1,1 +1,1 @@\n-x\n\\ No newline at end of file\n+x\n"}}, false,
			provider.ToolStep{Target: "a", Added: 1, Removed: 1, Diff: "@@ -1,1 +1,1 @@\n-x\n\\ No newline at end of file\n+x\n"}},
		{"write", `{"path":"a.go"}`, ToolResult{Details: map[string]any{"added": 3}}, false, provider.ToolStep{Target: "a.go", Added: 3}},
		{"bash", `{"command":"cd '/w t' || exit\ngo test"}`, ToolResult{IsError: true, Content: text("$ go test"), Data: map[string]any{"output": "FAIL\n"}, Details: map[string]any{"exit_code": 1}}, false,
			provider.ToolStep{Target: "go test", IsError: true, ExitCode: &exit, Output: "FAIL"}},
		{"grep", `{"pattern":"x","path":"."}`, ToolResult{Content: text("a:1:x")}, false, provider.ToolStep{Target: "x"}},
		{"read", `{"path":"a"}`, ToolResult{IsError: true, Content: text("refused")}, true, provider.ToolStep{Target: "a", IsError: true, Denied: true, Output: "refused"}},
		{"odd", `[]`, ToolResult{}, false, provider.ToolStep{}},
	} {
		tc.want.Name, tc.want.DurationMS = tc.name, 5
		if got := nestedStep(tc.name, json.RawMessage(tc.args), tc.result, tc.denied, 5*time.Millisecond); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: got %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

func TestNestedStepIsBounded(t *testing.T) {
	args, _ := json.Marshal(map[string]string{"command": strings.Repeat("界", 500)})
	diff := "@@ -1,1 +1,9000 @@\n" + strings.Repeat("+界界\n", 9000)
	step := nestedStep("x", args, ToolResult{IsError: true, Details: map[string]any{"diff": diff}, Content: []provider.Content{provider.TextBlock{Text: strings.Repeat("界", 5000)}}}, false, 0)
	if len(step.Target) > maxStepTargetBytes+4 || len(step.Diff) > maxStepDiffBytes+4 || len(step.Output) > maxStepOutputBytes+4 {
		t.Fatalf("target=%d diff=%d output=%d", len(step.Target), len(step.Diff), len(step.Output))
	}
	if step.Added != 9000 || !utf8.ValidString(step.Target) || !utf8.ValidString(step.Output) || !strings.HasSuffix(step.Diff, "+界界\n...\n") {
		t.Fatalf("step = %+v", step)
	}
}

func TestToolActivityPersistence(t *testing.T) {
	want := &provider.ToolActivity{Steps: []provider.ToolStep{{Name: "edit", Target: "a.go", Added: 1, Diff: "@@ -0,0 +1,1 @@\n+a\n"}}, Untracked: true, Error: "boom"}
	raw, err := json.Marshal(provider.Message{Role: provider.RoleTool, Content: []provider.Content{
		provider.ToolResultBlock{CallID: "c", Content: []provider.Content{provider.TextBlock{Text: "ok"}}, Activity: want},
	}})
	if err != nil {
		t.Fatal(err)
	}
	message, err := DecodeMessageJSON(raw)
	if err != nil {
		t.Fatal(err)
	}
	if got := message.Content[0].(provider.ToolResultBlock).Activity; !reflect.DeepEqual(got, want) {
		t.Fatalf("activity = %+v", got)
	}
	// Unreadable display metadata must not lose the transcript.
	message, err = DecodeMessageJSON([]byte(`{"role":"tool","content":[{"call_id":"c","content":[{"text":"ok"}],"activity":{"steps":"future"}}]}`))
	if err != nil || message.Content[0].(provider.ToolResultBlock).Activity != nil {
		t.Fatalf("message = %+v, %v", message, err)
	}
}

func TestToolActivityIsNotSentToProviders(t *testing.T) {
	messages := []provider.Message{{Role: provider.RoleTool, Content: []provider.Content{
		provider.ToolResultBlock{CallID: "c", Content: []provider.Content{provider.TextBlock{Text: "ok"}},
			Activity: &provider.ToolActivity{Steps: []provider.ToolStep{{Name: "bash", Output: "display-only-sentinel"}}}},
	}}}
	raw, err := json.Marshal(projectToolResultMessages(messages))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "display-only-sentinel") {
		t.Fatalf("activity reached the provider request: %s", raw)
	}
	if messages[0].Content[0].(provider.ToolResultBlock).Activity == nil {
		t.Fatal("projection changed the durable transcript")
	}
}
