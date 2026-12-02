package tui

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/bnema/zut/packages/provider"
)

// boxGlyphs are bordered-panel runes; tool renders must emit none.
const boxGlyphs = "┌└│┐┘"

func assertNoBoxGlyphs(t *testing.T, plain string) {
	t.Helper()
	if strings.ContainsAny(plain, boxGlyphs) {
		t.Fatalf("tool render contains box glyphs:\n%s", plain)
	}
}

func TestToolRenderDropsBorders(t *testing.T) {
	args := json.RawMessage(`{"command":"echo hi"}`)
	v := View{
		Theme: Dark,
		ToolCalls: []ToolCallView{
			{ID: "toolu_1", Name: "bash", Args: ShortArgs("bash", args), Result: "hi\n"},
		},
	}
	plain := stripANSI(strings.Join(v.Build(80), "\n"))
	assertNoBoxGlyphs(t, plain)
	if !strings.Contains(plain, "  ▌ bash echo hi") {
		t.Fatalf("missing flat header line:\n%s", plain)
	}
	if !strings.Contains(plain, "\n      hi") {
		t.Fatalf("body not indented under the header:\n%s", plain)
	}
}

func TestToolRenderLiveBodyHasNoBorders(t *testing.T) {
	args := json.RawMessage(`{"command":"printf 'start' && sleep 60"}`)
	v := View{
		Theme: Dark,
		ToolCalls: []ToolCallView{
			{ID: "toolu_1", Name: "bash", Args: ShortArgs("bash", args), RawJSONBuf: string(args)},
		},
	}
	plain := stripANSI(strings.Join(v.BuildLive(100), "\n"))
	assertNoBoxGlyphs(t, plain)
	if !strings.Contains(plain, "$ printf 'start'") {
		t.Fatalf("flat live body lost the streamed command:\n%s", plain)
	}
}

// Truncation + the ctrl+o expand footer must survive flat mode.
func TestToolRenderKeepsTruncationFooter(t *testing.T) {
	var b strings.Builder
	for i := 0; i < ToolCollapseLines+50; i++ {
		fmt.Fprintf(&b, "line %d\n", i)
	}
	args := json.RawMessage(`{"command":"seq 999"}`)
	collapsed := View{
		Theme: Dark,
		ToolCalls: []ToolCallView{
			{ID: "toolu_1", Name: "bash", Args: ShortArgs("bash", args), Result: b.String()},
		},
	}
	plain := stripANSI(strings.Join(collapsed.Build(80), "\n"))
	assertNoBoxGlyphs(t, plain)
	if !strings.Contains(plain, "ctrl+o to expand") {
		t.Fatalf("flat render dropped the truncation footer:\n%s", plain)
	}

	// ExpandAll shows everything and still has no borders.
	collapsed.ExpandAll = true
	full := stripANSI(strings.Join(collapsed.Build(80), "\n"))
	assertNoBoxGlyphs(t, full)
	if strings.Contains(full, "ctrl+o to expand") {
		t.Fatalf("expanded flat render should not show the footer:\n%s", full)
	}
	if !strings.Contains(full, fmt.Sprintf("line %d", ToolCollapseLines+40)) {
		t.Fatalf("expanded flat render is missing later lines:\n%s", full)
	}
}

// A finished tool result that comes back as a RoleTool message (the
// transcript path, distinct from the in-flight ToolCalls path) also
// renders flat.
func TestToolRenderTranscriptResult(t *testing.T) {
	callArgs := json.RawMessage(`{"command":"echo done"}`)
	v := View{
		Theme: Dark,
		Messages: []provider.Message{
			{
				Role: provider.RoleAssistant,
				Content: []provider.Content{
					provider.ToolCallBlock{ID: "toolu_1", Name: "bash", Arguments: callArgs},
				},
			},
			{
				Role: provider.RoleTool,
				Content: []provider.Content{
					provider.ToolResultBlock{CallID: "toolu_1", Content: []provider.Content{
						provider.TextBlock{Text: "done"},
					}},
				},
			},
		},
	}
	plain := stripANSI(strings.Join(v.Build(80), "\n"))
	assertNoBoxGlyphs(t, plain)
	if !strings.Contains(plain, "bash") || !strings.Contains(plain, "done") {
		t.Fatalf("flat transcript result lost header or output:\n%s", plain)
	}
}

// The bash header already names the command, so the "$ command" echo
// at the top of the result only shows once ctrl+o expands the view.
func TestBashResultHidesCommandEchoUntilExpanded(t *testing.T) {
	command := "cat <<'EOF'\nhello\nEOF"
	args, _ := json.Marshal(map[string]string{"command": command})
	result := "$ " + command + "\n\nhello\n\n[exit 0]"
	views := map[string]func() *View{
		"live": func() *View {
			return &View{Theme: Dark, ToolCalls: []ToolCallView{{
				ID: "t1", Name: "bash", Args: ShortArgs("bash", args), RawJSONBuf: string(args), Result: result, Done: true,
			}}}
		},
		"transcript": func() *View {
			return &View{Theme: Dark, Messages: []provider.Message{
				{Role: provider.RoleAssistant, Content: []provider.Content{
					provider.ToolCallBlock{ID: "t1", Name: "bash", Arguments: args},
				}},
				{Role: provider.RoleTool, Content: []provider.Content{
					provider.ToolResultBlock{CallID: "t1", Content: []provider.Content{provider.TextBlock{Text: result}}},
				}},
			}}
		},
	}
	for name, build := range views {
		t.Run(name, func(t *testing.T) {
			// One view toggled both ways so warm render caches are covered.
			v := build()
			for _, expand := range []bool{false, true, false} {
				v.ExpandAll = expand
				styled := strings.Join(v.Build(80), "\n")
				plain := stripANSI(styled)
				if expand {
					if !strings.Contains(styled, Dark.FGColor(Dark.Accent, "$ cat <<'EOF'")) || !strings.Contains(plain, "\n      EOF") {
						t.Fatalf("expanded bash result should show the full styled command:\n%q", styled)
					}
					continue
				}
				if strings.Contains(plain, "$ cat") || strings.Contains(plain, "      EOF") {
					t.Fatalf("collapsed bash result repeats the command:\n%s", plain)
				}
				if !strings.Contains(plain, "\n      hello") {
					t.Fatalf("collapsed bash result lost its output:\n%s", plain)
				}
				if !strings.Contains(styled, Dark.FGColor(Dark.Muted, "[exit 0]")) {
					t.Fatalf("collapsed bash footer lost its muted style:\n%q", styled)
				}
			}
		})
	}
}

