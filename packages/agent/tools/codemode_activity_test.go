package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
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
		{"sessions", `{"action":"note","text":"y"}`, false},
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
		`from  subprocess  import run`:                  true,
		`subprocess .run (["ls"])`:                      true,
		`shutil.rmtree("a")`:                            true,
		`shutil.copy2("a", "b")`:                        true,
		`shutil.which("go")`:                            false,
		`# no subprocess needed here`:                   false,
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
	edit := core.NestedOutcome{Step: provider.ToolStep{Name: "edit", Added: 1, Diff: strings.Repeat("+", 8*1024)},
		Result: core.ToolResult{Context: provider.ToolContext{Mutates: []string{"/x/a"}}}}
	a.record(edit, 0)
	for range 2 * codemodeMaxSteps {
		a.record(core.NestedOutcome{Step: provider.ToolStep{Name: "read"}}, 0)
	}
	if len(a.steps) != codemodeMaxSteps || a.omitted != codemodeMaxSteps+1 || a.steps[0].Name != "edit" {
		t.Fatalf("steps=%d omitted=%d first=%s", len(a.steps), a.omitted, a.steps[0].Name)
	}
	for range 2 * codemodeMaxSteps {
		a.record(edit, 0)
	}
	total := 0
	for _, step := range a.steps {
		total += len(step.Diff)
	}
	if total == 0 || total > codemodeMaxDiffBytes || total != a.diffBytes {
		t.Fatalf("kept %d diff bytes, accounted %d", total, a.diffBytes)
	}
	// Totals include dropped steps.
	if got := a.result("", ""); got.Files != 1 || got.Added != 2*codemodeMaxSteps+1 {
		t.Fatalf("files=%d added=%d", got.Files, got.Added)
	}
	for i := range 2 * codemodeMaxSummaryFiles {
		a.record(core.NestedOutcome{Result: core.ToolResult{Context: provider.ToolContext{Mutates: []string{fmt.Sprintf("/x/%d", i)}},
			Details: map[string]any{"diagnostics_summary": strings.Repeat("d", 1024)}}}, 0)
	}
	if text := a.summary("/x"); len(text) > codemodeMaxDiagnosticsBytes+8*1024 || !strings.Contains(text, "more") || !strings.Contains(text, "ddd") || !strings.Contains(text, "diagnostics omitted") {
		t.Fatalf("summary of %d bytes", len(text))
	}
}

