package agent

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/bnema/zut/packages/agent/config"
	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/provider/auth"
	"github.com/stretchr/testify/require"
)

const selectionKey = "synthetic-copilot-token"

func saveSelection(t *testing.T, cfg config.Config) []byte {
	t.Helper()
	require.NoError(t, config.Save(cfg))
	return configBytes(t)
}

func configBytes(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile(config.Path())
	require.NoError(t, err)
	return b
}

func selectionHome(t *testing.T) {
	t.Helper()
	preserveProviderCatalog(t)
	t.Setenv("ZUT_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
}

func TestResolveNeverReplacesRequestedModel(t *testing.T) {
	for _, tc := range []struct{ provider, model string }{
		{"anthropic", "claude-nonexistent-9"},
		{"openai", "gpt-nonexistent-9"},
		{"openrouter", "not-a-routed-model"},
		{"vercel-ai-gateway", "nonexistent-model"},
		{"opencode", "nonexistent-model"},
		{provider.ProviderGitHubCopilot, "copilot-unlisted-model"},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			selectionHome(t)
			stubCopilotDiscovery(t, true)
			before := saveSelection(t, config.Config{Provider: tc.provider, Model: tc.model})

			r, err := Resolve(Args{APIKey: selectionKey}, true)
			require.NoError(t, err)
			require.Equal(t, tc.provider, r.Provider)
			require.Equal(t, tc.model, r.Model)
			require.Equal(t, 128000, r.ContextWindow)
			require.Equal(t, 16384, r.MaxOutput)
			require.Contains(t, r.ModelNotice, tc.model)
			require.Contains(t, r.ModelNotice, tc.provider)
			require.Contains(t, r.ModelNotice, "sent as is")

			_, err = Resolve(Args{APIKey: selectionKey, strictModel: true}, true)
			if tc.provider == provider.ProviderGitHubCopilot {
				// Without an account answer, GitHub decides.
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.model)
				require.ErrorContains(t, err, tc.provider)
			}
			require.Equal(t, before, configBytes(t))

			before = saveSelection(t, config.Config{Provider: tc.provider})
			r, err = Resolve(Args{APIKey: selectionKey, strictModel: true}, true)
			require.NoError(t, err)
			require.Equal(t, defaultModelForProvider(tc.provider), r.Model)
			require.Empty(t, r.ModelNotice)
			require.Equal(t, before, configBytes(t))
		})
	}
}

func TestModelNoticeNamesTheProviderThatListsTheModel(t *testing.T) {
	selectionHome(t)
	r, err := Resolve(Args{Provider: "anthropic", Model: "deepseek-v4-pro", APIKey: selectionKey}, true)
	require.NoError(t, err)
	require.Equal(t, "anthropic", r.Provider)
	require.Equal(t, "deepseek-v4-pro", r.Model)
	require.Contains(t, r.ModelNotice, "--provider deepseek")
}

func TestUnlistedModelReachesProvider(t *testing.T) {
	for _, name := range []string{"anthropic", "vercel-ai-gateway", "minimax", "kimi", "openai", "openai-responses", "openai-codex", "google", "openrouter"} {
		t.Run(name, func(t *testing.T) {
			selectionHome(t)
			if name == "openai-codex" {
				// Codex refreshes its subscription token before each request.
				require.NoError(t, AuthStoreFor().SetOAuth("openai", auth.OAuthToken{
					AccessToken: selectionKey, AccountID: "synthetic-account", Expiry: time.Now().Add(time.Hour),
				}))
			}
			sent := make(chan string, 8)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				select {
				case sent <- r.URL.Path + " " + string(body):
				default:
				}
				http.Error(w, "unknown model", http.StatusBadRequest)
			}))
			t.Cleanup(server.Close)
			r, err := Resolve(Args{Provider: name, Model: "brand-new-model", APIKey: selectionKey, BaseURL: server.URL}, true)
			require.NoError(t, err)
			events, err := r.NewClient().Stream(context.Background(), provider.Request{
				Model:    r.Model,
				Messages: []provider.Message{{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "hi"}}}},
			})
			if err == nil {
				for range events {
				}
			}
			select {
			case got := <-sent:
				require.Contains(t, got, "brand-new-model")
			default:
				t.Fatalf("request never left the client: %v", err)
			}
		})
	}
}

