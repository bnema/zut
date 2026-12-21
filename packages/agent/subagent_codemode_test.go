package agent

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/bnema/zut/packages/agent/config"
	"github.com/bnema/zut/packages/agent/subagents"
	"github.com/bnema/zut/packages/agent/tools"
	"github.com/bnema/zut/packages/core"
)

func TestResidentChildCodemode(t *testing.T) {
	worker := []string{"read", "bash", "edit", "write"}
	parent := func(sandbox *tools.Sandbox) core.Registry {
		return core.Registry{"read": nil, "bash": nil, "edit": nil, "write": nil, "codemode": &tools.CodemodeTool{Sandbox: sandbox}}
	}
	full := parent(nil)
	jailed := tools.NewSandbox(t.TempDir())
	jailed.Lock()
	for _, tc := range []struct {
		name    string
		enabled bool
		parent  core.Registry
		profile *subagents.Profile
		want    bool
	}{
		{"generic child", true, full, nil, true},
		{"worker profile", true, full, &subagents.Profile{Name: "worker", ToolsDeclared: true, Tools: worker}, true},
		{"read-only profile", true, full, &subagents.Profile{Name: "reviewer", ToolsDeclared: true, Tools: []string{"read", "bash"}}, false},
		{"parent without codemode", true, core.Registry{"read": nil, "bash": nil, "edit": nil, "write": nil}, nil, false},
		{"jailed parent", true, parent(jailed), nil, false},
		{"setting off", false, full, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ZUT_HOME", t.TempDir())
			if err := config.Save(config.Config{Experimental: &config.ExperimentalConfig{Codemode: &tc.enabled}}); err != nil {
				t.Fatal(err)
			}
			cwd := t.TempDir()
			runtime := newSubagentRuntime(subagentRuntimeConfig{
				Args: Args{CWD: cwd, NoSkill: true, NoContextFiles: true, NoLSP: true}, Root: t.TempDir(), RepoRoot: cwd,
				Provider: "openai", Model: "gpt-5.6-sol",
			})
			t.Cleanup(func() { _ = runtime.Close(context.Background()) })
			spec, err := runtime.buildResidentChildSpec(context.Background(), tools.ResidentSpawnRequest{Task: "work", Profile: tc.profile}, tc.parent)
			if err != nil {
				t.Fatal(err)
			}
			if got := slices.Contains(spec.Tools, "codemode"); got != tc.want {
				t.Fatalf("tools = %v, want codemode %v", spec.Tools, tc.want)
			}
			resolved, err := Resolve(residentChildArgs(runtime.args, runtime.credentialProvider, spec), false)
			if err != nil {
				t.Fatal(err)
			}
			registry, err := residentChildRegistry(resolved.ToolRegistry, spec.Tools)
			if err != nil {
				t.Fatal(err)
			}
			if _, got := registry["codemode"]; got != tc.want || strings.Contains(resolved.SystemPrompt, "[codemode]") != tc.want {
				t.Fatalf("registered = %v, want tool and guidance %v", got, tc.want)
			}
		})
	}
	// A stored child is checked again when it is rebuilt.
	runtime := newSubagentRuntime(subagentRuntimeConfig{Args: Args{CWD: t.TempDir()}, Root: t.TempDir()})
	t.Cleanup(func() { _ = runtime.Close(context.Background()) })
	if runtime.codemodeAdmitted() {
		t.Fatal("admitted without a parent tool")
	}
	live := tools.NewSandbox(t.TempDir())
	runtime.PrepareRegistry(parent(live))
	if !runtime.codemodeAdmitted() {
		t.Fatal("unjailed parent refused")
	}
	live.Lock()
	if runtime.codemodeAdmitted() {
		t.Fatal("jailed parent admitted")
	}
	// An inconsistent stored list never yields codemode alone.
	inconsistent := core.Registry{"read": nil, "codemode": &tools.CodemodeTool{}}
	if registry, err := residentChildRegistry(inconsistent, []string{"read", "codemode"}); err != nil || registry["codemode"] != nil {
		t.Fatalf("registry = %v, %v", registry, err)
	}
	if next := residentChildArgs(Args{}, "openai", subagents.ResidentChildSpec{Tools: []string{"codemode", "bash"}}); next.residentCodemode {
		t.Fatal("codemode allowed without edit and write")
	}
	// A child accepted with codemode resumes after the setting is turned off.
	if registry, err := residentChildRegistry(core.Registry{"read": nil}, []string{"read", "codemode"}); err != nil || len(registry) != 1 {
		t.Fatalf("registry = %v, %v", registry, err)
	}
}
