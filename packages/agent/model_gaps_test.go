package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/bnema/zut/packages/agent/config"
	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/agent/subagents"
	"github.com/bnema/zut/packages/agent/tools"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/stretchr/testify/require"
)

func storeTranscript(t *testing.T, cwd, providerName, model string) string {
	t.Helper()
	sess, err := core.NewSession(config.ZutHome(), cwd, providerName, model, "test")
	require.NoError(t, err)
	require.NoError(t, sess.AppendMessage(provider.Message{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "stored prompt"}}}))
	require.NoError(t, sess.Close())
	return sess.Path
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	return string(b)
}

var openAIEnv = []string{"OPENAI_API_KEY=synthetic-openai"}

// unusableDefaults are saved providers that give no credential.
var unusableDefaults = map[string]config.Config{
	"unknown default":            {Provider: "made-up-provider", Model: "some-model"},
	"default without credential": {Provider: "anthropic", Model: "claude-sonnet-5-5"},
}

func TestRequestedTranscriptResolvesItsOwnSelection(t *testing.T) {
	for name, saved := range unusableDefaults {
		t.Run(name, func(t *testing.T) {
			for how, spec := range map[string]func(cwd, path string) session.CreateSpec{
				"--session": func(cwd, path string) session.CreateSpec {
					return session.CreateSpec{CWD: cwd, Args: []string{"--session", path}}
				},
				"--continue": func(cwd, _ string) session.CreateSpec {
					return session.CreateSpec{CWD: cwd, Args: []string{"--continue"}}
				},
				"--resume": func(cwd, path string) session.CreateSpec {
					snapshot, err := core.ReadSessionSnapshot(path)
					require.NoError(t, err)
					return session.CreateSpec{CWD: cwd, Args: []string{"--resume", snapshot.Meta.ID}}
				},
				"resume path": func(cwd, path string) session.CreateSpec { return session.CreateSpec{CWD: cwd, ResumePath: path} },
				"fork": func(cwd, path string) session.CreateSpec {
					return session.CreateSpec{CWD: cwd, Fork: &session.ForkSpec{ParentPath: path, UpToMessage: 1}}
				},
			} {
				t.Run(how, func(t *testing.T) {
					selectionHome(t)
					cwd := t.TempDir()
					path := storeTranscript(t, cwd, "openai", "gpt-5")
					saveSelection(t, saved)
					create := spec(cwd, path)
					create.Env = openAIEnv
					s := openSelectionSession(t, create)
					require.Equal(t, "openai", s.ctrl.Info().Provider)
					require.Equal(t, "gpt-5", s.ctrl.Info().Model)
					require.Contains(t, s.sessionFile(t), "stored prompt")
				})
			}
		})
	}
}

func TestExplicitModelOverridesStoredModel(t *testing.T) {
	selectionHome(t)
	cwd := t.TempDir()
	path := storeTranscript(t, cwd, "openai", "gpt-5")
	saveSelection(t, unusableDefaults["default without credential"])
	s := openSelectionSession(t, session.CreateSpec{CWD: cwd, ResumePath: path, Env: openAIEnv, Args: []string{"--model", "gpt-5.5"}})
	require.Equal(t, "openai", s.ctrl.Info().Provider)
	require.Equal(t, "gpt-5.5", s.ctrl.Info().Model)
}

func TestStoredUnknownProviderFailsWithoutDefaultCredential(t *testing.T) {
	for name, saved := range unusableDefaults {
		t.Run(name, func(t *testing.T) {
			selectionHome(t)
			cwd := t.TempDir()
			path := storeTranscript(t, cwd, "gone-provider", "gone-model")
			saveSelection(t, saved)
			_, _, err := NewSessionDeps(context.Background(), session.CreateSpec{CWD: cwd, ResumePath: path, Env: []string{}, Args: []string{"--no-ext", "--no-mcp"}}, "test")
			require.ErrorContains(t, err, `unknown provider "gone-provider"`)
			require.ErrorContains(t, err, "resume with --provider and --model")
		})
	}
}

func TestLaunchURLStaysWithSavedProviderAfterResume(t *testing.T) {
	selectionHome(t)
	cwd := t.TempDir()
	path := storeTranscript(t, cwd, "openai", "gpt-5")
	saveSelection(t, unusableDefaults["default without credential"])
	s := openSelectionSession(t, session.CreateSpec{CWD: cwd, ResumePath: path, Env: openAIEnv,
		Args: []string{"--base-url", "http://127.0.0.1:1"}})
	runtime := s.deps.AgentBuilder.(sessionAgentBuilder).a.runtime
	require.Empty(t, runtime.snapshotConfiguration().baseURL)
	require.NoError(t, s.ctrl.SetModel(s.ctx, "openai", "gpt-5.5"))
	require.Empty(t, runtime.snapshotConfiguration().baseURL)
}

func TestSessionFileIsCreatedWithFirstAgent(t *testing.T) {
	selectionHome(t)
	saveSelection(t, unusableDefaults["default without credential"])
	s := openSelectionSession(t, session.CreateSpec{})
	require.Empty(t, s.ctrl.Info().SessionPath)
	require.NoError(t, s.ctrl.SetModel(s.ctx, "ollama", "llama-local"))
	require.NotEmpty(t, s.ctrl.Info().SessionPath)
	require.Contains(t, s.sessionFile(t), "llama-local")
}

