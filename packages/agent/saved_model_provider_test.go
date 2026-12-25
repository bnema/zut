package agent

import (
	"context"
	"testing"

	"github.com/bnema/zut/packages/agent/config"
	"github.com/bnema/zut/packages/agent/daemon"
	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/stretchr/testify/require"
)

func TestSavedModelBelongsToItsProvider(t *testing.T) {
	claude := config.Config{Provider: "anthropic", Model: "claude-opus-5-6"}
	for name, tc := range map[string]struct {
		saved       config.Config
		args        Args
		model, fail string
	}{
		"another provider":           {saved: claude, args: Args{Provider: "openai"}, model: "gpt-5"},
		"another provider lists it":  {saved: config.Config{Provider: "openai", Model: "gpt-5.5"}, args: Args{Provider: "openai-codex"}, model: "gpt-5.5"},
		"same provider":              {saved: claude, args: Args{Provider: "anthropic"}, model: "claude-opus-5-6"},
		"no flag":                    {saved: claude, model: "claude-opus-5-6"},
		"explicit model":             {saved: claude, args: Args{Provider: "openai", Model: "claude-opus-5-6"}, model: "claude-opus-5-6"},
		"no saved provider":          {saved: config.Config{Model: "my-model"}, args: Args{Provider: "openai"}, model: "my-model"},
		"no saved model":             {saved: config.Config{Provider: "anthropic"}, args: Args{Provider: "openai"}, model: "gpt-5"},
		"active profile is saved":    {saved: config.Config{Provider: "openai", Model: "gpt-5", ActiveModelProfile: 1, QuickModelShortcuts: []config.QuickModelShortcut{{Provider: "anthropic", Model: "claude-opus-5-6"}}}, args: Args{Provider: "openai"}, model: "gpt-5"},
		"ollama has no default":      {saved: claude, args: Args{Provider: "ollama"}, fail: "--model"},
		"llama.cpp has no default":   {saved: claude, args: Args{Provider: provider.LlamaCPPProviderID}, fail: "--model"},
		"custom without known model": {saved: claude, args: Args{Provider: "mylab"}, fail: "--model"},
	} {
		t.Run(name, func(t *testing.T) {
			selectionHome(t)
			writeCatalogFile(t, UserModelsPath(), `{"providers":{"mylab":{"baseUrl":"http://127.0.0.1:1/v1","api":"openai"}}}`)
			LoadUserModels()
			before := saveSelection(t, tc.saved)
			args := tc.args
			args.APIKey = selectionKey

			r, err := Resolve(args, false)
			require.Equal(t, before, configBytes(t))
			if tc.fail != "" {
				require.ErrorContains(t, err, tc.fail)
				require.ErrorContains(t, err, tc.args.Provider)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.model, r.Model)
		})
	}
}

func TestZutfileIgnoresModelSavedForAnotherProvider(t *testing.T) {
	selectionHome(t)
	saveSelection(t, config.Config{Provider: "anthropic", Model: "claude-opus-5-6"})
	args := Args{Provider: "openai"}
	// The catalog refresh is not scoped to it either.
	_, scoped := zutfileCatalogSelection(args, contextRequirement(100000, "gpt-5"), nil)
	require.Equal(t, "gpt-5", scoped)
	require.NoError(t, applyZutfileModelRequirements(&args, contextRequirement(100000, "claude-sonnet-5-5")))
	require.Equal(t, "openai", args.Provider)
	_, err := provider.FindModel("openai", args.Model)
	require.NoError(t, err)
}

func TestResumeKeepsStoredModelWithItsProvider(t *testing.T) {
	for name, tc := range map[string]struct{ stored, storedModel, current, currentModel, want string }{
		"not listed": {"anthropic", "claude-opus-5-6", "openai", "gpt-5", "gpt-5"},
		"listed":     {"openai", "gpt-5.5", "openai-codex", "gpt-5.4", "gpt-5.5"},
		"same":       {"openai", "my-model", "openai", "gpt-5", "my-model"},
	} {
		t.Run(name, func(t *testing.T) {
			path := syntheticSession(t, tc.stored, tc.storedModel, provider.Usage{})
			old := core.NewAgent(nil, tc.currentModel, "", nil)
			candidate, err := prepareSessionResumeWithOptions(path, old, tc.current, tc.currentModel, true, false, false, func(p, m string) (*core.Agent, string, string, error) {
				return core.NewAgent(nil, m, "", nil), p, m, nil
			})
			require.NoError(t, err)
			defer candidate.session.Close()
			require.Equal(t, tc.current, candidate.provider)
			require.Equal(t, tc.want, candidate.model)
		})
	}
}

// A launch without credentials tells the daemon when its file appears.
func TestSessionFactorySignalsLateTranscript(t *testing.T) {
	home := sessionAssemblyEnv(t)
	t.Setenv("OPENAI_API_KEY", "")
	server := sessionAssemblyProvider(t)
	f := newSessionFactory("test", home, nil, nil)
	h, err := f.Create(factoryTestCtx(t), session.CreateSpec{CWD: t.TempDir(), Env: []string{}, Args: sessionAssemblyKeylessArgs(server)})
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, h.Close(context.Background(), "test"))
		f.wait()
		f.closePool()
	})
	source, ok := h.(daemon.LateTranscriptSource)
	require.True(t, ok)
	require.Empty(t, source.TranscriptPath())
	select {
	case <-source.TranscriptOpened():
		t.Fatal("signalled without a transcript")
	default:
	}

	require.NoError(t, AuthStoreFor().SetAPIKey("openai", "test-key"))
	require.NoError(t, h.ReloadCredentials(factoryTestCtx(t)))
	select {
	case <-source.TranscriptOpened():
	default:
		t.Fatal("no signal for the new transcript")
	}
	require.FileExists(t, source.TranscriptPath())
}

// Resuming on the transcript's own provider takes its model, even when that
// provider has no default.
func TestLaunchTakesStoredModelOfTheRequestedProvider(t *testing.T) {
	selectionHome(t)
	saveSelection(t, config.Config{Provider: "anthropic", Model: "claude-opus-5-6"})
	path := syntheticSession(t, "ollama", "llama3:8b", provider.Usage{})
	a := &sessionAssembly{args: Args{Provider: "ollama", Session: path, CWD: t.TempDir(), Env: []string{}, NoExt: true, NoMCP: true}}

	r, err := a.resolveLaunch(t.Context(), session.CreateSpec{})
	require.NoError(t, err)
	require.Equal(t, "llama3:8b", r.Model)
}
