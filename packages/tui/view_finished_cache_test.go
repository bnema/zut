package tui

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
)

func TestFinishedPlanSnapshotRendersBeforeResult(t *testing.T) {
	view := &View{Theme: Dark, PlanUpdates: map[string]core.PlanUpdate{
		"plan": {Plan: []core.PlanStep{{Step: "accepted already", Status: core.PlanInProgress}}},
	}}
	rows := view.RenderToolCall(ToolCallView{ID: "plan", Name: "plan", RawJSONBuf: `{"action":"update"}`}, 80)
	plain := stripANSI(strings.Join(rows, "\n"))
	if !strings.Contains(plain, "accepted already") || strings.Contains(plain, "plan update") {
		t.Fatalf("existing snapshot was not rendered before result:\n%s", plain)
	}

	delete(view.PlanUpdates, "plan")
	view.PlanRevision++
	rows = view.RenderToolCall(ToolCallView{ID: "plan", Name: "plan", RawJSONBuf: `{"action":"update"}`}, 80)
	if plain := stripANSI(strings.Join(rows, "\n")); !strings.Contains(plain, "plan update") {
		t.Fatalf("missing snapshot did not use compact fallback: %s", plain)
	}
}

func TestFinishedOneLineReadKeepsGutterWhenCollapsed(t *testing.T) {
	call := provider.ToolCallBlock{ID: "read", Name: "read", Arguments: json.RawMessage(`{"path":"a.go","offset":7}`)}
	result := provider.ToolResultBlock{CallID: "read", Content: []provider.Content{provider.TextBlock{Text: "foo\n"}}}
	for _, expand := range []bool{false, true} {
		view := &View{Theme: Dark, ExpandAll: expand, Messages: []provider.Message{
			{Role: provider.RoleAssistant, Content: []provider.Content{call}},
			{Role: provider.RoleTool, Content: []provider.Content{result}},
		}}
		plain := stripANSI(strings.Join(view.Build(40), "\n"))
		if !strings.Contains(plain, "7 ") || !strings.Contains(plain, "foo") {
			t.Fatalf("expand=%v: one-line read lost its gutter:\n%s", expand, plain)
		}
	}
}

func TestFinishedPlanLiveCacheFollowsPlanRevisionOnly(t *testing.T) {
	planCall := ToolCallView{ID: "plan", Name: "plan", Done: true}
	bashCall := ToolCallView{ID: "bash", Name: "bash", Args: "true", RawJSONBuf: `{"command":"true"}`, Done: true}
	view := &View{Theme: Dark, ToolCalls: []ToolCallView{planCall, bashCall}}
	view.PlanUpdates = map[string]core.PlanUpdate{"plan": {Plan: []core.PlanStep{{Step: "old", Status: core.PlanPending}}}}
	view.BuildLive(80)
	bashKeyCount := 0
	for key := range view.liveRenderCache {
		if key.callID == "bash" {
			bashKeyCount++
			if key.planRev != 0 {
				t.Fatalf("non-plan cache key includes plan revision: %+v", key)
			}
		}
	}
	if bashKeyCount != 1 {
		t.Fatalf("bash cache entries = %d, want 1", bashKeyCount)
	}

	view.PlanUpdates["plan"] = core.PlanUpdate{Plan: []core.PlanStep{{Step: "new", Status: core.PlanInProgress}}}
	view.PlanRevision++
	rows := stripANSI(strings.Join(view.BuildLive(80), "\n"))
	if !strings.Contains(rows, "new") || strings.Contains(rows, "old") {
		t.Fatalf("plan snapshot did not invalidate live cache:\n%s", rows)
	}
	bashKeyCount = 0
	for key := range view.liveRenderCache {
		if key.callID == "bash" {
			bashKeyCount++
		}
	}
	if bashKeyCount != 1 {
		t.Fatalf("plan update re-rendered bash: entries = %d", bashKeyCount)
	}
}

func TestFinishedBlankOutputDoesNotCollapse(t *testing.T) {
	for _, text := range []string{"", "\n", strings.Repeat("\n", 15), "first\n\nlast\n\n\n"} {
		view := &View{Theme: Dark}
		blocks := []provider.Content{provider.TextBlock{Text: text}}
		rows := view.renderToolResultContent(toolIdentity{name: "bash"}, blocks, 40, Dark.ToolOut, "", 1, modeDefault)
		joined := stripANSI(strings.Join(rows, "\n"))
		if strings.Contains(joined, "more lines") {
			t.Fatalf("text %q produced a collapse footer:\n%s", text, joined)
		}
		if text == "first\n\nlast\n\n\n" && !strings.Contains(joined, "first\n    \n    last") {
			t.Fatalf("inner blank line was removed:\n%s", joined)
		}
	}
}

