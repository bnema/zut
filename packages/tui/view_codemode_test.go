package tui

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/bnema/zut/packages/provider"
)

func TestShortArgsPythonCode(t *testing.T) {
	for _, tool := range []string{"codemode", "python"} {
		for _, tt := range []struct{ raw, want string }{
			{`{"code":"import time\n\n# comment\nr = zut.tools.bash(command='pwd')\nprint(r)"}`, "r = zut.tools.bash(command='pwd') (5 lines)"},
			{`{"code":"from os import path\nprint(\"hi`, `print("hi (2 lines)`},
			{`{"code":"import os\n# only setup\n"}`, "Python code (2 lines)"},
			{`{"code":"`, ""},
			{`{"code":""}`, ""},
			{`{"code":"\n\n"}`, ""},
			{`{"code" : "print(1)"}`, "print(1) (1 line)"},
		} {
			if got := ShortArgs(tool, json.RawMessage(tt.raw)); got != tt.want {
				t.Errorf("%s %s: got %q want %q", tool, tt.raw, got, tt.want)
			}
		}
	}
	if got := ShortArgs("codemode", json.RawMessage(`{"title":"Fix the\nseparator","code":"x = 1`)); got != "Fix the separator" {
		t.Fatalf("title = %q", got)
	}
	if got := ShortArgs("codemode", json.RawMessage(`{"title" : "Fix \ud83d\ude00","code":"x"}`)); got != "Fix 😀" {
		t.Fatalf("spaced title = %q", got)
	}
	t.Setenv("ZUT_TOOL_ARG_WIDTH", "20")
	raw, _ := json.Marshal(map[string]string{"code": strings.Repeat("界", 100)})
	got := ShortArgs("codemode", raw)
	if visibleWidth(got) > 20 || !strings.HasSuffix(got, "(1 line)") {
		t.Fatalf("bad width: %q", got)
	}
}

const codemodeTestDiff = "@@ -1,2 +1,2 @@\n package a\n-old\n+new\n"

func codemodeTestSteps() []provider.ToolStep {
	return []provider.ToolStep{
		{Name: "read", Target: "a.go"}, {Name: "read", Target: "b.go"},
		{Name: "edit", Target: "/work/tree/pkg/a.go", Files: 1, Added: 12, Removed: 3, Diff: codemodeTestDiff},
		{Name: "bash", Target: "go test ./...", DurationMS: 9000},
	}
}

func codemodeRows(t *testing.T, v *View, activity *provider.ToolActivity, isError bool, width int) string {
	t.Helper()
	v.Theme = Dark
	v.Messages = []provider.Message{
		{Role: provider.RoleAssistant, Content: []provider.Content{provider.ToolCallBlock{ID: "p", Name: "codemode", Arguments: json.RawMessage(`{"title":"Fix the separator","code":"zut.cd('x')\nzut.sh('make')"}`)}}},
		{Role: provider.RoleTool, Content: []provider.Content{provider.ToolResultBlock{CallID: "p", IsError: isError, Activity: activity,
			Timing:  &provider.ToolTiming{Duration: 14 * time.Second},
			Content: []provider.Content{provider.TextBlock{Text: "raw output\nfiles changed:\n  a.go +1 -1"}}}}},
	}
	rows := v.Build(width)
	for _, row := range rows {
		if visibleWidth(row) > width {
			t.Errorf("row wider than %d: %q", width, row)
		}
	}
	joined := strings.Join(rows, "\n")
	// Only the renderer's own color sequences may reach the terminal.
	if rest := codemodeSGR.ReplaceAllString(joined, ""); strings.ContainsAny(rest, "\x1b\x07") {
		t.Errorf("control bytes reached the terminal: %q", rest)
	}
	return stripANSI(joined)
}

var codemodeSGR = regexp.MustCompile("\x1b\\[[0-9;]*m")

func requireCodemodeRows(t *testing.T, got string, want, reject []string) {
	t.Helper()
	at := 0
	for _, text := range want {
		i := strings.Index(got[at:], text)
		if i < 0 {
			t.Fatalf("missing %q (in order) in:\n%s", text, got)
		}
		at += i + len(text)
	}
	for _, text := range reject {
		if strings.Contains(got, text) {
			t.Fatalf("unexpected %q in:\n%s", text, got)
		}
	}
}

func TestCodemodeResultFolded(t *testing.T) {
	got := codemodeRows(t, &View{}, &provider.ToolActivity{Steps: codemodeTestSteps(), Files: 1, Added: 12, Removed: 3}, false, 80)
	requireCodemodeRows(t, got, []string{"codemode Fix the separator ✓ 14s", "1 file changed +12 -3 · 1 command · 2 reads", "ctrl+o: details"},
		[]string{"raw output", "go test", "zut.sh"})
}