func TestResolveRejectsUnknownExplicitProvider(t *testing.T) {
	selectionHome(t)
	before := saveSelection(t, config.Config{Provider: "openai", Model: "gpt-5"})
	for _, requireCred := range []bool{false, true} {
		_, err := Resolve(Args{Provider: "made-up-provider", APIKey: selectionKey}, requireCred)
		require.ErrorContains(t, err, `unknown provider "made-up-provider"`)
	}
	require.Equal(t, before, configBytes(t))
}

func TestResolveKeepsUnknownSavedProvider(t *testing.T) {
	saved := config.Config{Provider: "made-up-provider", Model: "some-model"}
	profile := config.Config{ActiveModelProfile: 1, QuickModelShortcuts: []config.QuickModelShortcut{{Provider: "made-up-provider", Model: "some-model"}}}
	for name, cfg := range map[string]config.Config{"config": saved, "profile": profile} {
		t.Run(name, func(t *testing.T) {
			selectionHome(t)
			before := saveSelection(t, cfg)

			// An explicit key must not travel to some other provider.
			r, err := Resolve(Args{APIKey: selectionKey}, false)
			require.NoError(t, err)
			require.Equal(t, "made-up-provider", r.Provider)
			require.Equal(t, "some-model", r.Model)
			require.False(t, r.HasCredential())

			_, err = Resolve(Args{APIKey: selectionKey}, true)
			require.ErrorContains(t, err, `unknown provider "made-up-provider"`)
			require.ErrorContains(t, err, "/model")
			require.NotContains(t, err.Error(), "_API_KEY")
			require.Equal(t, before, configBytes(t))
			creds, err := AuthStoreFor().Load()
			require.NoError(t, err)
			require.NotContains(t, creds.AdditionalAPIKeyCreds, "made-up-provider")
		})
	}
}

func TestAutoFallbackKeepsRequestedModel(t *testing.T) {
	env := []string{"OPENAI_API_KEY=synthetic-openai", "DEEPSEEK_API_KEY=synthetic-deepseek"}
	for _, tc := range []struct{ name, model, wantProvider, wantModel string }{
		{"provider that lists the model", "deepseek-v4-pro", "deepseek", "deepseek-v4-pro"},
		{"no provider lists the model", "nonexistent-model", "anthropic", "nonexistent-model"},
		{"nothing requested", "", "openai", defaultModelForProvider("openai")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			selectionHome(t)
			before := saveSelection(t, config.Config{Model: tc.model})
			r, err := Resolve(Args{Env: env}, false)
			require.NoError(t, err)
			require.Equal(t, tc.wantProvider, r.Provider)
			require.Equal(t, tc.wantModel, r.Model)
			require.Equal(t, before, configBytes(t))
		})
	}
}

func TestDaemonSessionOpensWithUnknownSavedProvider(t *testing.T) {
	selectionHome(t)
	before := saveSelection(t, config.Config{Provider: "made-up-provider", Model: "some-model"})
	deps, cleanup, err := NewSessionDeps(context.Background(), session.CreateSpec{
		CWD: t.TempDir(), Env: []string{}, Args: []string{"--no-ext", "--no-mcp"},
	}, "test")
	require.NoError(t, err)
	t.Cleanup(cleanup)
	require.Equal(t, "made-up-provider", deps.Provider)
	require.Equal(t, "some-model", deps.Model)

	_, _, _, err = deps.AgentBuilder.BuildAgent()
	require.ErrorContains(t, err, "pick another with /model")

	_, providerName, model, err := deps.AgentBuilder.BuildAgentForRescue("ollama", "llama-local")
	require.NoError(t, err)
	require.Equal(t, "ollama", providerName)
	require.Equal(t, "llama-local", model)
	require.Equal(t, before, configBytes(t))
}
