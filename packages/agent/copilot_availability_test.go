package agent

import (
	"context"
	"errors"
	"testing"

	"github.com/bnema/zut/packages/agent/config"
	"github.com/bnema/zut/packages/provider"
)

func TestRefreshCopilotAvailabilityWithoutCredentials(t *testing.T) {
	preserveProviderCatalog(t)
	resetCopilotFlags()
	t.Setenv("ZUT_HOME", t.TempDir())
	t.Setenv("COPILOT_GITHUB_TOKEN", "")
	t.Setenv("GITHUB_COPILOT_TOKEN", "")
	discovered := provider.Model{Provider: provider.ProviderGitHubCopilot, ID: "previous-account-model", ContextWindow: 1000, MaxOutput: 100}
	provider.SetAccountModels("github-copilot", []string{discovered.ID}, []provider.Model{discovered})
	refreshCopilotModelAvailability()
	static := 0
	for _, m := range provider.Catalog {
		if m.Provider == provider.ProviderGitHubCopilot {
			static++
		}
	}
	if len(provider.ModelsForProvider("github-copilot")) != static {
		t.Fatal("account restriction was retained after credentials disappeared")
	}
	if _, err := provider.FindModel("github-copilot", discovered.ID); err == nil {
		t.Fatal("discovered model was retained after credentials disappeared")
	}
}

const copilotNewModelID = "copilot-new-model"

// stubCopilotDiscovery swaps the discovery seam and resets the retry state so
// each test observes its own attempts.
func stubCopilotDiscovery(t *testing.T, fail bool) *int {
	t.Helper()
	previous := discoverCopilotFn
	resetCopilotFlags()
	t.Cleanup(func() {
		discoverCopilotFn = previous
		resetCopilotFlags()
	})
	calls := new(int)
	discoverCopilotFn = func(_ context.Context, pat string) (provider.CopilotDiscovery, error) {
		*calls++
		if pat != "synthetic-copilot-token" {
			t.Errorf("unexpected credential")
		}
		if fail {
			return provider.CopilotDiscovery{}, errors.New("offline")
		}
		return provider.CopilotDiscovery{
			Available: []string{copilotNewModelID, "claude-sonnet-5"},
			Models:    []provider.Model{{Provider: provider.ProviderGitHubCopilot, ID: copilotNewModelID, DisplayName: "New", API: provider.APIResponses, ContextWindow: 200000, MaxOutput: 32000}},
		}, nil
	}
	return calls
}

func resetCopilotFlags() {
	copilotRestoreMu.Lock()
	clear(copilotMisses)
	copilotRestoreMu.Unlock()
	copilotDiscovered.Store(false)
	copilotAccountMu.Lock()
	copilotForegroundSnapshot = false
	copilotAccountMu.Unlock()
}

func setupCopilotHome(t *testing.T) {
	t.Helper()
	preserveProviderCatalog(t)
	t.Setenv("ZUT_HOME", t.TempDir())
	t.Setenv("COPILOT_GITHUB_TOKEN", "synthetic-copilot-token")
	t.Setenv("GITHUB_COPILOT_TOKEN", "")
	if err := config.Save(config.Config{Provider: provider.ProviderGitHubCopilot, Model: copilotNewModelID}); err != nil {
		t.Fatal(err)
	}
}

func TestResolveRestoresDiscoveredCopilotModel(t *testing.T) {
	setupCopilotHome(t)
	calls := stubCopilotDiscovery(t, false)
	const id = copilotNewModelID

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
	if resolved.Model != id || *calls != 1 {
		t.Fatalf("resolved %s/%s after %d discoveries", resolved.Provider, resolved.Model, *calls)
	}
}

func TestResolveCopilotDiscoveryIsThrottled(t *testing.T) {
	setupCopilotHome(t)
	calls := stubCopilotDiscovery(t, true)
	provider.SetAccountModels(provider.ProviderGitHubCopilot, []string{"previous"}, []provider.Model{{Provider: provider.ProviderGitHubCopilot, ID: "previous", ContextWindow: 1000, MaxOutput: 100}})

	for range 2 {
		if _, err := Resolve(Args{}, false); err != nil {
			t.Fatal(err)
		}
	}
	if *calls != 1 {
		t.Fatalf("discovery ran %d times within the retry interval", *calls)
	}
	// Once the interval elapsed, the same missing model is retried.
	ageCopilotMisses()
	if _, err := Resolve(Args{}, false); err != nil {
		t.Fatal(err)
	}
	if *calls != 2 {
		t.Fatalf("discovery ran %d times after the retry interval", *calls)
	}
	// A failed discovery keeps the previous account snapshot.
	if _, err := provider.FindModel(provider.ProviderGitHubCopilot, "previous"); err != nil {
		t.Fatal("failed refresh dropped previously discovered models")
	}
	// An offline launch falls back for the session but keeps the saved choice.
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Model != copilotNewModelID {
		t.Fatalf("offline launch rewrote saved model to %q", cfg.Model)
	}
}

func TestBackgroundRefreshKeepsForegroundCopilotSnapshot(t *testing.T) {
	setupCopilotHome(t)
	stubCopilotDiscovery(t, false)
	if _, err := Resolve(Args{}, false); err != nil {
		t.Fatal(err)
	}
	// The background refresh may see another account's token or none.
	discoverCopilotFn = func(context.Context, string) (provider.CopilotDiscovery, error) {
		return provider.CopilotDiscovery{Available: []string{"claude-sonnet-5"}}, nil
	}
	refreshCopilotModelAvailability()
	if _, err := provider.FindModel(provider.ProviderGitHubCopilot, copilotNewModelID); err != nil {
		t.Fatal("background refresh replaced the foreground snapshot")
	}
	t.Setenv("COPILOT_GITHUB_TOKEN", "")
	refreshCopilotModelAvailability()
	if _, err := provider.FindModel(provider.ProviderGitHubCopilot, copilotNewModelID); err != nil {
		t.Fatal("background refresh cleared the foreground snapshot")
	}
}

func TestResolveExplicitCopilotModelRunsDiscovery(t *testing.T) {
	setupCopilotHome(t)
	calls := stubCopilotDiscovery(t, false)
	resolved, err := Resolve(Args{Provider: provider.ProviderGitHubCopilot, Model: copilotNewModelID}, false)
	if err != nil {
		t.Fatal(err)
	}
	if resolved.Model != copilotNewModelID || *calls != 1 {
		t.Fatalf("resolved %s after %d discoveries", resolved.Model, *calls)
	}
	for range 2 {
		if _, err := Resolve(Args{Provider: provider.ProviderGitHubCopilot, Model: "typo-model"}, false); err != nil {
			t.Fatal(err)
		}
	}
	if *calls != 2 {
		t.Fatalf("missing model triggered %d discoveries, want 2", *calls)
	}
}

func ageCopilotMisses() {
	copilotRestoreMu.Lock()
	defer copilotRestoreMu.Unlock()
	for key, at := range copilotMisses {
		copilotMisses[key] = at.Add(-copilotDiscoveryRetry)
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
