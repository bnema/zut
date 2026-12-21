package tools

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/bnema/zut/packages/core"
)

func snippetTestStore(t *testing.T) *codemodeSnippetStore {
	t.Helper()
	t.Setenv("ZUT_HOME", t.TempDir())
	return &codemodeSnippetStore{home: func() string { return os.Getenv("ZUT_HOME") }, project: func() string { return "project-id" }}
}

func TestCodemodeSnippetStore(t *testing.T) {
	s := snippetTestStore(t)
	if entries, _, err := s.list(); err != nil || len(entries) != 0 {
		t.Fatal(entries, err)
	}
	if err := s.save(codemodeScopeGlobal, "sample", "result = 1\n", "example"); err != nil {
		t.Fatal(err)
	}
	code, err := s.read("sample")
	if err != nil || code != "result = 1\n" {
		t.Fatal(code, err)
	}
	entries, _, err := s.list()
	if err != nil || len(entries) != 1 || entries[0].Description != "example" || entries[0].UpdatedAt == "" {
		t.Fatal(entries, err)
	}
	created := entries[0].CreatedAt
	if err := s.save(codemodeScopeGlobal, "sample", "result = 2", "updated"); err != nil {
		t.Fatal(err)
	}
	entries, _, _ = s.list()
	if entries[0].CreatedAt != created || entries[0].Description != "updated" {
		t.Fatal(entries)
	}
	for _, name := range []string{"", "a/b", `a\b`, "../outside", strings.Repeat("a", 65)} {
		if err := s.save(codemodeScopeGlobal, name, "", "test snippet"); err == nil {
			t.Fatalf("accepted %q", name)
		}
	}
	if err := s.save(codemodeScopeGlobal, "large", strings.Repeat("x", codemodeSnippetMax+1), "test snippet"); err == nil {
		t.Fatal("accepted oversized")
	}
	if runtime.GOOS != "windows" {
		for path, want := range map[string]os.FileMode{"codemode": 0700, "codemode/snippets": 0700, "codemode/snippets/sample.py": 0600} {
			stat, err := os.Stat(filepath.Join(s.home(), path))
			if err != nil || stat.Mode().Perm() != want {
				t.Fatal(path, stat, err)
			}
		}
	}
	if err := s.delete("sample"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.read("sample"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}

func TestCodemodeSnippetSymlinksAndAdmission(t *testing.T) {
	for _, component := range []string{"codemode", "codemode/snippets", "codemode/snippets/escape.py"} {
		t.Run(component, func(t *testing.T) {
			s := snippetTestStore(t)
			if err := os.MkdirAll(filepath.Dir(filepath.Join(s.home(), component)), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(t.TempDir(), filepath.Join(s.home(), component)); err != nil {
				t.Skip(err)
			}
			if err := s.save(codemodeScopeGlobal, "escape", "result=1", "test snippet"); err == nil {
				t.Fatal("followed symlink")
			}
		})
	}
	s := snippetTestStore(t)
	s.sandbox = NewSandbox(t.TempDir())
	s.sandbox.Lock()
	if err := s.save(codemodeScopeGlobal, "denied", "", "test snippet"); err == nil {
		t.Fatal("jailed write")
	}
	s.sandbox.Unlock()
	s.sandbox.Permissions = &PermissionSet{}
	if err := s.save(codemodeScopeGlobal, "denied", "", "test snippet"); err == nil {
		t.Fatal("restricted write")
	}
}

func TestCodemodeSnippetBridgeAndSearch(t *testing.T) {
	s := snippetTestStore(t)
	b := newCodemodeBridge(&bridgeTestInvoker{}, "result = 42")
	b.snippets = s
	reply := b.handle(context.Background(), []byte(`{"method":"save_snippet","params":{"name":"answer","description":"saved docs","scope":"global"}}`))
	if reply.Error != nil {
		t.Fatal(reply.Error)
	}
	if code, err := s.read("answer"); err != nil || code != b.code {
		t.Fatal(code, err)
	}
	reply = b.handle(context.Background(), []byte(`{"method":"search","params":{"query":"answer docs","limit":1}}`))
	raw, _ := json.Marshal(reply.Result)
	if !strings.Contains(string(raw), `"kind":"snippet"`) || !strings.Contains(string(raw), `"total":1`) {
		t.Fatal(string(raw), reply.Error)
	}
}

func TestCodemodeRealPythonSnippets(t *testing.T) {
	s := snippetTestStore(t)
	tool := &CodemodeTool{CWD: t.TempDir(), Env: os.Environ(), Interpreter: codemodePython(t), SnippetHome: s.home}
	if err := s.save(codemodeScopeGlobal, "bad", "", "test snippet"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.home(), "codemode", "snippets", "bad.py"), []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	code := `assert len(zut.snippets().warnings) == 1
assert len(zut.search("").warnings) == 1
zut.save_snippet("self", description="own source")
assert "zut.save_snippet" in zut.snippet("self")
zut.save_snippet("compose", 'result = zut.call("echo_data", **inputs).data', description="echo composition", scope="global")
assert zut.run_snippet("compose", x=3) == {"x": 3}
zut.save_snippet("inputs", "result = (name, count + 1, inputs['name'])", description="bare inputs")
assert zut.run_snippet("inputs", name="n", count=1) == ("n", 2, "n")
zut.save_snippet("compose", "result = 'project'", description="echo composition")
assert zut.run_snippet("compose") == "project"
assert [s["scope"] for s in zut.snippets() if s["name"] == "compose"] == ["project"]
zut.delete_snippet("compose")
assert zut.run_snippet("compose", x=3) == {"x": 3}
zut.delete_snippet("inputs")
try:
    zut.save_snippet("undescribed", "result = 1")
    raise SystemExit("saved without a description")
except zut.CodemodeError as e:
    assert "description is required" in str(e)
zut.save_snippet("fresh", 'result = "result" in globals()', description="checks globals")
assert zut.run_snippet("fresh") is False
assert zut.run_snippet("fresh") is False
assert [s["name"] for s in zut.snippets()] == ["compose", "fresh", "self"]
s = zut.search("compose", limit=1)
assert s.total == 1 and s[0]["kind"] == "snippet"
assert zut.search("echo_data")[0]["kind"] == "tool"
zut.delete_snippet("compose")
assert not zut.search("compose")
zut.result("snippets ok")`
	result := runCodemodeAgent(t, tool, code, 10, nil, &codemodeEchoDataTool{})
	if result.IsError || !strings.Contains(codemodeOutput(t, result), "snippets ok") {
		t.Fatal(codemodeOutput(t, result))
	}
}

func TestCodemodeSnippetLimitsAndLiveDenial(t *testing.T) {
	s := snippetTestStore(t)
	if err := s.save(codemodeScopeGlobal, "max", strings.Repeat("x", codemodeSnippetMax), "test snippet"); err != nil {
		t.Fatal(err)
	}
	if code, err := s.read("max"); err != nil || len(code) != codemodeSnippetMax {
		t.Fatal(len(code), err)
	}
	if err := s.save(codemodeScopeGlobal, "desc", "", strings.Repeat("x", 1025)); err == nil {
		t.Fatal("oversized description")
	}
	s.sandbox = NewSandbox(t.TempDir())
	b := newCodemodeBridge(&bridgeTestInvoker{}, "")
	b.snippets = s
	s.sandbox.Lock()
	for _, method := range []string{"save_snippet", "snippet", "snippets", "delete_snippet"} {
		raw, _ := json.Marshal(map[string]any{"method": method, "params": map[string]string{"name": "max"}})
		if reply := b.handle(context.Background(), raw); reply.Error == nil || reply.Error.Kind != "not_allowed" {
			t.Fatalf("%s: %#v", method, reply)
		}
	}
}

func TestCodemodeSnippetWarnings(t *testing.T) {
	s := snippetTestStore(t)
	if err := s.save(codemodeScopeGlobal, "good", "result=1", "test snippet"); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(s.home(), "codemode", "snippets")
	if err := os.WriteFile(filepath.Join(dir, "broken.py"), []byte("not a snippet"), 0600); err != nil {
		t.Fatal(err)
	}
	entries, warnings, err := s.list()
	if err != nil || len(entries) != 1 || entries[0].Name != "good" || len(warnings) != 1 || !strings.Contains(warnings[0], "broken.py") {
		t.Fatal(entries, warnings, err)
	}
	b := newCodemodeBridge(&bridgeTestInvoker{tools: core.NewRegistry(bridgeTestTool{"read", "Read files"})}, "")
	b.snippets = s
	for _, method := range []string{"search", "snippets"} {
		raw, _ := json.Marshal(map[string]string{"method": method})
		reply := b.handle(context.Background(), raw)
		if reply.Error != nil {
			t.Fatal(reply.Error)
		}
		result := reply.Result.(map[string]any)
		if len(result["warnings"].([]string)) != 1 {
			t.Fatal(result)
		}
		if method == "search" {
			encoded, _ := json.Marshal(result)
			if !strings.Contains(string(encoded), `"kind":"tool"`) || !strings.Contains(string(encoded), `"total":2`) {
				t.Fatal(string(encoded))
			}
		}
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir, []byte("not a directory"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.list(); err == nil {
		t.Fatal("directory error swallowed")
	}
}

func TestCodemodeProjectIDSharedByWorktrees(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git absent")
	}
	repo := t.TempDir()
	linked := filepath.Join(t.TempDir(), "linked")
	ctx := withToolEnv(context.Background(), os.Environ())
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"},
		{"-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "init"},
		{"worktree", "add", "-q", "-b", "linked", linked},
	} {
		// The production helper ignores the user's Git configuration and hooks.
		if out, err := createWorktreeGitOutput(ctx, repo, args...); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	id := codemodeProjectID(ctx, repo)()
	if got := codemodeProjectID(ctx, linked)(); got != id {
		t.Fatalf("worktree id %q, repository id %q", got, id)
	}
	if got := codemodeProjectID(ctx, t.TempDir())(); got == id || got == "" {
		t.Fatalf("unrelated directory id %q", got)
	}
}
