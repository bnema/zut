package agent

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/provider/auth"
	"github.com/stretchr/testify/require"
)

// captureStderr returns what is written to stderr from now on.
func captureStderr(t *testing.T) func() string {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "stderr")
	require.NoError(t, err)
	previous := os.Stderr
	os.Stderr = f
	t.Cleanup(func() { os.Stderr = previous; _ = f.Close() })
	return func() string {
		b, err := os.ReadFile(f.Name())
		require.NoError(t, err)
		return string(b)
	}
}

func TestBrokenModelsFileKeepsLastGoodModels(t *testing.T) {
	selectionHome(t)
	writeCatalogFile(t, UserModelsPath(), labModelsJSON)
	syncDaemonCatalog(Args{})
	stderr := captureStderr(t)
	requireLab := func() {
		t.Helper()
		m, err := provider.FindModel("lab", "lab-model")
		require.NoError(t, err)
		require.Equal(t, "http://127.0.0.1:1/v1", m.BaseURL)
		require.Contains(t, provider.CustomProviders(), "lab")
	}

	writeCatalogFile(t, UserModelsPath(), labModelsJSON[:20]) // half written
	for range 3 {
		syncDaemonCatalog(Args{})
		requireLab()
	}
	require.Equal(t, 1, strings.Count(stderr(), "models.json"), stderr())

	writeCatalogFile(t, UserModelsPath(), strings.Replace(labModelsJSON, "4321", "8765", 1))
	syncDaemonCatalog(Args{})
	m, err := provider.FindModel("lab", "lab-model")
	require.NoError(t, err)
	require.Equal(t, 8765, m.ContextWindow)

	// An unreadable file keeps them too; an absent one clears them.
	require.NoError(t, os.Remove(UserModelsPath()))
	require.NoError(t, os.Mkdir(UserModelsPath(), 0o700))
	syncDaemonCatalog(Args{})
	require.Contains(t, provider.CustomProviders(), "lab")
	require.NoError(t, os.Remove(UserModelsPath()))
	syncDaemonCatalog(Args{})
	require.NotContains(t, provider.CustomProviders(), "lab")
	_, err = provider.FindModel("lab", "lab-model")
	require.Error(t, err)
}

func discoveryConfig(first, second string) string {
	out := `{"providers":{"kept":{"baseUrl":"` + second + `","auth":"none","discover":true}`
	if first != "" {
		out += `,"changed":` + first
	}
	return out + `}}`
}

func TestCustomConfigChangeDropsDiscoveredModels(t *testing.T) {
	const before = `{"baseUrl":"http://127.0.0.1:1/v1","auth":"none","discover":true}`
	for name, after := range map[string]string{
		"base url": `{"baseUrl":"http://127.0.0.1:2/v1","auth":"none","discover":true}`,
		"api":      `{"baseUrl":"http://127.0.0.1:1/v1","auth":"none","discover":true,"api":"anthropic"}`,
		"auth":     `{"baseUrl":"http://127.0.0.1:1/v1","discover":true}`,
		"discover": `{"baseUrl":"http://127.0.0.1:1/v1","auth":"none"}`,
		"removed":  ``,
	} {
		t.Run(name, func(t *testing.T) {
			selectionHome(t)
			writeCatalogFile(t, UserModelsPath(), discoveryConfig(before, "http://127.0.0.1:3/v1"))
			syncDaemonCatalog(Args{})
			for _, id := range []string{"changed", "kept"} {
				provider.SetManagedModelsForProvider(id, []provider.Model{{Provider: id, ID: "found", Source: "live"}})
			}
			writeCatalogFile(t, UserModelsPath(), discoveryConfig(after, "http://127.0.0.1:3/v1"))
			syncDaemonCatalog(Args{})
			_, err := provider.FindModel("changed", "found")
			require.Error(t, err)
			_, err = provider.FindModel("kept", "found")
			require.NoError(t, err)
		})
	}
}

func TestDiscoveryInFlightDoesNotPublishForOldConfig(t *testing.T) {
	selectionHome(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	asked, answer := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(asked)
		select {
		case <-answer:
		case <-ctx.Done():
		}
		_, _ = io.WriteString(w, `{"data":[{"id":"old-endpoint-model"}]}`)
	}))
	t.Cleanup(server.Close)
	writeCatalogFile(t, UserModelsPath(), discoveryConfig(`{"baseUrl":"`+server.URL+`","auth":"none","discover":true}`, "http://127.0.0.1:3/v1"))
	syncDaemonCatalog(Args{})

	done := make(chan error, 1)
	go func() { done <- refreshCustomProviderModel(ctx, "changed", apiKeyCommandSkip) }()
	<-asked
	writeCatalogFile(t, UserModelsPath(), discoveryConfig(`{"baseUrl":"http://127.0.0.1:2/v1","auth":"none","discover":true}`, "http://127.0.0.1:3/v1"))
	syncDaemonCatalog(Args{})
	close(answer)
	require.NoError(t, <-done)
	_, err := provider.FindModel("changed", "old-endpoint-model")
	require.Error(t, err)
}