func TestCodemodeResultExpanded(t *testing.T) {
	steps := codemodeTestSteps()
	steps[2].Dir, steps[3].Dir = "/work/tree", "/work/other"
	got := codemodeRows(t, &View{ExpandAll: true}, &provider.ToolActivity{Steps: steps}, false, 80)
	requireCodemodeRows(t, got, []string{"✓ Read      a.go", "✓ Read      b.go", "in /work/tree", "✓ Edited    pkg/a.go  +12 -3", "old", "new", "in /work/other", "✓ Ran       go test ./...  9s", "Python code (2 lines)", "zut.sh('make')", "Output sent to the agent (3 lines)", "raw output", "files changed:\n        a.go +1 -1"},
		[]string{"ctrl+o"})
}

func TestCodemodeUntrackedHintOnlyInDetails(t *testing.T) {
	activity := &provider.ToolActivity{Steps: codemodeTestSteps(), Untracked: true}
	for _, isError := range []bool{false, true} {
		requireCodemodeRows(t, codemodeRows(t, &View{}, activity, isError, 40), []string{"ctrl+o: details"}, []string{"plain Python"})
		requireCodemodeRows(t, codemodeRows(t, &View{ExpandAll: true}, activity, isError, 40), []string{"⚠ list may omit plain Python calls", "Python code", "Output sent"}, nil)
	}
}

func TestCodemodeResultFailureStaysOpen(t *testing.T) {
	exit := 1
	steps := append(codemodeTestSteps()[:3], provider.ToolStep{Name: "bash", Target: "go test ./...", IsError: true, ExitCode: &exit, Output: strings.Repeat("noise\n", 20) + "a_test.go:42: got idle"})
	got := codemodeRows(t, &View{}, &provider.ToolActivity{Steps: steps, Files: 1, Untracked: true, Error: "ValueError: boom"}, true, 80)
	requireCodemodeRows(t, got, []string{"✗ 14s", "✓ Read      2 files", "✓ Edited    …/tree/pkg/a.go  +12 -3", "✗ Ran       go test ./...  exit 1", "│ noise", "│ a_test.go:42: got idle", "✗ ValueError: boom", "⚠ 1 file stays changed", "ctrl+o"}, []string{"plain Python"})
	if n := strings.Count(got, "noise"); n != codemodeOutputRows-1 {
		t.Fatalf("%d output rows", n)
	}
	// A handled failure in a successful program stays visible too.
	got = codemodeRows(t, &View{}, &provider.ToolActivity{Steps: steps, Files: 1}, false, 80)
	requireCodemodeRows(t, got, []string{"✓ 14s", "1 file changed", "✗ Ran", "a_test.go:42"}, []string{"stays changed"})
}

func TestCodemodeResultTrial(t *testing.T) {
	steps := []provider.ToolStep{{Name: "edit", Target: "a.go", Added: 1, Reverted: true}, {Name: "bash", Target: "rm x", IsError: true, Denied: true, Output: "refused"}}
	got := codemodeRows(t, &View{}, &provider.ToolActivity{Steps: steps}, true, 80)
	requireCodemodeRows(t, got, []string{"↺ Edited    a.go  +1 undone", "⊘ Ran       rm x  denied", "refused"}, []string{"stays changed"})
}

func TestCodemodeResultNarrowAndHostile(t *testing.T) {
	steps := []provider.ToolStep{{Name: "edit", Target: strings.Repeat("界", 80), Added: 100000, Removed: 100000, DurationMS: 90000}, {Name: "bash", Target: "x\x1b[2J\ny", Dir: "/d\x1b[2J", IsError: true, Output: "\x1b]0;title\x07bad"}}
	for _, width := range []int{20, 40, 80} {
		for _, expand := range []bool{false, true} {
			codemodeRows(t, &View{ExpandAll: expand}, &provider.ToolActivity{Steps: steps, Omitted: 3, OmittedFailed: 1, Error: strings.Repeat("e", 200) + "\x1b[2J",
				Args: json.RawMessage(`{"code":"print('\u001b[2J')"}`)}, true, width)
		}
	}
}