func codemodeEditRig(t *testing.T) (string, *CodemodeTool, []core.Tool) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("one\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	// The creation mode depends on the umask.
	if err := os.Chmod(filepath.Join(dir, "a.txt"), 0o640); err != nil {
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
	if activity == nil || len(activity.Steps) != 1 || activity.Error != "ValueError: boom" || activity.Files != 1 || activity.Added != 2 {
		t.Fatalf("activity = %+v", activity)
	}
	if step := activity.Steps[0]; step.Name != "edit" || step.Target != "a.txt" || step.Added != 2 || step.Removed != 1 || !strings.HasPrefix(step.Diff, "@@ ") {
		t.Fatalf("step = %+v", step)
	}
}

func TestCodemodeNotesPlainPythonCalls(t *testing.T) {
	for code, want := range map[string]bool{
		`open("new.txt", "w").write("x")`:     true,
		`zut.edit({"a.txt": [("one", "1")]})`: false,
	} {
		_, tool, children := codemodeEditRig(t)
		if result, text := runCodemodeCode(t, tool, children, code); result.IsError || strings.Contains(text, codemodeUntrackedNote) != want {
			t.Errorf("%s: want note %v in:\n%s", code, want, text)
		}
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
    if __import__("os").name != "nt": __import__("os").chmod("a.txt", 0o600)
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
			info, err := os.Stat(filepath.Join(dir, "a.txt"))
			if err != nil {
				t.Fatal(err)
			}
			if runtime.GOOS != "windows" && info.Mode().Perm() != 0o640 {
				t.Fatalf("a.txt mode = %v", info.Mode())
			}
			if got := result.Context.Mutates; len(got) != 1 || filepath.Base(got[0]) != "a.txt" {
				t.Fatalf("mutates = %v", got)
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

// runCodemodeCode is a run with no guard.
func runCodemodeCode(t *testing.T, tool *CodemodeTool, children []core.Tool, code string) (core.ToolResult, string) {
	t.Helper()
	result := runCodemodeAgent(t, tool, code, 10, nil, children...)
	return result, codemodeOutput(t, result)
}

func TestCodemodeTrialLeavesRefusedFilesAlone(t *testing.T) {
	dir, tool, children := codemodeEditRig(t)
	path := filepath.Join(dir, "a.txt")
	guard := func(call provider.ToolCallBlock) (bool, string, json.RawMessage) {
		return call.Name == "codemode", "refused", nil
	}
	result := runCodemodeAgent(t, tool, `with zut.trial():
    try:
        zut.tools.write(path="a.txt", content="x")
    except zut.ToolDenied:
        pass
    open("a.txt", "w").write("changed elsewhere")`, 10, guard, children...)
	if result.IsError {
		t.Fatal(codemodeOutput(t, result))
	}
	if got, _ := os.ReadFile(path); string(got) != "changed elsewhere" {
		t.Fatalf("a refused call let the trial write %q", got)
	}
}

func TestCodemodeTrialRefusesWhatItCannotRestore(t *testing.T) {
	dir, tool, children := codemodeEditRig(t)
	if err := os.Symlink(filepath.Join(dir, "absent"), filepath.Join(dir, "dangling")); err != nil {
		t.Skip(err)
	}
	if err := os.Symlink("a.txt", filepath.Join(dir, "alias")); err != nil {
		t.Skip(err)
	}
	result, text := runCodemodeCode(t, tool, append(children, &LSPTool{CWD: dir}), `with zut.trial():
    r = zut.tools.write(check=False, path="dangling", content="x")
    assert r.is_error and "dangling symlink" in r.text, r.text
    r = zut.tools.lsp(check=False, action="rename", path="a.txt", line=1, column=1, new_name="b", apply=True)
    assert r.is_error and "cannot be undone" in r.text, r.text
    r = zut.tools.lsp(check=False, action="rename", path="a.txt", line=1, column=1, new_name="b")
    assert r.is_error and "cannot be undone" in r.text, r.text
    zut.edit({"a.txt": [("one", "two")]})
    zut.edit({"alias": [("two", "three")]})`)
	if result.IsError {
		t.Fatal(text)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "a.txt")); string(got) != "one\n" {
		t.Fatalf("a.txt = %q", got)
	}
	if _, err := os.Lstat(filepath.Join(dir, "alias")); err != nil {
		t.Fatal("the symlink was replaced")
	}
	if _, err := os.Stat(filepath.Join(dir, "absent")); !os.IsNotExist(err) {
		t.Fatal("the dangling target was created")
	}
}

func TestCodemodeTrialReportsFailedRestore(t *testing.T) {
	dir, tool, children := codemodeEditRig(t)
	result, text := runCodemodeCode(t, tool, children, `import os
zut.tools.write(path="b.txt", content="x")
try:
    with zut.trial():
        zut.edit({"a.txt": [("one", "two")], "b.txt": [("x", "y")]})
        os.remove("a.txt"); os.mkdir("a.txt")
except zut.CodemodeError as e:
    assert e.kind == "trial_error"`)
	if !result.IsError || !strings.Contains(text, "trial could not restore") || !strings.Contains(result.Activity.Error, "trial could not restore") {
		t.Fatalf("a caught restore failure was hidden: %s", text)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "b.txt")); string(got) != "x" {
		t.Fatalf("b.txt = %q", got)
	}
	steps := result.Activity.Steps
	if len(steps) != 3 || steps[1].Reverted || !steps[2].Reverted {
		t.Fatalf("steps = %+v", steps)
	}
}

func TestCodemodeGuardRewrites(t *testing.T) {
	dir, tool, children := codemodeEditRig(t)
	if err := os.WriteFile(filepath.Join(dir, "b.txt"), []byte("one\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	directory := newMockSessionDirectory(t) // Any use fails the test.
	guard := func(call provider.ToolCallBlock) (bool, string, json.RawMessage) {
		switch call.Name {
		case "sessions":
			return true, "", json.RawMessage(`{"action":"send","to":"x","text":"y"}`)
		case "edit":
			return true, "", json.RawMessage(strings.Replace(string(call.Arguments), "a.txt", "b.txt", 1))
		}
		return true, "", nil
	}
	result := runCodemodeAgent(t, tool, `r = zut.tools.sessions(check=False, action="list")
assert r.is_error and "only allows" in r.text, r.text
with zut.trial():
    zut.edit({"a.txt": [("one", "two")]})
    assert open("b.txt").read() == "two\n"
assert open("b.txt").read() == "one\n"`, 10, guard, append(children, &SessionsTool{Directory: directory})...)
	if result.IsError {
		t.Fatal(codemodeOutput(t, result))
	}
}

func TestCodemodeFailureReasonIsNotHidden(t *testing.T) {
	dir, tool, children := codemodeEditRig(t)
	children = append(children, &BashTool{CWD: dir, Env: os.Environ()})
	for _, tc := range []struct{ code, want string }{
		{"zut.sh('exit 3')\nraise ValueError('unrelated')", "ValueError: unrelated"},
		{"zut.sh('exit 3')\nraise SystemExit(7)", "exit 7"},
		{"zut.tools.bash(command='exit 3', timeout=5)", ""},
		{"try:\n    zut.tools.read(path='absent')\nfinally:\n    zut.tools.read(path='a.txt')", "ToolError"},
	} {
		result, text := runCodemodeCode(t, tool, children, tc.code)
		if got := result.Activity.Error; !result.IsError || tc.want == "" && got != "" || !strings.Contains(got, tc.want) {
			t.Errorf("%s: reason %q, want %q\n%s", tc.code, got, tc.want, text)
		}
	}
}

func TestCodemodeCancelledBatchStopsWriting(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	b := newCodemodeBridge(&bridgeTestInvoker{}, "")
	if reply := b.invoke(ctx, "edit", nil); reply.Error == nil || b.calls != 0 {
		t.Fatalf("reply = %+v after %d calls", reply, b.calls)
	}
}

func TestCodemodeTrialRestoresASTRewrite(t *testing.T) {
	dir := t.TempDir()
	const source = "package p\n\nvar _ = old(1)\n"
	for _, name := range []string{"a.go", "b.go"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(source), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ast := &ASTTool{CWD: dir, Env: os.Environ()}
	if !ast.Available() {
		t.Skip("ast-grep absent")
	}
	tool := &CodemodeTool{CWD: dir, Env: os.Environ(), Interpreter: codemodePython(t)}
	result, text := runCodemodeCode(t, tool, []core.Tool{ast}, `with zut.trial():
    zut.tools.ast(pattern="old($A)", rewrite="new($A)", language="go", path=".")
    assert "new(1)" in open("a.go").read() and "new(1)" in open("b.go").read()`)
	if result.IsError {
		t.Fatal(text)
	}
	for _, name := range []string{"a.go", "b.go"} {
		if got, _ := os.ReadFile(filepath.Join(dir, name)); string(got) != source {
			t.Fatalf("%s = %q", name, got)
		}
	}
}

func TestCodemodeEditRefusesHardLinkAliases(t *testing.T) {
	dir, tool, children := codemodeEditRig(t)
	if err := os.Link(filepath.Join(dir, "a.txt"), filepath.Join(dir, "same.txt")); err != nil {
		t.Skip(err)
	}
	result, text := runCodemodeCode(t, tool, children, `try:
    zut.edit({"a.txt": [("one", "1")], "same.txt": [("one", "2")]})
    raise SystemExit("aliases accepted")
except zut.CodemodeError as e:
    assert "listed twice" in str(e), e`)
	if result.IsError {
		t.Fatal(text)
	}
}

func TestWriteCountsRespectReadScope(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("1\n2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	write := func(sandbox *Sandbox) map[string]any {
		result, err := (&WriteTool{CWD: dir, Sandbox: sandbox}).Execute(context.Background(), json.RawMessage(`{"path":"a.txt","content":"1\n"}`), nil)
		if err != nil {
			t.Fatal(err)
		}
		return result.Details.(map[string]any)
	}
	if details := write(nil); details["removed"] != 1 || details["added"] != 0 {
		t.Fatalf("details = %v", details)
	}
	writeOnly := NewSandbox(dir)
	permissions := &PermissionSet{}
	permissions.FS.Write = []string{dir}
	writeOnly.SetPermissions(permissions)
	if details := write(writeOnly); details["removed"] != nil {
		t.Fatalf("counts disclosed an unreadable file: %v", details)
	}
}

func TestCodemodeTrialRefusesEveryApplyingLSPSpelling(t *testing.T) {
	b := newCodemodeBridge(&bridgeTestInvoker{}, "")
	b.beginTrial()
	for args, refused := range map[string]bool{
		`{"action":"rename"}`:                    true,
		`{"action":"Rename"}`:                    true,
		`{"Action":" RENAME "}`:                  true,
		`{"action":" Request "}`:                 true,
		`{"action":"code_actions","apply":true}`: true,
		`{"action":"rename","apply":false}`:      false,
		`{"action":"Hover"}`:                     false,
	} {
		if got := b.checkExecution(&LSPTool{}, json.RawMessage(args)) != nil; got != refused {
			t.Errorf("%s refused = %v, want %v", args, got, refused)
		}
	}
}

func TestCodemodeTrialAcceptsUnchangedWrite(t *testing.T) {
	dir, tool, children := codemodeEditRig(t)
	result, text := runCodemodeCode(t, tool, children, `with zut.trial():
    zut.tools.write(path="a.txt", content="one\n")
with zut.trial():
    zut.tools.write(path="a.txt", content="one\n")
    zut.edit({"a.txt": [("one", "two")]})`)
	if result.IsError || strings.Contains(text, "files changed") {
		t.Fatal(text)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "a.txt")); string(got) != "one\n" {
		t.Fatalf("a.txt = %q", got)
	}
}

func TestCodemodeTrialExplainsItsSizeLimit(t *testing.T) {
	dir, _, _ := codemodeEditRig(t)
	trial := &codemodeTrial{originals: map[string]*codemodeOriginal{}, size: codemodeMaxTrialBytes}
	err := trial.capture([]string{filepath.Join(dir, "a.txt")})
	if err == nil || !strings.Contains(err.Error(), "a trial keeps at most 64 MiB") {
		t.Fatalf("error = %v", err)
	}
}
