package modes

import (
	"testing"

	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
)

func TestInteractiveSnapshotRestorePreservesResultContent(t *testing.T) {
	i := NewInteractive(InteractiveConfig{})
	image := provider.ImageBlock{MimeType: "image/png", Data: []byte{1, 2, 3}}
	result := &core.ToolResult{
		Content: []provider.Content{provider.TextBlock{Text: "caption"}, image},
		Context: provider.ToolContext{Mutates: []string{"a.go"}},
	}
	i.mu.Lock()
	i.hydrateLocked(session.Snapshot{Live: session.LiveTurn{Tools: []session.LiveTool{{
		ID: "call", Name: "read", Args: []byte(`{"path":"a.go"}`), State: "done", Result: result,
	}}}})
	i.mu.Unlock()

	call := i.toolCalls["call"]
	if call == nil {
		t.Fatal("snapshot tool call was not restored")
	}
	if len(call.Content) != 2 || len(call.MutatedFiles) != 1 || call.MutatedFiles[0] != "a.go" {
		t.Fatalf("restored result metadata = content %d, mutations %q", len(call.Content), call.MutatedFiles)
	}
	result.Content[0] = provider.TextBlock{Text: "changed"}
	result.Context.Mutates[0] = "changed.go"
	if call.Content[0].(provider.TextBlock).Text != "caption" || call.MutatedFiles[0] != "a.go" {
		t.Fatal("restored call aliases snapshot result slices")
	}
}
