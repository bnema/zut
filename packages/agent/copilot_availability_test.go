package agent

import (
	"context"
	"testing"

	"github.com/bnema/zut/packages/agent/config"
	"github.com/bnema/zut/packages/provider"
)

func TestRefreshCopilotAvailabilityWithoutCredentials(t *testing.T) {
	preserveProviderCatalog(t)
	t.Setenv("ZUT_HOME", t.TempDir())
	t.Setenv("COPILOT_GITHUB_TOKEN", "")
	t.Setenv("GITHUB_COPILOT_TOKEN", "")
	discovered := provider.Model{Provider: provider.ProviderGitHubCopilot, ID: "previous-account-model", ContextWindow: 1000, MaxOutput: 100}
	provider.SetAccountModels("github-copilot", []string{discovered.ID}, []provider.Model{discovered})
	refreshCopilotModelAvailability()
	if len(provider.ModelsForProvider("github-copilot")) <= 1 {
		t.Fatal("account restriction was retained after credentials disappeared")
	}
	if _, err := provider.FindModel("github-copilot", discovered.ID); err == nil {
		t.Fatal("discovered model was retained after credentials disappeared")
	}
}

func TestResolveRestoresDiscoveredCopilotModel(t *testing.T) {
	preserveProviderCatalog(t)
	t.Setenv("ZUT_HOME", t.TempDir())
	t.Setenv("COPILOT_GITHUB_TOKEN", "synthetic-copilot-token")
	t.Setenv("GITHUB_COPILOT_TOKEN", "")
	const id = "copilot-new-model"
	previous := discoverCopilotFn
	t.Cleanup(func() { discoverCopilotFn = previous })
	calls := 0
	discoverCopilotFn = func(_ context.Context, pat string) (provider.CopilotDiscovery, error) {
		calls++
		if pat != "synthetic-copilot-token" {
			t.Errorf("unexpected credential")
		}
		return provider.CopilotDiscovery{
			Available: []string{id, "claude-sonnet-5"},
			Models:    []provider.Model{{Provider: provider.ProviderGitHubCopilot, ID: id, DisplayName: "New", API: provider.APIResponses, ContextWindow: 200000, MaxOutput: 32000}},
		}, nil
	}
	if err := config.Save(config.Config{Provider: provider.ProviderGitHubCopilot, Model: id}); err != nil {
		t.Fatal(err)
	}

	// Startup repair runs before any discovery and must keep the selection.
	ValidateAndRepairConfig()
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Model != id {
		t.Fatalf("repair replaced discovered model with %q", cfg.Model)
	}

	resolved, err := Resolve(Args{}, false)
	if err != nil {
		t.Fatal(err)
	}
	if resolved.Model != id || calls != 1 {
		t.Fatalf("resolved %s/%s after %d discoveries", resolved.Provider, resolved.Model, calls)
	}
}

func TestCopilotDefaultUsesSonnet5(t *testing.T) {
	id := defaultModelForProvider("github-copilot")
	if id != "claude-sonnet-5" {
		t.Fatalf("Copilot default = %q, want claude-sonnet-5", id)
	}
	if _, err := provider.FindModel("github-copilot", id); err != nil {
		t.Fatalf("Copilot default missing from catalog: %v", err)
	}
}
