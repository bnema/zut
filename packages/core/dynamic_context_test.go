package core

import (
	"context"
	"strings"
	"testing"

	"github.com/bnema/zut/packages/provider"
)

func TestDynamicContextComposesHostAndExtensionContext(t *testing.T) {
	agent := NewAgent(&compactLifecycleClient{}, "test-model", "system", Registry{})
	agent.HostContext = func(context.Context) string { return "host inventory" }
	agent.BeforeTurnContext = func(context.Context, int) (bool, string, string) {
		return true, "", "extension data"
	}
	if err := agent.Prompt(context.Background(), "user message", nil, nil); err != nil {
		t.Fatal(err)
	}
	messages := agent.Messages()
	if len(messages) < 2 {
		t.Fatalf("messages = %#v", messages)
	}
	text, ok := messages[0].Content[0].(provider.TextBlock)
	if !ok {
		t.Fatalf("context content = %T", messages[0].Content[0])
	}
	for _, want := range []string{"host inventory", "[Extension context]", "extension data"} {
		if !strings.Contains(text.Text, want) {
			t.Fatalf("dynamic context missing %q: %q", want, text.Text)
		}
	}
}

// A paused native server tool call defers new context to the first boundary
// after it resolves; one-shot extension context must still reach the model.
func TestDynamicContextDeferredWhileNativeServerCallPending(t *testing.T) {
	paused := provider.Message{Role: provider.RoleAssistant, Content: []provider.Content{
		provider.ServerToolBlock{Provider: "anthropic", Kind: provider.ServerToolKindUse, ID: "srv-1"},
	}}
	contextRows := func(a *Agent) []string {
		var out []string
		for _, m := range a.Messages() {
			if isInternalContextMessage(m) {
				out = append(out, internalContextText(m))
			}
		}
		return out
	}

	t.Run("native advisor defers then delivers", func(t *testing.T) {
		a := NewAgent(&compactLifecycleClient{}, "test-model", "system", Registry{})
		a.SetServerAdvisor(&provider.NativeAdvisor{Model: "advisor"})
		a.RestoreMessages([]provider.Message{{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "task"}}}, paused})
		a.appendDynamicContext("", "one-shot")
		if rows := contextRows(a); len(rows) != 0 {
			t.Fatalf("context rows during pause = %q, want none", rows)
		}
		// The continuation resolved the call; the next boundary has no new
		// extension context of its own.
		a.RestoreMessages(append(a.Messages(), provider.Message{Role: provider.RoleAssistant, Content: []provider.Content{
			provider.ServerToolBlock{Provider: "anthropic", Kind: provider.ServerToolKindAdvisorResult, ID: "srv-1"},
		}}))
		a.appendDynamicContext("", "")
		rows := contextRows(a)
		if len(rows) != 1 || !strings.Contains(rows[0], "one-shot") {
			t.Fatalf("context rows = %q, want the deferred extension context", rows)
		}
	})

	t.Run("no native advisor does not defer", func(t *testing.T) {
		a := NewAgent(&compactLifecycleClient{}, "test-model", "system", Registry{})
		a.RestoreMessages([]provider.Message{{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "task"}}}, paused})
		a.appendDynamicContext("", "context")
		if rows := contextRows(a); len(rows) != 1 {
			t.Fatalf("context rows = %q, want the context delivered", rows)
		}
	})
}

func TestFirstDynamicContextPersistsAsTranscriptReplacement(t *testing.T) {
	client := &compactLifecycleClient{}
	agent := NewAgent(client, "test-model", "system", Registry{})
	session, err := NewSession(t.TempDir(), "/workspace", "test", "test-model", "test")
	if err != nil {
		t.Fatal(err)
	}
	agent.OnMessageAppended = func(message provider.Message) {
		if err := session.AppendMessage(message); err != nil {
			t.Fatal(err)
		}
	}
	agent.OnTranscriptCompacted = func(messages []provider.Message) {
		if err := session.AppendCompaction(messages); err != nil {
			t.Fatal(err)
		}
	}
	agent.BeforeTurnContext = func(context.Context, int) (bool, string, string) {
		return true, "", "accepted extension context"
	}
	if err := agent.Prompt(context.Background(), "accepted user message", nil, nil); err != nil {
		t.Fatal(err)
	}
	path := session.Path
	if err := session.Close(); err != nil {
		t.Fatal(err)
	}

	opened, messages, err := OpenSession(path)
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	if len(messages) < 2 || messages[0].Role != provider.RoleDeveloper || messages[1].Role != provider.RoleUser {
		t.Fatalf("restored messages = %#v, want developer context followed by accepted user message", messages)
	}
}
