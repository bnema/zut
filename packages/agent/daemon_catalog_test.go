package agent

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/provider"
	"github.com/stretchr/testify/require"
)

const labModelsJSON = `{"providers":{"lab":{"baseUrl":"http://127.0.0.1:1/v1","auth":"none","models":[{"id":"lab-model","contextWindow":4321,"maxTokens":100}]}}}`

func writeCatalogFile(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	// The custom provider registry is global and not covered by
	// preserveProviderCatalog.
	absent := filepath.Join(t.TempDir(), "absent.json")
	t.Cleanup(func() { provider.LoadUserModelsWithWarnings(absent) })
}

func saveLiveModels(t *testing.T, scopes map[string]string, models ...provider.Model) {
	t.Helper()
	require.NoError(t, provider.SaveCache(ModelCachePath(), provider.ModelCache{
		Version:        provider.ModelCacheVersion,
		FetchedAt:      time.Now(),
		Models:         models,
		ProviderScopes: scopes,
	}))
}

func TestDaemonSessionSeesCatalogFilesChangedAfterStart(t *testing.T) {
	preserveProviderCatalog(t)
	home := sessionAssemblyEnv(t)
	server := sessionAssemblyProvider(t)
	deps, cleanup, err := NewSessionDeps(context.Background(), session.CreateSpec{
		CWD:  t.TempDir(),
		Args: sessionAssemblyArgs(server),
		Env:  []string{},
	}, "test")
	require.NoError(t, err)
	t.Cleanup(cleanup)

	writeCatalogFile(t, filepath.Join(home, "models.json"), labModelsJSON)
	agent, providerName, model, err := deps.AgentBuilder.BuildAgentFor("lab", "lab-model")
	require.NoError(t, err)
	require.Equal(t, "lab", providerName)
	require.Equal(t, "lab-model", model)
	require.Equal(t, 4321, agent.ContextWindow)

	for _, id := range []string{"gpt-live-one", "gpt-live-second"} {
		saveLiveModels(t, nil, provider.Model{Provider: provider.ProviderOpenAI, ID: id, ContextWindow: 1234, MaxOutput: 100})
		_, _, model, err = deps.AgentBuilder.BuildAgentFor(provider.ProviderOpenAI, id)
		require.NoError(t, err)
		require.Equal(t, id, model)
	}

	require.NoError(t, os.Remove(filepath.Join(home, "models.json")))
	syncDaemonCatalog(Args{})
	require.NotContains(t, provider.CustomProviders(), "lab")
}

func TestDaemonSessionStartsWithUserModels(t *testing.T) {
	preserveProviderCatalog(t)
	home := sessionAssemblyEnv(t)
	writeCatalogFile(t, filepath.Join(home, "models.json"), labModelsJSON)
	deps, cleanup, err := NewSessionDeps(context.Background(), session.CreateSpec{
		CWD:  t.TempDir(),
		Args: []string{"--provider", "lab", "--model", "lab-model", "--no-ext", "--no-mcp"},
		Env:  []string{},
	}, "test")
	require.NoError(t, err)
	t.Cleanup(cleanup)
	require.Equal(t, "lab", deps.Provider)
	require.Equal(t, "lab-model", deps.Model)
}

func TestDaemonCatalogScopesOpenCodeGoToSessionCredential(t *testing.T) {
	preserveProviderCatalog(t)
	sessionAssemblyEnv(t)
	t.Setenv("OPENCODE_API_KEY", "")
	saveLiveModels(t,
		map[string]string{provider.ProviderOpenCodeGo: credentialScopeForEndpoint("key-a", "")},
		provider.Model{Provider: provider.ProviderOpenCodeGo, ID: "only-for-a", ContextWindow: 1000, MaxOutput: 100})
	has := func(key string) bool {
		args := syncDaemonCatalog(Args{Provider: provider.ProviderOpenCodeGo, Env: []string{"OPENCODE_API_KEY=" + key}})
		require.NotNil(t, args.modelCatalog)
		_, err := findModelForResolve(provider.ProviderOpenCodeGo, "only-for-a", args.modelCatalog)
		return err == nil
	}
	require.True(t, has("key-a"))
	require.False(t, has("key-b"))
	require.True(t, has("key-a"))
}

func TestDaemonCatalogConcurrentReloadKeepsCustomProvider(t *testing.T) {
	preserveProviderCatalog(t)
	home := sessionAssemblyEnv(t)
	path := filepath.Join(home, "models.json")
	writeCatalogFile(t, path, labModelsJSON)
	args := Args{Provider: "lab", Model: "lab-model", CWD: t.TempDir(), NoContextFiles: true, NoSkill: true}
	syncDaemonCatalog(args)

	var wg sync.WaitGroup
	for worker := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 10 {
				// A new modification time forces a reload.
				stamp := time.Unix(int64(1000*worker+i), 0)
				if err := os.Chtimes(path, stamp, stamp); err != nil {
					t.Error(err)
					return
				}
				resolved, err := Resolve(syncDaemonCatalog(args), false)
				if err != nil {
					t.Error(err)
					return
				}
				if resolved.Provider != "lab" || resolved.ContextWindow != 4321 {
					t.Errorf("resolved %s/%s window %d", resolved.Provider, resolved.Model, resolved.ContextWindow)
					return
				}
			}
		}()
	}
	wg.Wait()
}
