package agent

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/bnema/zut/packages/agent/config"
	"github.com/bnema/zut/packages/agent/session"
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
	clear(copilotResults)
	copilotRestoreMu.Unlock()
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

	before := configBytes(t)
	for range 2 {
		resolved, err := Resolve(Args{}, false)
		if err != nil {
			t.Fatal(err)
		}
		// An offline launch keeps the saved model.
		if resolved.Model != copilotNewModelID || resolved.modelNotice == "" {
			t.Fatalf("resolved %q (notice %q)", resolved.Model, resolved.modelNotice)
		}
	}
	if *calls != 1 {
		t.Fatalf("discovery ran %d times within the retry interval", *calls)
	}
	// Once the interval elapsed, the discovery is retried.
	ageCopilotResults()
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
	if got := configBytes(t); !bytes.Equal(got, before) {
		t.Fatalf("offline launch rewrote config.json: %s", got)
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
	// The successful discovery answers for other missing models too.
	if *calls != 1 {
		t.Fatalf("missing model triggered %d discoveries, want 1", *calls)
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

// copilotSession opens a daemon session on a listed Copilot model.
func copilotSession(t *testing.T) selectionSession {
	t.Helper()
	return openSelectionSession(t, session.CreateSpec{
		Env:  []string{"COPILOT_GITHUB_TOKEN=synthetic-copilot-token"},
		Args: []string{"--provider", "github-copilot", "--model", "claude-sonnet-5"},
	})
}

func setupCopilotSelection(t *testing.T, fail bool) *int {
	t.Helper()
	selectionHome(t)
	saveSelection(t, config.Config{Provider: provider.ProviderGitHubCopilot, Model: "claude-sonnet-5"})
	return stubCopilotDiscovery(t, fail)
}

// accountLessModel is in zut's static list but not in the stubbed account.
func accountLessModel(t *testing.T) string {
	t.Helper()
	for _, m := range provider.Catalog {
		if m.Provider == provider.ProviderGitHubCopilot && m.ID != "claude-sonnet-5" {
			return m.ID
		}
	}
	t.Fatal("no other static Copilot model")
	return ""
}

func TestSessionChecksCopilotAccountOnSelection(t *testing.T) {
	calls := setupCopilotSelection(t, false)
	static := accountLessModel(t)
	s := copilotSession(t)
	for _, id := range []string{static, "copilot-typo"} {
		s.requireRefused(t, `model "`+id+`" is not available for your GitHub Copilot account; an administrator may need to enable it`,
			func() error { return s.ctrl.SetModel(s.ctx, provider.ProviderGitHubCopilot, id) })
	}
	if *calls != 1 {
		t.Fatalf("discoveries = %d, want one reused result", *calls)
	}
	ageCopilotResults()
	if err := s.ctrl.SetModel(s.ctx, provider.ProviderGitHubCopilot, copilotNewModelID); err != nil {
		t.Fatal(err)
	}
	if *calls != 2 {
		t.Fatalf("discoveries = %d, want one per selection", *calls)
	}
}

func TestSessionAcceptsCopilotModelWhenDiscoveryFails(t *testing.T) {
	calls := setupCopilotSelection(t, true)
	static := accountLessModel(t)
	s := copilotSession(t)
	for i, id := range []string{static, "copilot-unknown"} {
		if err := s.ctrl.SetModel(s.ctx, provider.ProviderGitHubCopilot, id); err != nil {
			t.Fatal(err)
		}
		if *calls != i+1 {
			t.Fatalf("discoveries = %d after %d selections", *calls, i+1)
		}
	}
}

func TestSessionAcceptsUserDefinedCopilotModel(t *testing.T) {
	calls := setupCopilotSelection(t, false)
	writeCatalogFile(t, UserModelsPath(), `{"providers":{"github-copilot":{"models":[{"id":"mine"}]}}}`)
	s := copilotSession(t)
	if err := s.ctrl.SetModel(s.ctx, provider.ProviderGitHubCopilot, "mine"); err != nil {
		t.Fatal(err)
	}
	if *calls != 0 {
		t.Fatalf("discoveries = %d for a user-defined model", *calls)
	}
}

func TestCopilotAccountResultsAreScopedByCredential(t *testing.T) {
	preserveProviderCatalog(t)
	previous := discoverCopilotFn
	resetCopilotFlags()
	t.Cleanup(func() { discoverCopilotFn = previous; resetCopilotFlags() })
	calls := 0
	discoverCopilotFn = func(_ context.Context, cred string) (provider.CopilotDiscovery, error) {
		calls++
		return provider.CopilotDiscovery{Available: []string{"model-of-" + cred}}, nil
	}
	for _, cred := range []string{"a", "b", "a", "b"} {
		found, err := copilotAccount(cred, false)
		if err != nil || len(found.Available) != 1 || found.Available[0] != "model-of-"+cred {
			t.Fatalf("account %s: %v %v", cred, found.Available, err)
		}
	}
	if calls != 2 {
		t.Fatalf("discoveries = %d, want one per credential", calls)
	}
}

func ageCopilotResults() {
	copilotRestoreMu.Lock()
	defer copilotRestoreMu.Unlock()
	for _, result := range copilotResults {
		result.at = result.at.Add(-copilotDiscoveryRetry)
	}
}

func TestResolveKeepsCopilotModelWhenDiscoveryFails(t *testing.T) {
	const model = "copilot-unlisted-model"
	selectionHome(t)
	stubCopilotDiscovery(t, true)
	before := saveSelection(t, config.Config{Provider: provider.ProviderGitHubCopilot, Model: model})
	r, err := Resolve(Args{APIKey: selectionKey}, true)
	if err != nil {
		t.Fatal(err)
	}
	if r.Model != model || r.ContextWindow != 128000 || r.MaxOutput != 16384 || !strings.Contains(r.modelNotice, "sent as is") {
		t.Fatalf("resolved %s (%d/%d): %q", r.Model, r.ContextWindow, r.MaxOutput, r.modelNotice)
	}
	// Without an account answer, GitHub decides even on a selection.
	if _, err := Resolve(Args{APIKey: selectionKey, strictModel: true}, true); err != nil {
		t.Fatal(err)
	}
	if got := configBytes(t); !bytes.Equal(got, before) {
		t.Fatalf("Resolve rewrote config.json: %s", got)
	}
}

func TestOwnCopilotEndpointSkipsAccountCheck(t *testing.T) {
	calls := setupCopilotSelection(t, false)
	writeCatalogFile(t, UserModelsPath(), `{"providers":{"github-copilot":{"baseUrl":"http://127.0.0.1:1"}}}`)
	LoadUserModels()
	for _, strict := range []bool{false, true} {
		if _, err := Resolve(Args{Provider: provider.ProviderGitHubCopilot, Model: "own-model", APIKey: selectionKey, strictModel: strict}, true); err != nil {
			t.Fatal(err)
		}
	}
	// The background refresh must not send that endpoint's key to GitHub.
	t.Setenv("COPILOT_GITHUB_TOKEN", selectionKey)
	refreshCopilotModelAvailability()
	if *calls != 0 {
		t.Fatalf("discoveries = %d for a private endpoint", *calls)
	}
}

func TestCopilotAccountPanicIsAFailureForWaiters(t *testing.T) {
	previous := discoverCopilotFn
	resetCopilotFlags()
	t.Cleanup(func() { discoverCopilotFn = previous; resetCopilotFlags() })
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		discoverCopilotFn = func(context.Context, string) (provider.CopilotDiscovery, error) {
			<-release
			panic("discovery broke")
		}
		panicked := make(chan any, 1)
		go func() {
			defer func() { panicked <- recover() }()
			_, _ = copilotAccount("a", false)
		}()
		synctest.Wait()
		waiter := make(chan error, 1)
		go func() {
			_, err := copilotAccount("a", false)
			waiter <- err
		}()
		synctest.Wait()
		close(release)
		if err := <-waiter; err == nil {
			t.Error("a waiter read a panicked discovery as an empty account")
		}
		if <-panicked == nil {
			t.Error("the panic was swallowed")
		}
	})
}