func TestMissingSessionPathIsCreatedWithFirstAgent(t *testing.T) {
	selectionHome(t)
	saveSelection(t, unusableDefaults["default without credential"])
	path := filepath.Join(t.TempDir(), "named.jsonl")
	s := openSelectionSession(t, session.CreateSpec{Args: []string{"--session", path}})
	require.NoError(t, s.ctrl.SetModel(s.ctx, "ollama", "llama-local"))
	require.Equal(t, path, s.ctrl.Info().SessionPath)
	require.FileExists(t, path)
}

func TestUnopenedTranscriptIsNotShadowed(t *testing.T) {
	selectionHome(t)
	cwd := t.TempDir()
	path := storeTranscript(t, cwd, "anthropic", "claude-sonnet-5-5")
	stored := readFile(t, path)
	saveSelection(t, unusableDefaults["default without credential"])
	s := openSelectionSession(t, session.CreateSpec{CWD: cwd, ResumePath: path})
	require.Equal(t, "anthropic", s.ctrl.Info().Provider)
	require.NoError(t, s.ctrl.SetModel(s.ctx, "ollama", "llama-local"))
	require.Empty(t, s.ctrl.Info().SessionPath)
	require.Len(t, s.notes(t, "[session] "), 1)
	require.Equal(t, stored, readFile(t, path))
	require.Equal(t, []string{path}, core.ListSessions(config.ZutHome(), cwd))
}

func TestUnusableTranscriptWaitsForItsOwnProvider(t *testing.T) {
	selectionHome(t)
	cwd := t.TempDir()
	path := storeTranscript(t, cwd, "openai", "gpt-5")
	saveSelection(t, unusableDefaults["default without credential"])
	s := openSelectionSession(t, session.CreateSpec{CWD: cwd, ResumePath: path})
	// A login then targets the stored provider, not the unusable default.
	require.Equal(t, "openai", s.ctrl.Info().Provider)
	require.Equal(t, "gpt-5", s.ctrl.Info().Model)
}

func TestLaunchKeyDoesNotFollowStoredProvider(t *testing.T) {
	selectionHome(t)
	cwd := t.TempDir()
	path := storeTranscript(t, cwd, "openai", "gpt-5")
	saveSelection(t, unusableDefaults["default without credential"])
	_, _, err := NewSessionDeps(context.Background(), session.CreateSpec{CWD: cwd, ResumePath: path, Env: []string{},
		Args: []string{"--api-key", "synthetic-anthropic", "--no-ext", "--no-mcp"}}, "test")
	require.ErrorContains(t, err, `session provider "openai"`)
}

func TestAutoFallbackFindsProviderThatAcceptsTheModel(t *testing.T) {
	selectionHome(t)
	r, err := Resolve(Args{Model: "acme/brand-new", Env: []string{"OPENROUTER_API_KEY=synthetic"}}, true)
	require.NoError(t, err)
	require.Equal(t, "openrouter", r.Provider)
	require.Equal(t, "acme/brand-new", r.Model)
}

func TestResidentChildInheritsUnlistedParentModel(t *testing.T) {
	selectionHome(t)
	args := Args{APIKey: "synthetic-test-key", CWD: t.TempDir()}
	runtime := newSubagentRuntime(subagentRuntimeConfig{
		Args: args, Root: t.TempDir(), RepoRoot: t.TempDir(),
		Provider: "anthropic", Model: "claude-nonexistent-9",
	})
	t.Cleanup(func() { _ = runtime.Close(context.Background()) })
	catalogue := core.Registry{"read": nil}
	// The spawn tool fills the parent's model in when none is requested.
	spec, err := runtime.buildResidentChildSpec(context.Background(), tools.ResidentSpawnRequest{Task: "review", Model: "claude-nonexistent-9"}, catalogue)
	require.NoError(t, err)
	_, err = runtime.buildResidentChildSpec(context.Background(), tools.ResidentSpawnRequest{Task: "review", Model: "claude-nonexistent-8"}, catalogue)
	require.ErrorContains(t, err, "claude-nonexistent-8")

	// A restarted child reads the same decision from its journal.
	stored, err := json.Marshal(spec)
	require.NoError(t, err)
	var loaded subagents.ResidentChildSpec
	require.NoError(t, json.Unmarshal(stored, &loaded))
	r, err := Resolve(residentChildArgs(args, "anthropic", loaded), true)
	require.NoError(t, err)
	require.Equal(t, "claude-nonexistent-9", r.Model)

	// Journals written before this was recorded stay strict.
	var old subagents.ResidentChildSpec
	require.NoError(t, json.Unmarshal([]byte(`{"provider":"anthropic","model":"claude-nonexistent-9"}`), &old))
	_, err = Resolve(residentChildArgs(args, "anthropic", old), true)
	require.ErrorContains(t, err, "claude-nonexistent-9")
}

