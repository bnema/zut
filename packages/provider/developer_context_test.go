package provider

import (
	"encoding/json"
	"testing"
)

func TestSystemWithDeveloperContextKeepsDeveloperMessagesInPlace(t *testing.T) {
	stable, dynamic, messages := systemWithDeveloperContext(Request{
		System:        "stable instructions",
		SystemContext: "session context",
		Messages: []Message{
			{Role: RoleDeveloper, Content: []Content{TextBlock{Text: "dynamic host context"}}},
			{Role: RoleUser, Content: []Content{TextBlock{Text: "user task"}}},
			{Role: RoleDeveloper, Content: []Content{TextBlock{Text: "  "}}},
		},
	})
	if stable != "stable instructions" {
		t.Fatalf("stable = %q", stable)
	}
	if dynamic != "session context" {
		t.Fatalf("dynamic = %q, want only Request.SystemContext", dynamic)
	}
	if len(messages) != 2 || messages[0].Role != RoleUser || messages[1].Role != RoleUser {
		t.Fatalf("messages = %#v, want reminder then user task", messages)
	}
	if got := messages[0].Content[0].(TextBlock).Text; got != "<system-reminder>\ndynamic host context\n</system-reminder>" {
		t.Fatalf("reminder = %q", got)
	}
}

func TestAnthropicDeveloperContextStaysOutOfSystemPrompt(t *testing.T) {
	req, err := (&anthropicClient{}).buildRequest(Request{
		Model:  "claude-sonnet-4-5",
		System: "stable instructions",
		Messages: []Message{
			{Role: RoleDeveloper, Content: []Content{TextBlock{Text: "dynamic host context"}}},
			{Role: RoleUser, Content: []Content{TextBlock{Text: "user task"}}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(req.System) != 1 || req.System[0].Text != "stable instructions" || req.System[0].CacheControl == nil {
		t.Fatalf("system blocks = %#v, want only the stable prompt", req.System)
	}
	if len(req.Messages) != 2 || req.Messages[0].Role != "user" || req.Messages[1].Role != "user" {
		t.Fatalf("messages = %#v", req.Messages)
	}
	if got := req.Messages[0].Content[0].(anthTextBlock).Text; got != "<system-reminder>\ndynamic host context\n</system-reminder>" {
		t.Fatalf("reminder = %q", got)
	}
}

// Resume trimming can carry deferred-tool activation markers onto a retained
// developer row; projecting it must keep the tool active.
func TestAnthropicDeveloperContextKeepsActivatedTools(t *testing.T) {
	deferred := Tool{Name: "lsp", Deferred: true, Schema: json.RawMessage(`{"type":"object"}`)}
	for _, text := range []string{"host context", ""} {
		req, err := (&anthropicClient{}).buildRequest(Request{
			Model: "claude-sonnet-4-5",
			Tools: []Tool{deferred},
			Messages: []Message{
				{Role: RoleDeveloper, Content: []Content{TextBlock{Text: text}}, AddedToolNames: []string{"lsp"}},
				{Role: RoleUser, Content: []Content{TextBlock{Text: "user task"}}},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(req.Tools) != 1 {
			t.Fatalf("text %q: tools = %#v, want the activated deferred tool", text, req.Tools)
		}
		for _, m := range req.Messages {
			if len(m.Content) == 0 {
				t.Fatalf("text %q: empty wire message %#v", text, req.Messages)
			}
		}
	}
}

// A changed host context must append, never rewrite, the request prefix:
// everything before the new reminder stays byte-identical so the prompt
// cache written by the previous request still matches.
func TestAnthropicDeveloperContextChangePreservesRequestPrefix(t *testing.T) {
	call := ToolCallBlock{ID: "call-1", Name: "read", Arguments: json.RawMessage(`{"path":"a"}`)}
	history := []Message{
		{Role: RoleDeveloper, Content: []Content{TextBlock{Text: "worktrees: a"}}},
		{Role: RoleUser, Content: []Content{TextBlock{Text: "user task"}}},
		{Role: RoleAssistant, Content: []Content{call}},
		{Role: RoleTool, Content: []Content{ToolResultBlock{CallID: "call-1", Content: []Content{TextBlock{Text: "file"}}}}},
	}
	tools := []Tool{{Name: "read", Schema: json.RawMessage(`{"type":"object"}`)}}
	build := func(messages []Message) *anthRequest {
		t.Helper()
		req, err := (&anthropicClient{oauthTok: "synthetic"}).buildRequest(Request{
			Model: "claude-sonnet-4-5", System: "stable instructions", Messages: messages, Tools: tools,
		})
		if err != nil {
			t.Fatal(err)
		}
		return req
	}
	before := build(history)
	changed := append(append([]Message(nil), history...), Message{Role: RoleDeveloper, Content: []Content{TextBlock{Text: "worktrees: a, b"}}})
	after := build(changed)

	if !jsonEqual(t, before.System, after.System) || !jsonEqual(t, before.Tools, after.Tools) {
		t.Fatalf("system or tools changed:\nbefore %#v %#v\nafter  %#v %#v", before.System, before.Tools, after.System, after.Tools)
	}
	if len(after.Messages) != len(before.Messages)+1 {
		t.Fatalf("messages = %d, want %d", len(after.Messages), len(before.Messages)+1)
	}
	// Only the moving cache breakpoint may differ in the shared prefix.
	for i := range before.Messages {
		if !jsonEqual(t, withoutCacheControl(t, before.Messages[i]), withoutCacheControl(t, after.Messages[i])) {
			t.Fatalf("message %d changed:\nbefore %#v\nafter  %#v", i, before.Messages[i], after.Messages[i])
		}
	}
	last := after.Messages[len(after.Messages)-1]
	if last.Role != "user" || last.Content[0].(anthTextBlock).Text != "<system-reminder>\nworktrees: a, b\n</system-reminder>" {
		t.Fatalf("last message = %#v, want the new reminder", last)
	}
}

// withoutCacheControl returns v as decoded JSON with every cache_control
// marker removed.
func withoutCacheControl(t *testing.T, v any) any {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	var strip func(any)
	strip = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			delete(x, "cache_control")
			for _, child := range x {
				strip(child)
			}
		case []any:
			for _, child := range x {
				strip(child)
			}
		}
	}
	strip(decoded)
	return decoded
}

func jsonEqual(t *testing.T, a, b any) bool {
	t.Helper()
	x, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	y, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	return string(x) == string(y)
}

func TestOpenAICompatUsesSystemRoleForDeepSeekDeveloperContext(t *testing.T) {
	tests := []struct {
		name   string
		client *openaiClient
		model  string
		want   string
	}{
		{name: "direct DeepSeek", client: NewDeepSeek("key", "").(*openaiClient), model: "deepseek-v4-flash", want: "system"},
		{name: "OpenCode Go DeepSeek", client: NewOpenAICompat(ProviderOpenCodeGo, "key", "https://example.test/v1", "").(*openaiClient), model: "deepseek/deepseek-v4.1-flash", want: "system"},
		{name: "OpenCode Go other model", client: NewOpenAICompat(ProviderOpenCodeGo, "key", "https://example.test/v1", "").(*openaiClient), model: "other/model", want: "developer"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			req, err := test.client.buildRequest(Request{
				Model: test.model,
				Messages: []Message{
					{Role: RoleDeveloper, Content: []Content{TextBlock{Text: "dynamic host context"}}},
					{Role: RoleUser, Content: []Content{TextBlock{Text: "user task"}}},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			if len(req.Messages) != 2 || req.Messages[0].Role != test.want || req.Messages[0].Content != "dynamic host context" {
				t.Fatalf("messages = %#v, want developer context as %q", req.Messages, test.want)
			}
		})
	}
}

func TestBedrockDeveloperContextStaysOutOfSystemPrompt(t *testing.T) {
	req, err := (&bedrockClient{region: "us-east-1"}).buildRequest(Request{
		Model:  "anthropic.claude-sonnet-4-5-20250929-v1:0",
		System: "stable instructions",
		Messages: []Message{
			{Role: RoleDeveloper, Content: []Content{TextBlock{Text: "dynamic host context"}}},
			{Role: RoleUser, Content: []Content{TextBlock{Text: "user task"}}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(req.System) != 2 || req.System[0]["text"] != "stable instructions" || req.System[1]["cachePoint"] == nil {
		t.Fatalf("system blocks = %#v", req.System)
	}
	if len(req.Messages) == 0 || req.Messages[0].Role != "user" || req.Messages[0].Content[0]["text"] != "<system-reminder>\ndynamic host context\n</system-reminder>" {
		t.Fatalf("messages = %#v, want the reminder first", req.Messages)
	}
}
