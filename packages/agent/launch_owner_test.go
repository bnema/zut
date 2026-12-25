package agent

import (
	"context"
	"testing"

	"github.com/bnema/zut/packages/agent/config"
	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/agent/subagents"
	"github.com/bnema/zut/packages/agent/tools"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/stretchr/testify/require"
)

const (
	ownEndpoint   = "http://127.0.0.1:2/v1"
	otherEndpoint = "http://127.0.0.1:3/v1"
	flagEndpoint  = "http://127.0.0.1:9/v1"
)

// twoEndpoints declares two custom providers, each with its stored key.
func twoEndpoints(t *testing.T) {
	t.Helper()
	selectionHome(t)
	writeCatalogFile(t, UserModelsPath(), `{"providers":{
		"lab":{"baseUrl":"`+ownEndpoint+`","models":[{"id":"m"}]},
		"other":{"baseUrl":"`+otherEndpoint+`","models":[{"id":"o"}]}}}`)
	LoadUserModels()
	require.NoError(t, AuthStoreFor().SetAPIKey("lab", "stored-lab"))
	require.NoError(t, AuthStoreFor().SetAPIKey("other", "stored-other"))
}

func TestResolveKeepsLaunchSettingsWithTheirOwner(t *testing.T) {
	for name, tc := range map[string]struct {
		owner string
		kept  bool
	}{
		"owner":         {"other", true},
		"another":       {"lab", false},
		"unknown owner": {"gone", false},
		"no owner":      {"", true},
	} {
		t.Run(name, func(t *testing.T) {
			twoEndpoints(t)
			r, err := Resolve(Args{Provider: "other", Model: "o", APIKey: "launch-key", BaseURL: flagEndpoint, InsecureTLS: true, launchOwner: tc.owner}, true)
			require.NoError(t, err)
			want := Resolved{Credential: "stored-other", BaseURL: otherEndpoint}
			stored := "stored-other"
			if tc.kept {
				want = Resolved{Credential: "launch-key", BaseURL: flagEndpoint, InsecureTLS: true}
				stored = "launch-key"
			}
			require.Equal(t, want.Credential, r.Credential)
			require.Equal(t, want.BaseURL, r.BaseURL)
			require.Equal(t, want.InsecureTLS, r.InsecureTLS)
			require.Equal(t, stored, storedKey(t, "other"))
		})
	}
}

func TestCatalogIsNotScopedWithAnotherProvidersLaunchKey(t *testing.T) {
	selectionHome(t)
	t.Setenv("OPENCODE_API_KEY", "")
	saveLiveModels(t, map[string]string{provider.ProviderOpenCodeGo: credentialScopeForEndpoint("launch-key", "")},
		provider.Model{Provider: provider.ProviderOpenCodeGo, ID: "of-launch-key", ContextWindow: 1000, MaxOutput: 100})
	for owner, want := range map[string]bool{"anthropic": false, provider.ProviderOpenCodeGo: true} {
		args := syncDaemonCatalog(Args{Provider: provider.ProviderOpenCodeGo, APIKey: "launch-key", launchOwner: owner})
		require.Equal(t, want, listed(args, provider.ProviderOpenCodeGo, "of-launch-key"), owner)
	}
}

func TestAutoFallbackDropsLaunchSettings(t *testing.T) {
	selectionHome(t)
	require.NoError(t, AuthStoreFor().SetAPIKey("deepseek", "stored-deepseek"))
	r, err := Resolve(Args{BaseURL: flagEndpoint, launchOwner: "anthropic"}, true)
	require.NoError(t, err)
	require.Equal(t, "deepseek", r.Provider)
	require.NotEqual(t, flagEndpoint, r.BaseURL)
}

func TestLaunchKeyOfUnknownProviderNeverFollowsConfig(t *testing.T) {
	twoEndpoints(t)
	saveSelection(t, config.Config{Provider: "gone", Model: "x"})
	s := openSelectionSession(t, session.CreateSpec{Args: []string{"--api-key", "launch-key"}})
	// Another session saves a different default before the next build.
	saveSelection(t, config.Config{Provider: "other", Model: "o"})
	_, providerName, _, err := s.deps.AgentBuilder.BuildAgent()
	require.NoError(t, err)
	require.Equal(t, "other", providerName)
	require.Equal(t, "stored-other", storedKey(t, "other"))
}

func TestLaunchURLDoesNotFollowALaterLogin(t *testing.T) {
	selectionHome(t)
	s := openSelectionSession(t, session.CreateSpec{Args: []string{"--base-url", flagEndpoint}})
	require.NoError(t, AuthStoreFor().SetAPIKey("deepseek", "stored-deepseek"))
	_, err := s.ctrl.Snapshot(s.ctx)
	require.NoError(t, err)
	require.NotEqual(t, flagEndpoint, sessionRuntime(s).snapshotConfiguration().baseURL)
}