func TestCopilotAccountSharesOneCallPerCredential(t *testing.T) {
	previous := discoverCopilotFn
	resetCopilotFlags()
	t.Cleanup(func() { discoverCopilotFn = previous; resetCopilotFlags() })
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		var calls atomic.Int32
		discoverCopilotFn = func(_ context.Context, cred string) (provider.CopilotDiscovery, error) {
			calls.Add(1)
			if cred == "slow" {
				<-release
				return provider.CopilotDiscovery{}, errors.New("offline")
			}
			return provider.CopilotDiscovery{Available: []string{cred}}, nil
		}
		failures := make(chan error, 3)
		for range 3 {
			go func() {
				_, err := copilotAccount("slow", false)
				failures <- err
			}()
		}
		synctest.Wait()
		// Another account does not wait for the slow one.
		if found, err := copilotAccount("fast", false); err != nil || len(found.Available) != 1 {
			t.Errorf("fast account: %v %v", found.Available, err)
		}
		close(release)
		for range 3 {
			if err := <-failures; err == nil {
				t.Error("a waiting caller did not get the failure")
			}
		}
		if n := calls.Load(); n != 2 {
			t.Fatalf("discoveries = %d, want one per credential", n)
		}
		// A later selection retries after a failure.
		_, _ = copilotAccount("slow", false)
		if n := calls.Load(); n != 3 {
			t.Fatalf("discoveries = %d, want a retry", n)
		}
		// Expired entries are dropped.
		ageCopilotResults()
		_, _ = copilotAccount("new", false)
		copilotRestoreMu.Lock()
		defer copilotRestoreMu.Unlock()
		if len(copilotResults) != 1 {
			t.Fatalf("results = %d, want only the new one", len(copilotResults))
		}
	})
}
