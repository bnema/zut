package tools

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
)

func TestCodemodeReadOnlyActions(t *testing.T) {
	for _, tc := range []struct {
		name, args string
		allowed    bool
	}{
		{"subagent", `{"action":"status"}`, true},
		{"subagent", `{"action":"spawn"}`, false},
		{"subagent", `{"action":"stop"}`, false},
		{"subagent", `{"action":"status","Action":"spawn"}`, false},
		{"subagent", `{"action":1}`, false},
		{"subagent", `{}`, false},
		{"subagent", `null`, false},
		{"sessions", `{"action":"list"}`, true},
		{"sessions", `{"action":"tree"}`, true},
		{"sessions", `{"action":"send","to":"x","text":"y"}`, false},
		{"sessions", `{"action":"list","ACTION":"send"}`, false},
		{"read", `{"path":"a"}`, true},
	} {
		if got := codemodeActionError(tc.name, json.RawMessage(tc.args)) == nil; got != tc.allowed {
			t.Errorf("%s %s allowed = %v, want %v", tc.name, tc.args, got, tc.allowed)
		}
	}
}

func TestCodemodeUntrackedHint(t *testing.T) {
	for code, want := range map[string]bool{
		`open("a", "w").write(s)`:                       true,
		`open(os.path.join(d, "a"), mode="a")`:          true,
		`Path("a").write_text(s)`:                       true,
		`subprocess.run(["ls"])`:                        true,
		`print(open("a").read())`:                       false,
		`open("a", "rb").read()`:                        false,
		`x = open("a").read(); y = s.split(",", "wat")`: false,
		`zut.edit({"a": [("x", "y")]})`:                 false,
	} {
		if got := codemodeUntracked.MatchString(code); got != want {
			t.Errorf("%s: untracked = %v, want %v", code, got, want)
		}
	}
}

func TestCodemodeActivityIsBounded(t *testing.T) {
	var a codemodeActivity
	edit := core.NestedOutcome{Step: provider.ToolStep{Name: "edit", Added: 1, Diff: strings.Repeat("+", 8*1024)}}
	a.record(edit, 0)
	for range 2 * codemodeMaxSteps {
		a.record(core.NestedOutcome{Step: provider.ToolStep{Name: "read"}}, 0)
	}
	if len(a.steps) != codemodeMaxSteps || a.omitted != codemodeMaxSteps+1 || a.steps[0].Name != "edit" {
		t.Fatalf("steps=%d omitted=%d first=%s", len(a.steps), a.omitted, a.steps[0].Name)
	}
	total := 0
	for range codemodeMaxSteps {
		a.record(edit, 0)
	}
	for _, step := range a.steps {
		total += len(step.Diff)
	}
	if total > codemodeMaxDiffBytes {
		t.Fatalf("kept %d diff bytes", total)
	}
}

func codemodeEditRig(t *testing.T) (string, *CodemodeTool, []core.Tool) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("one\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	return dir, &CodemodeTool{CWD: dir, Env: os.Environ(), Interpreter: codemodePython(t)},
		[]core.Tool{&EditTool{CWD: dir}, &WriteTool{CWD: dir}, &ReadTool{CWD: dir}}
}

func TestCodemodeReportsChangesAfterCrash(t *testing.T) {
	_, tool, children := codemodeEditRig(t)
	result := runCodemodeAgent(t, tool, `zut.edit({"a.txt": [("one", "1\n2")]})
raise ValueError("boom")`, 10, nil, children...)
	text := codemodeOutput(t, result)
	if !result.IsError || !strings.Contains(text, "files changed:\n  a.txt +2 -1") {
		t.Fatal(text)
	}
	activity := result.Activity
	if activity == nil || len(activity.Steps) != 1 || activity.Error != "ValueError: boom" {
		t.Fatalf("activity = %+v", activity)
	}
	if step := activity.Steps[0]; step.Name != "edit" || step.Target != "a.txt" || step.Added != 2 || step.Removed != 1 || !strings.HasPrefix(step.Diff, "@@ ") {
		t.Fatalf("step = %+v", step)
	}
}

func TestCodemodeTrialRestoresFiles(t *testing.T) {
	for _, tc := range []struct {
		name, end string
		isError   bool
	}{
		{"block end", "", false},
		{"exception", `    raise ValueError("boom")`, true},
		{"hard exit", "    import os; os._exit(4)", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, tool, children := codemodeEditRig(t)
			result := runCodemodeAgent(t, tool, `zut.edit({"a.txt": [("one", "kept")]})
with zut.trial():
    zut.edit({"a.txt": [("kept", "tried")]})
    zut.tools.write(path="new.txt", content="x")
    assert open("a.txt").read() == "tried\n"
`+tc.end, 10, nil, children...)
			text := codemodeOutput(t, result)
			if result.IsError != tc.isError {
				t.Fatal(text)
			}
			got, err := os.ReadFile(filepath.Join(dir, "a.txt"))
			if err != nil || string(got) != "kept\n" {
				t.Fatalf("a.txt = %q, %v", got, err)
			}
			if _, err := os.Stat(filepath.Join(dir, "new.txt")); !os.IsNotExist(err) {
				t.Fatalf("new.txt survived the trial: %v", err)
			}
			if !strings.Contains(text, "files changed:\n  a.txt +1 -1\n") || strings.Contains(text, "new.txt +") {
				t.Fatal(text)
			}
			var reverted []bool
			for _, step := range result.Activity.Steps {
				reverted = append(reverted, step.Reverted)
			}
			if len(reverted) != 3 || reverted[0] || !reverted[1] || !reverted[2] {
				t.Fatalf("reverted = %v", reverted)
			}
		})
	}
}