func TestCodemodeLive(t *testing.T) {
	v := &View{Theme: Dark}
	call := ToolCallView{ID: "p", Name: "codemode", Revision: 1, Args: "Fix it", RawJSONBuf: `{"title":"Fix it","code":"x"}`,
		Activity: &provider.ToolActivity{Steps: codemodeTestSteps()[:3]}, Running: []provider.ToolStep{{Name: "bash", Target: "go test ./..."}},
		Elapsed: 12 * time.Second, RunningElapsed: []time.Duration{9 * time.Second}}
	got := stripANSI(strings.Join(v.RenderToolCall(call, 80), "\n"))
	requireCodemodeRows(t, got, []string{"codemode Fix it 12s", "✓ Read      2 files", "✓ Edited", "◌ Running   go test ./...  9s"}, []string{"ctrl+o"})
	// Clocks advance without a new revision.
	call.RunningElapsed[0] += time.Second
	got = stripANSI(strings.Join(v.RenderToolCall(call, 80), "\n"))
	requireCodemodeRows(t, got, []string{"go test ./...  10s"}, nil)
}

func TestCodemodeResultWithoutActivity(t *testing.T) {
	requireCodemodeRows(t, codemodeRows(t, &View{}, nil, false, 80), []string{"codemode Fix the separator", "raw output"}, nil)
}

func TestCodemodeSummaryUsesTotals(t *testing.T) {
	// One rewrite step can change several files; other steps may be dropped.
	activity := &provider.ToolActivity{Steps: []provider.ToolStep{{Name: "ast", Target: "old($A)", Files: 3, Added: 3, Removed: 3}}, Files: 101, Added: 200, Removed: 5, Omitted: 40, OmittedFailed: 2}
	requireCodemodeRows(t, codemodeRows(t, &View{}, activity, false, 100), []string{"101 files changed +200 -5", "40 unlisted calls", "⚠ 2 failed calls not listed"}, nil)
	requireCodemodeRows(t, codemodeRows(t, &View{}, activity, true, 100), []string{"… 40 calls not listed", "✓ Edited    old($A)  3 files +3 -3", "⚠ 101 files stay changed"}, nil)
}

func TestCodemodeExpandedKeepsLongLines(t *testing.T) {
	long := strings.Repeat("word ", 40)
	activity := &provider.ToolActivity{Args: json.RawMessage(`{"code":"\n\nx = '` + long + `end-of-code'"}`),
		Steps: []provider.ToolStep{{Name: "bash", Target: "make", IsError: true, Output: long + "end-of-output"}}}
	requireCodemodeRows(t, codemodeRows(t, &View{ExpandAll: true}, activity, true, 60), []string{"end-of-output", "Python code (3 lines)", "3 x =", "end-of-code"}, []string{"zut.sh"})
}

func TestCodemodeCacheFollowsActivity(t *testing.T) {
	v := &View{renderCache: map[msgCacheKey][]string{}}
	codemodeRows(t, v, &provider.ToolActivity{Steps: []provider.ToolStep{{Name: "read"}}}, false, 80)
	requireCodemodeRows(t, codemodeRows(t, v, &provider.ToolActivity{Files: 7, Steps: []provider.ToolStep{{Name: "read"}}}, false, 80), []string{"7 files changed"}, nil)
	call := ToolCallView{ID: "live", Name: "codemode", Running: []provider.ToolStep{{Name: "bash", Target: "one"}}}
	v.RenderToolCall(call, 80)
	call.Running = []provider.ToolStep{{Name: "bash", Target: "two"}}
	requireCodemodeRows(t, stripANSI(strings.Join(v.RenderToolCall(call, 80), "\n")), []string{"two"}, nil)
}

func TestCodemodeEmptyActivityFallsBack(t *testing.T) {
	requireCodemodeRows(t, codemodeRows(t, &View{}, &provider.ToolActivity{}, false, 80), []string{"raw output"}, nil)
}

func TestCodemodeFoldedFailuresNameTheirDirectory(t *testing.T) {
	failed := provider.ToolStep{Name: "bash", Target: "make", IsError: true, Output: "no"}
	one, two := failed, failed
	one.Dir, two.Dir = "/one", "/two"
	requireCodemodeRows(t, codemodeRows(t, &View{}, &provider.ToolActivity{Steps: []provider.ToolStep{one, two}}, false, 80),
		[]string{"in /one", "make", "in /two", "make"}, nil)
}

func TestCodemodeSourceKeepsSpaces(t *testing.T) {
	code := "x = '" + strings.Repeat("a  b ", 30) + "'"
	var joined strings.Builder
	for _, row := range (&View{Theme: Dark}).codemodeSource(code, 40) {
		joined.WriteString(strings.TrimPrefix(stripANSI(row), "    ")[5:])
	}
	if joined.String() != code {
		t.Fatalf("source = %q", joined.String())
	}
}

func TestCodemodeShowsRewrittenProgram(t *testing.T) {
	activity := &provider.ToolActivity{Args: json.RawMessage(`{"title":"What really ran","code":"y"}`)}
	requireCodemodeRows(t, codemodeRows(t, &View{}, activity, false, 80), []string{"codemode What really ran"}, []string{"Fix the separator"})
}