// A fallback at launch leaves the settings behind for good.
func TestLaunchURLDoesNotFollowAutomaticFallback(t *testing.T) {
	selectionHome(t)
	require.NoError(t, AuthStoreFor().SetAPIKey("deepseek", "stored-deepseek"))
	s := openSelectionSession(t, session.CreateSpec{Args: []string{"--base-url", flagEndpoint}})
	require.Equal(t, "deepseek", s.ctrl.Info().Provider)
	a := s.deps.AgentBuilder.(sessionAgentBuilder).a
	require.NoError(t, sessionToolRefresher{a}.RefreshTools())
	require.NotEqual(t, flagEndpoint, a.runtime.snapshotConfiguration().baseURL)
	require.NoError(t, s.ctrl.ReloadCredentials(s.ctx))
	require.NotEqual(t, flagEndpoint, a.runtime.snapshotConfiguration().baseURL)
}

func TestChildOfTheOwnerKeepsItsInsecureException(t *testing.T) {
	twoEndpoints(t)
	s := insecureSession(t)
	require.NoError(t, s.ctrl.SetModel(s.ctx, "other", "o"))
	require.True(t, childSpec(t, s, tools.ResidentSpawnRequest{Task: "review", Provider: "lab", Model: "m"}).InsecureTLS)
}

func insecureSession(t *testing.T, extra ...string) selectionSession {
	t.Helper()
	return openSelectionSession(t, session.CreateSpec{Args: append([]string{"--provider", "lab", "--model", "m", "--insecure"}, extra...)})
}

func insecure(s selectionSession) bool { return sessionRuntime(s).snapshotConfiguration().insecureTLS }

func childSpec(t *testing.T, s selectionSession, request tools.ResidentSpawnRequest) subagents.ResidentChildSpec {
	t.Helper()
	spec, err := sessionRuntime(s).buildResidentChildSpec(context.Background(), request, core.Registry{"read": nil})
	require.NoError(t, err)
	return spec
}

func TestInsecureStaysWithItsProvider(t *testing.T) {
	t.Run("model switch and child", func(t *testing.T) {
		twoEndpoints(t)
		s := insecureSession(t)
		require.True(t, insecure(s))
		require.NoError(t, s.ctrl.SetModel(s.ctx, "other", "o"))
		require.False(t, insecure(s))
		require.False(t, childSpec(t, s, tools.ResidentSpawnRequest{Task: "review", Model: "o"}).InsecureTLS)
		require.NoError(t, s.ctrl.SetModel(s.ctx, "lab", "m"))
		require.True(t, insecure(s))
	})
	t.Run("rescue to another provider", func(t *testing.T) {
		twoEndpoints(t)
		s := insecureSession(t)
		_, _, _, err := s.deps.AgentBuilder.BuildAgentForRescue("other", "o")
		require.NoError(t, err)
		require.False(t, insecure(s))
	})
	t.Run("rescue of the owner", func(t *testing.T) {
		twoEndpoints(t)
		s := insecureSession(t)
		_, _, _, err := s.deps.AgentBuilder.BuildAgentForRescue("lab", "m")
		require.NoError(t, err)
		require.True(t, insecure(s), "the exception covered the configured endpoint")
	})
	t.Run("rescue of the owner from a flag endpoint", func(t *testing.T) {
		twoEndpoints(t)
		s := insecureSession(t, "--base-url", flagEndpoint)
		_, _, _, err := s.deps.AgentBuilder.BuildAgentForRescue("lab", "m")
		require.NoError(t, err)
		require.False(t, insecure(s))
	})
	t.Run("resumed transcript", func(t *testing.T) {
		twoEndpoints(t)
		cwd := t.TempDir()
		path := storeTranscript(t, cwd, "other", "o")
		saveSelection(t, config.Config{Provider: "lab", Model: "m"})
		s := openSelectionSession(t, session.CreateSpec{CWD: cwd, ResumePath: path, Args: []string{"--insecure"}})
		require.Equal(t, "other", s.ctrl.Info().Provider)
		require.False(t, insecure(s))
	})
}

func requireLaunchSettings(t *testing.T, s selectionSession, spec subagents.ResidentChildSpec) {
	t.Helper()
	runtime := sessionRuntime(s)
	r, err := Resolve(residentChildArgs(runtime.args, runtime.credentialProvider, spec), true)
	require.NoError(t, err)
	require.Equal(t, "launch-key", r.Credential)
	require.Equal(t, flagEndpoint, r.BaseURL)
	require.True(t, r.InsecureTLS)
}

func TestChildNeverSplitsLaunchKeyFromItsEndpoint(t *testing.T) {
	t.Run("after a rescue", func(t *testing.T) {
		twoEndpoints(t)
		s := insecureSession(t, "--base-url", flagEndpoint, "--api-key", "launch-key")
		require.NoError(t, s.ctrl.SetModel(s.ctx, "other", "o"))
		_, _, _, err := s.deps.AgentBuilder.BuildAgentForRescue("lab", "m")
		require.NoError(t, err)
		spec := childSpec(t, s, tools.ResidentSpawnRequest{Task: "review", Provider: "lab", Model: "m"})
		spec.BaseURL, spec.InsecureTLS = ownEndpoint, false // the rescued parent's
		requireLaunchSettings(t, s, spec)
	})
	t.Run("restarted from an older journal", func(t *testing.T) {
		twoEndpoints(t)
		s := insecureSession(t, "--base-url", flagEndpoint, "--api-key", "launch-key")
		requireLaunchSettings(t, s, subagents.ResidentChildSpec{Provider: "lab", Model: "m", BaseURL: "http://127.0.0.1:7/v1"})
	})
}
