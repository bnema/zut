package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/bnema/zut/packages/agent/tools"
	"github.com/bnema/zut/packages/core"
)

func TestResolveModelSelection(t *testing.T) {
	for _, tc := range []struct {
		name      string
		model     string
		resident  bool
		want      string
		wantError string
	}{
		{"resident unknown model is rejected", "claude-nonexistent-9", true, "", "claude-nonexistent-9"},
		{"main session unknown model is kept", "claude-nonexistent-9", false, "claude-nonexistent-9", ""},
		{"resident known haiku", "claude-haiku-5-5", true, "claude-haiku-5-5", ""},
		{"anthropic default", "", false, "claude-sonnet-5-5", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ZUT_HOME", t.TempDir())
			r, err := Resolve(Args{Provider: "anthropic", Model: tc.model, APIKey: "synthetic-test-key", ResidentChild: tc.resident}, false)
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("err = %v, want containing %q", err, tc.wantError)
				}
				return
			}
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if r.Model != tc.want {
				t.Fatalf("Model = %q, want %q", r.Model, tc.want)
			}
		})
	}
}

func TestBuildResidentChildSpecRejectsUnknownModel(t *testing.T) {
	t.Setenv("ZUT_HOME", t.TempDir())
	runtime := newSubagentRuntime(subagentRuntimeConfig{
		Args: Args{APIKey: "synthetic-test-key"}, Root: t.TempDir(), RepoRoot: t.TempDir(),
		Provider: "anthropic", Model: "claude-sonnet-5-5",
	})
	t.Cleanup(func() { _ = runtime.Close(context.Background()) })
	_, err := runtime.buildResidentChildSpec(context.Background(), tools.ResidentSpawnRequest{Task: "review", Model: "claude-nonexistent-9"}, core.Registry{"read": nil})
	if err == nil || !strings.Contains(err.Error(), "claude-nonexistent-9") {
		t.Fatalf("err = %v, want error naming the model", err)
	}
}