func TestFinishedCollapseIgnoresFinalNewline(t *testing.T) {
	for _, name := range []string{"bash", "read"} {
		for _, tt := range []struct {
			lines  int
			footer string
		}{
			{lines: 12},
			{lines: 20, footer: "... (10 more lines, 20 total, ctrl+o to expand)"},
		} {
			blocks := []provider.Content{provider.TextBlock{Text: strings.Repeat("line\n", tt.lines)}}
			rows := (&View{Theme: Dark}).renderToolResultContent(toolIdentity{name: name}, blocks, 60, Dark.ToolOut, "a.txt", 1, modeDefault)
			joined := stripANSI(strings.Join(rows, "\n"))
			if strings.Contains(joined, "more lines") != (tt.footer != "") || !strings.Contains(joined, tt.footer) {
				t.Errorf("%s with %d lines, want footer %q:\n%s", name, tt.lines, tt.footer, joined)
			}
		}
	}
}

func TestFinishedTrailingBlankContentBoundary(t *testing.T) {
	image := finishedTestImage(t)
	for _, tt := range []struct {
		name   string
		blocks []provider.Content
		want   int
	}{
		{name: "blank blocks", blocks: []provider.Content{provider.TextBlock{Text: "first"}, provider.TextBlock{Text: "\n"}, provider.TextBlock{Text: " \n"}}, want: 1},
		{name: "image boundary", blocks: []provider.Content{provider.TextBlock{Text: "before\n\n"}, image, provider.TextBlock{Text: "\n"}}, want: 2},
		{name: "blank before image stays", blocks: []provider.Content{provider.TextBlock{Text: "\n"}, image}, want: 2},
		{name: "all blank", blocks: []provider.Content{provider.TextBlock{Text: "\n"}, provider.TextBlock{Text: " "}}, want: 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := trimTrailingBlankContent(tt.blocks)
			if len(got) != tt.want {
				t.Fatalf("len = %d, want %d: %#v", len(got), tt.want, got)
			}
		})
	}

	// Text before an image boundary is not trimmed, even when blank text
	// follows the image.
	beforeImage := trimTrailingBlankContent([]provider.Content{provider.TextBlock{Text: "before\n\n"}, image, provider.TextBlock{Text: "\n"}})
	if len(beforeImage) != 2 || beforeImage[0].(provider.TextBlock).Text != "before\n\n" {
		t.Fatalf("text before image boundary changed: %#v", beforeImage)
	}

	// A final newline is preserved so a one-line read keeps its file gutter.
	blocks := []provider.Content{provider.TextBlock{Text: "foo\n"}}
	got := trimTrailingBlankContent(blocks)
	if len(got) != 1 || got[0].(provider.TextBlock).Text != "foo\n" {
		t.Fatalf("final newline changed renderer input: %#v", got)
	}
}

func TestFinishedTrimPreservesGraphicsAndImageRows(t *testing.T) {
	graphics := []string{
		"\x1b_Ga=T,f=100;AAAA\x1b\\",
		"\x1b]1337;File=inline=1:AAAA\a",
		"\x1bP0;1;1q\"1;1;1;1\"\\",
		imageFootprintSentinel + "2" + imageFootprintSentinel,
		imageFootprintSentinel,
	}
	for _, row := range graphics {
		block := []string{"", row, ""}
		got := trimFinishedToolRows(block)
		if len(got) != 1 || got[0] != row {
			t.Fatalf("graphics row %q was trimmed: %q", row, got)
		}
	}
	if got := trimFinishedToolRows([]string{"", "\x1b[31m\x1b[0m", ""}); len(got) != 0 {
		t.Fatalf("ordinary SGR-only blank rows were not trimmed: %q", got)
	}
}

func TestFinishedImageMimeTypeIsSanitized(t *testing.T) {
	view := &View{Theme: Dark}
	block := finishedTestImage(t)
	block.MimeType = "image/png\x1b[2J\x1b]0;title\a"
	rows := view.renderImageBlock(block, 80)
	joined := strings.Join(rows, "\n")
	if strings.Contains(joined, "\x1b[2J") || strings.Contains(joined, "\x1b]0;title") {
		t.Fatalf("MIME escape reached caption: %q", joined)
	}
	if !strings.Contains(stripANSI(joined), "image - image/png") {
		t.Fatalf("sanitized MIME caption missing: %q", stripANSI(joined))
	}
}