func ollamaArgs(key string) Args {
	return Args{Provider: provider.ProviderOllama, Env: []string{"OLLAMA_API_KEY=" + key}}
}

func listed(args Args, providerName, id string) bool {
	_, err := findModelForResolve(providerName, id, args.modelCatalog)
	return err == nil
}

func codexLogin(t *testing.T, account string) {
	t.Helper()
	require.NoError(t, AuthStoreFor().SetOAuth("openai", auth.OAuthToken{
		AccessToken: "synthetic-" + account, AccountID: account, Expiry: time.Now().Add(time.Hour),
	}))
}

func TestCatalogNeverKeepsAnotherCredentialsModels(t *testing.T) {
	selectionHome(t)
	t.Setenv("OLLAMA_API_KEY", "")
	codexLogin(t, "account-a")
	saveLiveModels(t,
		map[string]string{
			provider.ProviderOllama:      credentialScopeForEndpoint("key-a", provider.OllamaCloudBaseURL),
			provider.ProviderOpenAICodex: "account-a",
		},
		provider.Model{Provider: provider.ProviderOllama, ID: "ollama-of-a", ContextWindow: 1111, MaxOutput: 100},
		provider.Model{Provider: provider.ProviderOpenAICodex, ID: "codex-of-a", ContextWindow: 2222, MaxOutput: 100})
	a := syncDaemonCatalog(ollamaArgs("key-a"))
	require.True(t, listed(a, provider.ProviderOllama, "ollama-of-a"))
	require.True(t, listed(a, provider.ProviderOpenAICodex, "codex-of-a"))
	// Live models of a provider without a credential scope stay.
	provider.SetLiveModels(append(provider.Active(), provider.Model{Provider: provider.ProviderOpenAI, ID: "unscoped-live"}))

	codexLogin(t, "account-b")
	b := syncDaemonCatalog(ollamaArgs("key-b"))
	require.False(t, listed(b, provider.ProviderOllama, "ollama-of-a"))
	require.False(t, listed(b, provider.ProviderOpenAICodex, "codex-of-a"))
	require.True(t, listed(b, provider.ProviderOpenAICodex, "gpt-5.5"), "static models stay")
	require.True(t, listed(b, provider.ProviderOpenAI, "unscoped-live"))

	// Another session's sync does not change what a resolve already captured.
	require.True(t, listed(a, provider.ProviderOllama, "ollama-of-a"))
	require.True(t, listed(a, provider.ProviderOpenAICodex, "codex-of-a"))
	a.Model = "ollama-of-a"
	r, err := Resolve(a, false)
	require.NoError(t, err)
	require.Equal(t, 1111, r.ContextWindow)
	require.Empty(t, r.ModelCatalogSnapshot())
}

// A session already built keeps working after another account's sync removed
// its live model from the shared catalog.
func TestResolvedClientKeepsItsAccountModel(t *testing.T) {
	selectionHome(t)
	codexLogin(t, "account-a")
	saveLiveModels(t, map[string]string{provider.ProviderOpenAICodex: "account-a"},
		provider.Model{Provider: provider.ProviderOpenAICodex, ID: "codex-of-a", ContextWindow: 2222, MaxOutput: 100})
	sent := make(chan struct{}, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		select {
		case sent <- struct{}{}:
		default:
		}
		http.Error(w, "stop here", http.StatusBadRequest)
	}))
	t.Cleanup(server.Close)
	r, err := Resolve(syncDaemonCatalog(Args{Provider: provider.ProviderOpenAICodex, Model: "codex-of-a", BaseURL: server.URL}), true)
	require.NoError(t, err)
	client := r.NewClient()

	codexLogin(t, "account-b")
	syncDaemonCatalog(Args{})
	codexLogin(t, "account-a")

	events, err := client.Stream(context.Background(), provider.Request{Model: r.Model,
		Messages: []provider.Message{{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "hi"}}}}})
	if err == nil {
		for range events {
		}
	}
	select {
	case <-sent:
	default:
		t.Fatalf("request never left the client: %v", err)
	}
}
