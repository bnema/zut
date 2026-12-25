package agent

import (
	"context"
	"testing"

	"github.com/bnema/zut/packages/agent/config"
	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/agent/subagents"
	"github.com/bnema/zut/packages/agent/tools"
	"github.com/bnema/zut/packages/core"
	"github.com/stretchr/testify/require"
)

const labEndpointJSON = `{"providers":{"lab":{"baseUrl":"http://127.0.0.1:2/v1","models":[{"id":"lab-model"}]}}}`

func storedKey(t *testing.T, providerName string) string {
	t.Helper()
	creds, err := AuthStoreFor().Load()
	require.NoError(t, err)
	return creds.AdditionalAPIKeyCreds[providerName].APIKey
}

func sessionRuntime(s selectionSession) *subagentRuntime {
	return s.deps.AgentBuilder.(sessionAgentBuilder).a.runtime
}

func TestLaunchKeyDoesNotReachChildOfStoredProvider(t *testing.T) {
	selectionHome(t)
	writeCatalogFile(t, UserModelsPath(), labEndpointJSON)
	require.NoError(t, AuthStoreFor().SetAPIKey("lab", "synthetic-lab"))
	cwd := t.TempDir()
	path := storeTranscript(t, cwd, "lab", "lab-model")
	saveSelection(t, unusableDefaults["default without credential"])
	s := openSelectionSession(t, session.CreateSpec{CWD: cwd, ResumePath: path, Args: []string{"--api-key", "synthetic-anthropic"}})
	require.Equal(t, "lab", s.ctrl.Info().Provider)

	runtime := sessionRuntime(s)
	spec, err := runtime.buildResidentChildSpec(context.Background(), tools.ResidentSpawnRequest{Task: "review", Model: "lab-model"}, core.Registry{"read": nil})
	require.NoError(t, err)
	require.Equal(t, "synthetic-lab", storedKey(t, "lab"), "the probe overwrote the stored key")

	args := residentChildArgs(runtime.args, runtime.credentialProvider, spec)
	require.Empty(t, args.APIKey)
	child, err := newResidentChildRunner(args, spec, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = child.(*residentAgentRuntime).Close() })
	require.Equal(t, "synthetic-lab", storedKey(t, "lab"))
}

func TestChildOfTheKeyOwnerKeepsKeyAndURL(t *testing.T) {
	selectionHome(t)
	require.NoError(t, AuthStoreFor().SetAPIKey("deepseek", "synthetic-deepseek"))
	s := openSelectionSession(t, session.CreateSpec{Args: openAIArgs("gpt-5")})
	require.NoError(t, s.ctrl.SetModel(s.ctx, "deepseek", "deepseek-v4-pro"))
	runtime := sessionRuntime(s)
	spec, err := runtime.buildResidentChildSpec(context.Background(), tools.ResidentSpawnRequest{Task: "review", Provider: "openai", Model: "gpt-5"}, core.Registry{"read": nil})
	require.NoError(t, err)
	// The key and base URL given at launch travel together.
	require.Equal(t, "http://127.0.0.1:1", spec.BaseURL)
	require.Equal(t, "test-key", residentChildArgs(runtime.args, runtime.credentialProvider, spec).APIKey)
}

func TestKeyOwnerDefaultsToTheResolvedProvider(t *testing.T) {
	runtime := newSubagentRuntime(subagentRuntimeConfig{Root: t.TempDir(), RepoRoot: t.TempDir(), Provider: "openai"})
	t.Cleanup(func() { _ = runtime.Close(context.Background()) })
	require.Equal(t, "openai", runtime.credentialProvider)
	require.Empty(t, residentChildArgs(Args{APIKey: "k"}, runtime.credentialProvider, subagents.ResidentChildSpec{Provider: "deepseek"}).APIKey)
}

func TestLaunchKeyOfUnknownDefaultStaysAway(t *testing.T) {
	selectionHome(t)
	writeCatalogFile(t, UserModelsPath(), labEndpointJSON)
	cwd := t.TempDir()
	path := storeTranscript(t, cwd, "lab", "lab-model")
	saveSelection(t, unusableDefaults["unknown default"])
	s := openSelectionSession(t, session.CreateSpec{CWD: cwd, ResumePath: path, Args: []string{"--api-key", "synthetic-other"}})
	require.Equal(t, "lab", s.ctrl.Info().Provider)
	require.Empty(t, storedKey(t, "lab"))
}

func TestWaitingSessionStaysOnItsStoredProvider(t *testing.T) {
	selectionHome(t)
	cwd := t.TempDir()
	path := storeTranscript(t, cwd, "openai", "gpt-5")
	s := openSelectionSession(t, session.CreateSpec{CWD: cwd, ResumePath: path})
	require.NoError(t, AuthStoreFor().SetAPIKey("anthropic", "synthetic-anthropic"))
	_, err := s.ctrl.Snapshot(s.ctx)
	require.NoError(t, err)
	require.Equal(t, "openai", s.ctrl.Info().Provider)
	require.Equal(t, "gpt-5", s.ctrl.Info().Model)
}

func TestBuildAfterCloseOpensNoSession(t *testing.T) {
	selectionHome(t)
	cwd := t.TempDir()
	s := openSelectionSession(t, session.CreateSpec{CWD: cwd})
	builder := s.deps.AgentBuilder.(sessionAgentBuilder)
	s.close()
	// A rescue build runs off the session actor and can finish after it closed.
	_, _, _, err := builder.BuildAgentForRescue("ollama", "llama-local")
	require.NoError(t, err)
	require.Empty(t, core.ListSessions(config.ZutHome(), cwd))
	builder.a.mu.Lock()
	defer builder.a.mu.Unlock()
	require.Nil(t, builder.a.sess)
}

func TestPlainLaunchPicksUpTheLoggedInProvider(t *testing.T) {
	selectionHome(t)
	s := openSelectionSession(t, session.CreateSpec{})
	require.NoError(t, AuthStoreFor().SetAPIKey("deepseek", "synthetic-deepseek"))
	_, err := s.ctrl.Snapshot(s.ctx)
	require.NoError(t, err)
	a := s.deps.AgentBuilder.(sessionAgentBuilder).a
	require.NotNil(t, a.liveAgent())
	a.mu.Lock()
	providerName := a.provider
	a.mu.Unlock()
	require.Equal(t, "deepseek", providerName)
	// Later rebuilds keep it.
	require.NoError(t, sessionToolRefresher{a}.RefreshTools())
}