func TestFinishedMessageCacheIncludesCallArguments(t *testing.T) {
	messages := []provider.Message{
		{Role: provider.RoleAssistant, Content: []provider.Content{provider.ToolCallBlock{ID: "read", Name: "read", Arguments: json.RawMessage(`{"path":"old.go"}`)}}},
		{Role: provider.RoleTool, Content: []provider.Content{provider.ToolResultBlock{CallID: "read", Content: []provider.Content{provider.TextBlock{Text: "same result"}}}}},
	}
	view := &View{Theme: Dark, Messages: messages}
	first := stripANSI(strings.Join(view.Build(80), "\n"))
	if !strings.Contains(first, "old.go") {
		t.Fatalf("initial header missing old path:\n%s", first)
	}
	messages[0].Content[0] = provider.ToolCallBlock{ID: "read", Name: "read", Arguments: json.RawMessage(`{"path":"new.go"}`)}
	view.Messages = messages
	view.refreshToolPaths()
	second := stripANSI(strings.Join(view.Build(80), "\n"))
	if !strings.Contains(second, "new.go") || strings.Contains(second, "old.go") {
		t.Fatalf("changed arguments reused stale header:\n%s", second)
	}
}

func TestFinishedDonePrunesLiveStateAndPreview(t *testing.T) {
	view := &View{Theme: Dark, ToolCalls: []ToolCallView{{
		ID: "write", Name: "write", RawJSONBuf: `{"path":"a.go","content":"old"}`,
		LivePath: "a.go", Preview: "streaming preview", Done: true,
	}}}
	view.liveBodyHigh = map[string]int{"write": 20}
	view.liveCode = map[string]*liveCodeState{"write:0": {}}
	rows := stripANSI(strings.Join(view.BuildLive(80), "\n"))
	if strings.Contains(rows, "streaming preview") || strings.Contains(rows, "writing") {
		t.Fatalf("done call rendered streaming preview:\n%s", rows)
	}
	if _, ok := view.liveBodyHigh["write"]; ok {
		t.Fatal("done call retained high-water padding")
	}
	if _, ok := view.liveCode["write:0"]; ok {
		t.Fatal("done call retained live code state")
	}
}

func TestFinishedGenericErrorRowFitsNarrowWidths(t *testing.T) {
	for width := 1; width <= 14; width++ {
		view := &View{Theme: Dark}
		rows := view.renderFinishedTool(finishedToolInput{
			name: "bash", args: json.RawMessage(`{"command":"x"}`), label: "bash x",
			content: []provider.Content{provider.TextBlock{Text: "boom"}}, isError: true,
		}, width)
		for _, row := range rows {
			if got := visibleWidth(row); got > width {
				t.Fatalf("width %d: error row is %d cells: %q", width, got, stripANSI(row))
			}
		}
	}
}

func TestFinishedMessageHashSeparatesBlocksAndMutations(t *testing.T) {
	message := func(blocks ...provider.Content) provider.Message {
		return provider.Message{Role: provider.RoleTool, Content: []provider.Content{provider.ToolResultBlock{CallID: "call", Content: blocks}}}
	}
	joined := message(provider.TextBlock{Text: "ab"})
	split := message(provider.TextBlock{Text: "a"}, provider.TextBlock{Text: "b"})
	if hashMessage(joined) == hashMessage(split) {
		t.Fatal("joined and split text blocks share a hash")
	}
	textAndImage := message(provider.TextBlock{Text: "a"}, finishedTestImage(t))
	imageAndText := message(finishedTestImage(t), provider.TextBlock{Text: "a"})
	if hashMessage(textAndImage) == hashMessage(imageAndText) {
		t.Fatal("block order/type does not affect hash")
	}

	withMutation := message(provider.TextBlock{Text: "same"})
	withMutation.Content[0] = provider.ToolResultBlock{CallID: "call", Content: []provider.Content{provider.TextBlock{Text: "same"}}, Context: provider.ToolContext{Mutates: []string{"a.go"}}}
	withoutMutation := message(provider.TextBlock{Text: "same"})
	if hashMessage(withMutation) == hashMessage(withoutMutation) {
		t.Fatal("Context.Mutates does not affect hash")
	}

	messages := []provider.Message{joined, split}
	if got, want := hashMessagePrefix(messages, 1), appendMessageHash(fnv64aInit, hashMessage(messages[0])); got != want {
		t.Fatalf("prefix hash is inconsistent with hashMessage: got %x want %x", got, want)
	}
	if hashMessagePrefix(messages, 2) == hashMessagePrefix(messages, 1) {
		t.Fatal("prefix hash ignored the second, differently shaped message")
	}
}

func TestFinishedLiveHashIncludesContentBlocks(t *testing.T) {
	call := ToolCallView{ID: "image", Name: "read", Result: "same"}
	first := hashLiveTool(call)
	call.Content = []provider.Content{finishedTestImage(t)}
	second := hashLiveTool(call)
	if first == second {
		t.Fatal("image content did not change live hash")
	}
	call.Content = []provider.Content{}
	if got := hashLiveTool(call); got != first {
		t.Fatal("empty Content must fall back to Result like nil Content")
	}
	call.Content = []provider.Content{provider.TextBlock{Text: "different"}}
	third := hashLiveTool(call)
	if first == third {
		t.Fatal("changed content block did not change live hash")
	}
}
