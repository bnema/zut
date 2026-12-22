package modes

import (
	"testing"
	"time"

	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/tui"
)

func TestNestedToolsResultPreservesContentAndMutations(t *testing.T) {
	calls := map[string]*tui.ToolCallView{"parent": {ID: "parent", Name: "codemode"}}
	var nested nestedTools
	now := time.Unix(100, 0)
	image := provider.ImageBlock{MimeType: "image/png", Data: []byte{1, 2, 3}}
	result := core.ToolResult{
		Content: []provider.Content{provider.TextBlock{Text: "caption"}, image},
		Context: provider.ToolContext{Mutates: []string{"a.go", "b.go"}},
	}
	changed := nested.apply(core.EvToolResult{ID: "parent", Result: result}, func(id string) *tui.ToolCallView { return calls[id] }, func() time.Time { return now })
	if changed == nil {
		t.Fatal("completed parent did not produce an updated tool view")
	}
	if len(changed.Content) != 2 {
		t.Fatalf("content blocks = %d, want 2", len(changed.Content))
	}
	if got, ok := changed.Content[1].(provider.ImageBlock); !ok || string(got.Data) != string(image.Data) {
		t.Fatalf("image block was not preserved: %#v", changed.Content[1])
	}
	if len(changed.MutatedFiles) != 2 || changed.MutatedFiles[0] != "a.go" || changed.MutatedFiles[1] != "b.go" {
		t.Fatalf("mutated files = %q", changed.MutatedFiles)
	}

	// The live call owns copies of the event's mutable result slices.
	result.Content[0] = provider.TextBlock{Text: "changed"}
	result.Context.Mutates[0] = "changed.go"
	if calls["parent"].Content[0].(provider.TextBlock).Text != "caption" {
		t.Fatal("result content aliases the owning live call")
	}
	if calls["parent"].MutatedFiles[0] != "a.go" {
		t.Fatal("mutated files alias the owning live call")
	}
}
