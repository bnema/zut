package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/bnema/zut/packages/agent/subagents"
)

func TestSpawnPassesSanitizedTitleButNotToTheChild(t *testing.T) {
	prompts := make(chan string, 1)
	manager := subagents.NewResidentManager(t.TempDir(), func(subagents.ResidentChildSpec, *subagents.ResidentJournal) (subagents.ResidentRuntime, error) {
		return subagents.ResidentTurnRunner(func(_ context.Context, prompt string) error { prompts <- prompt; return nil }), nil
	})
	t.Cleanup(func() { _ = manager.Close(context.Background()) })
	var title string
	spawn := &SubagentSpawnTool{
		ResidentManager: manager,
		Enabled:         func() bool { return true },
		DefaultProvider: func() string { return "openai" },
		DefaultModel:    func() string { return "gpt-5" },
		BuildResidentSpec: func(_ context.Context, request ResidentSpawnRequest) (subagents.ResidentChildSpec, error) {
			title = request.Title
			return subagents.ResidentChildSpec{ID: "titled", SessionID: "session", Provider: request.Provider, Model: request.Model, Title: request.Title}, nil
		},
	}
	raw, err := json.Marshal(map[string]string{"task": "do it", "title": "  Add\tthe\x1b spinner\u202e \nsecond line"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := spawn.Execute(t.Context(), raw, nil); err != nil {
		t.Fatal(err)
	}
	if title != "Add the  spinner" {
		t.Fatalf("title = %q", title)
	}
	if got := <-prompts; got != "do it" {
		t.Fatalf("prompt = %q", got)
	}
}

func TestSpawnTitleIsBounded(t *testing.T) {
	if got := spawnTitle(strings.Repeat("界", 130)); got != strings.Repeat("界", 120) {
		t.Fatalf("title has %d runes", len([]rune(got)))
	}
	if got := spawnTitle(" \n "); got != "" {
		t.Fatalf("blank title = %q", got)
	}
}
