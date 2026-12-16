package agent

import (
	"strings"
	"testing"
)

func residentModelArgs(model string, resident bool) Args {
	return Args{Provider: "anthropic", Model: model, APIKey: "synthetic-test-key", ResidentChild: resident}
}

func TestResolveResidentChildRejectsUnknownModel(t *testing.T) {
	t.Setenv("ZUT_HOME", t.TempDir())
	_, err := Resolve(residentModelArgs("claude-nonexistent-9", true), false)
	if err == nil || !strings.Contains(err.Error(), "claude-nonexistent-9") {
		t.Fatalf("err = %v, want error naming the model", err)
	}
}

func TestResolveMainSessionStillFallsBackForUnknownModel(t *testing.T) {
	t.Setenv("ZUT_HOME", t.TempDir())
	r, err := Resolve(residentModelArgs("claude-nonexistent-9", false), false)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if r.Model == "claude-nonexistent-9" || r.Model == "" {
		t.Fatalf("Model = %q, want fallback", r.Model)
	}
}

func TestResolveResidentChildKnownHaiku(t *testing.T) {
	t.Setenv("ZUT_HOME", t.TempDir())
	r, err := Resolve(residentModelArgs("claude-haiku-5-5", true), false)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if r.Model != "claude-haiku-5-5" {
		t.Fatalf("Model = %q", r.Model)
	}
}