func TestDropBashEcho(t *testing.T) {
	const result = "$ pwd\n\n/tmp\n\n[exit 0]"
	for _, tc := range []struct {
		name, tool, args, text, want string
		echo                         bool
	}{
		{"strips echo", "bash", `{"command":"pwd"}`, result, "/tmp\n\n[exit 0]", false},
		{"tool name casing", "Bash", `{"command":"pwd"}`, result, "/tmp\n\n[exit 0]", false},
		{"spaced JSON", "bash", `{"command" : "pwd", "timeout": 1}`, result, "/tmp\n\n[exit 0]", false},
		{"no output", "bash", `{"command":"true"}`, "$ true\n\n[exit 0]", "[exit 0]", false},
		{"malformed args", "bash", `{"command":"pw`, result, result, true},
		{"missing args", "bash", ``, result, result, true},
		{"mismatched echo", "bash", `{"command":"ls"}`, result, result, true},
		{"no echo", "bash", `{"command":"pwd"}`, "exec failed", "exec failed", false},
		{"guard denial", "bash", `{"command":"pwd"}`, "$ pwd\n\nDenied by policy", "$ pwd\n\nDenied by policy", false},
		{"timeout footer", "bash", `{"command":"pwd"}`, "$ pwd\n\n[timed out after 5 seconds]", "[timed out after 5 seconds]", false},
		{"footer-like denial", "bash", `{"command":"pwd"}`, "$ pwd\n\n[exit blocked by policy]", "$ pwd\n\n[exit blocked by policy]", false},
		{"truncated footer", "bash", `{"command":"pwd"}`, "$ pwd\n\n/tmp\n\n[exit 1] (full output: /tmp/out.txt)", "/tmp\n\n[exit 1] (full output: /tmp/out.txt)", false},
		{"other tool", "python", `{"command":"pwd"}`, result, result, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := &View{}
			got, echo := v.dropBashEcho(toolIdentity{name: tc.tool, args: json.RawMessage(tc.args)}, tc.text)
			if got != tc.want || echo != tc.echo {
				t.Fatalf("dropBashEcho = %q, %v; want %q, %v", got, echo, tc.want, tc.echo)
			}
		})
	}
}

// Once the echo is gone, stdout that starts with "$ " is output, not the
// command, so it keeps the output color.
func TestCollapsedBashOutputStartingWithPromptIsOutput(t *testing.T) {
	args := json.RawMessage(`{"command":"echo '$ hi'"}`)
	v := View{Theme: Dark, ToolCalls: []ToolCallView{{
		ID: "t1", Name: "bash", RawJSONBuf: string(args), Result: "$ echo '$ hi'\n\n$ hi\n\n[exit 0]", Done: true,
	}}}
	if styled := strings.Join(v.Build(80), "\n"); !strings.Contains(styled, Dark.FGColor(Dark.ToolOut, "$ hi")) {
		t.Fatalf("stdout starting with $ was styled as the command:\n%q", styled)
	}
}

// Without its "$ " echo, bash output must still render as plain rows:
// "--- " or "+foo" lines are not a diff, even in a collapsed preview.
func TestCollapsedBashOutputIsNotSniffedAsDiff(t *testing.T) {
	args, _ := json.Marshal(map[string]string{"command": "git diff"})
	var out strings.Builder
	out.WriteString("$ git diff\n\n--- a/x\n+++ b/x\n-rw-r--r-- old\n+foo\n")
	for i := 0; i < ToolCollapseLines+20; i++ {
		fmt.Fprintf(&out, "line %d\n", i)
	}
	out.WriteString("\n[exit 0]")
	v := View{Theme: Dark, Messages: []provider.Message{
		{Role: provider.RoleAssistant, Content: []provider.Content{
			provider.ToolCallBlock{ID: "t1", Name: "bash", Arguments: args},
		}},
		{Role: provider.RoleTool, Content: []provider.Content{
			provider.ToolResultBlock{CallID: "t1", Content: []provider.Content{provider.TextBlock{Text: out.String()}}},
		}},
	}}
	styled := strings.Join(v.Build(80), "\n")
	plain := stripANSI(styled)
	if strings.Contains(plain, "$ git diff") {
		t.Fatalf("collapsed bash result repeats the command:\n%s", plain)
	}
	if !strings.Contains(styled, Dark.FGColor(Dark.ToolOut, "+foo")) || !strings.Contains(styled, Dark.FGColor(Dark.ToolOut, "-rw-r--r-- old")) {
		t.Fatalf("bash output rendered as diff rows:\n%q", styled)
	}
}