func TestToolRefreshUsesCurrentSelection(t *testing.T) {
	selectionHome(t)
	require.NoError(t, AuthStoreFor().SetAPIKey("openai", "synthetic-openai"))
	require.NoError(t, AuthStoreFor().SetAPIKey("deepseek", "synthetic-deepseek"))
	s := openSelectionSession(t, session.CreateSpec{Args: []string{"--provider", "openai", "--model", "gpt-5"}})
	require.NoError(t, s.ctrl.SetModel(s.ctx, "deepseek", "deepseek-v4-pro"))
	require.NoError(t, AuthStoreFor().ClearAPIKey("openai"))
	require.NoError(t, sessionToolRefresher{s.deps.AgentBuilder.(sessionAgentBuilder).a}.RefreshTools())
}

func TestLaunchKeyAndURLStayWithTheirProvider(t *testing.T) {
	selectionHome(t)
	writeCatalogFile(t, UserModelsPath(), `{"providers":{"lab":{"baseUrl":"http://127.0.0.1:2/v1","models":[{"id":"lab-model"}]}}}`)
	require.NoError(t, AuthStoreFor().SetAPIKey("lab", "synthetic-lab"))
	s := openSelectionSession(t, session.CreateSpec{Args: openAIArgs("gpt-5")})
	a := s.deps.AgentBuilder.(sessionAgentBuilder).a
	require.NoError(t, s.ctrl.SetModel(s.ctx, "lab", "lab-model"))
	require.NoError(t, sessionToolRefresher{a}.RefreshTools())
	require.Equal(t, "http://127.0.0.1:2/v1", a.runtime.snapshotConfiguration().baseURL)
	creds, err := AuthStoreFor().Load()
	require.NoError(t, err)
	require.Equal(t, "synthetic-lab", creds.AdditionalAPIKeyCreds["lab"].APIKey)
}

func contextRequirement(min int, preferred ...string) ZutfileManifest {
	var m ZutfileManifest
	m.Model.MinContext = min
	m.Model.Preferred = preferred
	return m
}

func TestZutfileKeepsChosenModel(t *testing.T) {
	t.Run("unlisted saved model", func(t *testing.T) {
		selectionHome(t)
		saveSelection(t, config.Config{Provider: "anthropic", Model: "claude-nonexistent-9"})
		args := Args{}
		require.NoError(t, applyZutfileModelRequirements(&args, contextRequirement(100000, "gpt-5")))
		require.Empty(t, args.Provider)
		require.Empty(t, args.Model)
	})
	t.Run("incompatible saved model", func(t *testing.T) {
		selectionHome(t)
		saveSelection(t, config.Config{Provider: "openai", Model: "gpt-5"})
		args := Args{}
		require.ErrorContains(t, applyZutfileModelRequirements(&args, contextRequirement(500000)), "gpt-5")
		require.Empty(t, args.Model)
	})
	t.Run("active profile", func(t *testing.T) {
		selectionHome(t)
		saveSelection(t, config.Config{Provider: "anthropic", Model: "claude-sonnet-5-5", ActiveModelProfile: 1,
			QuickModelShortcuts: []config.QuickModelShortcut{{Provider: "openai", Model: "gpt-5"}}})
		args := Args{}
		require.ErrorContains(t, applyZutfileModelRequirements(&args, contextRequirement(500000)), "gpt-5")
	})
}

func TestZutfilePicksStayWithRequestedProvider(t *testing.T) {
	for name, tc := range map[string]struct {
		saved config.Config
		args  Args
	}{
		"flag":  {args: Args{Provider: "openai"}},
		"saved": {saved: config.Config{Provider: "openai"}},
	} {
		t.Run(name, func(t *testing.T) {
			selectionHome(t)
			saveSelection(t, tc.saved)
			args := tc.args
			require.NoError(t, applyZutfileModelRequirements(&args, contextRequirement(100000, "claude-sonnet-5-5")))
			require.Equal(t, "openai", args.Provider)
			m, err := provider.FindModel("openai", args.Model)
			require.NoError(t, err)
			require.GreaterOrEqual(t, m.ContextWindow, 100000)
		})
	}
}

func TestBuiltinOverrideStrictness(t *testing.T) {
	for _, tc := range []struct {
		name, override string
		ownEndpoint    bool
	}{
		{"api only", `{"api":"openai"}`, false},
		{"models only", `{"models":[{"id":"mine"}]}`, false},
		{"model base url", `{"models":[{"id":"mine","baseUrl":"http://127.0.0.1:1/v1"}]}`, false},
		{"provider base url", `{"baseUrl":"http://127.0.0.1:1/v1"}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			selectionHome(t)
			writeCatalogFile(t, UserModelsPath(), `{"providers":{"openai":`+tc.override+`}}`)
			LoadUserModels()
			args := Args{Provider: "openai", Model: "gpt-nonexistent-9", APIKey: "synthetic"}
			r, err := Resolve(args, true)
			require.NoError(t, err)
			require.Equal(t, tc.ownEndpoint, r.ModelNotice == "")
			args.strictModel = true
			_, err = Resolve(args, true)
			if tc.ownEndpoint {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "gpt-nonexistent-9")
			}
		})
	}
}
