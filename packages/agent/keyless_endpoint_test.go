package agent

import (
	"context"
	"testing"

	"github.com/bnema/zut/packages/agent/config"
	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/provider"
	"github.com/stretchr/testify/require"
)

// noCredentialEnv isolates the homes and clears every variable that could
// supply a key to the providers used here.
func noCredentialEnv(t *testing.T) {
	t.Helper()
	selectionHome(t)
	for _, name := range []string{
		"DEEPSEEK_API_KEY", "OPENROUTER_API_KEY", "GROQ_API_KEY", "HF_TOKEN", "HUGGINGFACE_API_KEY",
		"COPILOT_GITHUB_TOKEN", "GITHUB_COPILOT_TOKEN", "GITHUB_COPILOT_API_KEY",
		"AWS_ACCESS_KEY_ID", "AWS_PROFILE", "AWS_BEARER_TOKEN_BEDROCK", "AMAZON_BEDROCK_API_KEY",
		"OPENAI_API_KEY", "OLLAMA_API_KEY", "LAB_API_KEY",
	} {
		t.Setenv(name, "")
	}
}

func catalogModelWithURL(t *testing.T, providerName string) string {
	t.Helper()
	for _, m := range provider.ModelsForProvider(providerName) {
		if m.BaseURL != "" {
			return m.ID
		}
	}
	t.Fatalf("no %s model with a base URL", providerName)
	return ""
}

func TestHostedProviderNeedsKey(t *testing.T) {
	for _, tc := range []struct{ provider, variable string }{
		{"deepseek", "DEEPSEEK_API_KEY"},
		{"openrouter", "OPENROUTER_API_KEY"},
		{"groq", "GROQ_API_KEY"},
		{"huggingface", "HF_TOKEN"},
		{"github-copilot", "COPILOT_GITHUB_TOKEN"},
		{"amazon-bedrock", "AWS_PROFILE, AWS_ACCESS_KEY_ID or AWS_BEARER_TOKEN_BEDROCK"},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			noCredentialEnv(t)
			args := Args{Provider: tc.provider, Model: catalogModelWithURL(t, tc.provider)}

			r, err := Resolve(args, false)
			require.NoError(t, err)
			require.False(t, r.HasCredential())
			require.Empty(t, r.Credential)

			_, err = Resolve(args, true)
			require.ErrorContains(t, err, "no credential for "+tc.provider+"; set "+tc.variable+", pass --api-key, or run `zut` and /login")

			args.APIKey = selectionKey
			r, err = Resolve(args, true)
			require.NoError(t, err)
			require.Equal(t, selectionKey, r.Credential)
		})
	}
}

func TestOwnEndpointNeedsNoKey(t *testing.T) {
	const own = "http://127.0.0.1:9/v1"
	groq := "llama-3.3-70b-versatile"
	for _, tc := range []struct {
		name, models string
		args         Args
		keyless      bool
		credential   string
	}{
		{
			name:   "context window override",
			models: `{"providers":{"groq":{"models":[{"id":"` + groq + `","contextWindow":1000}]}}}`,
			args:   Args{Provider: "groq", Model: groq},
		},
		{
			name:    "model base url",
			models:  `{"providers":{"groq":{"models":[{"id":"` + groq + `","baseUrl":"` + own + `"}]}}}`,
			args:    Args{Provider: "groq", Model: groq},
			keyless: true, credential: "ollama",
		},
		{
			name:    "provider base url on a listed model",
			models:  `{"providers":{"groq":{"baseUrl":"` + own + `","models":[{"id":"` + groq + `"}]}}}`,
			args:    Args{Provider: "groq", Model: groq},
			keyless: true, credential: "ollama",
		},
		{
			name:    "provider base url on an unlisted model",
			models:  `{"providers":{"groq":{"baseUrl":"` + own + `"}}}`,
			args:    Args{Provider: "groq", Model: "my-model"},
			keyless: true, credential: "ollama",
		},
		{
			name:   "provider base url does not move a catalog model",
			models: `{"providers":{"groq":{"baseUrl":"` + own + `"}}}`,
			args:   Args{Provider: "groq", Model: groq},
		},
		{
			name:    "--base-url",
			args:    Args{Provider: "groq", Model: groq, BaseURL: own},
			keyless: true, credential: "ollama",
		},
		{
			name: "--base-url without a catalog url",
			args: Args{Provider: "openai", Model: "gpt-5", BaseURL: own},
		},
		{
			name:    "ollama",
			args:    Args{Provider: "ollama", Model: "local"},
			keyless: true, credential: "ollama",
		},
		{
			name:    "custom provider",
			models:  `{"providers":{"lab":{"baseUrl":"` + own + `","models":[{"id":"m"}]}}}`,
			args:    Args{Provider: "lab", Model: "m"},
			keyless: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			noCredentialEnv(t)
			if tc.models != "" {
				require.NoError(t, config.Save(config.Config{}))
				loadTestModelsJSON(t, tc.models)
			}
			r, err := Resolve(tc.args, false)
			require.NoError(t, err)
			require.Equal(t, tc.keyless, r.HasCredential())
			require.Equal(t, tc.credential, r.Credential)
			_, err = Resolve(tc.args, true)
			require.Equal(t, tc.keyless, err == nil, "err: %v", err)
		})
	}
}

func TestSessionModelSwitchReportsMissingKey(t *testing.T) {
	noCredentialEnv(t)
	before := saveSelection(t, config.Config{Provider: "openai", Model: "gpt-5"})
	s := openSelectionSession(t, session.CreateSpec{Args: openAIArgs("gpt-5")})

	s.requireRefused(t, "set GROQ_API_KEY", func() error { return s.ctrl.SetModel(s.ctx, "groq", "llama-3.3-70b-versatile") })
	require.Equal(t, before, configBytes(t))
}

func TestResumeOnKeylessHostedProviderReportsMissingKey(t *testing.T) {
	noCredentialEnv(t)
	cwd := t.TempDir()
	path := storeTranscript(t, cwd, "groq", "llama-3.3-70b-versatile")

	before := saveSelection(t, config.Config{Provider: "openai", Model: "gpt-5"})
	spec := session.CreateSpec{
		CWD: cwd, ResumePath: path, Env: []string{"OPENAI_API_KEY=synthetic-openai"},
		Args: []string{"--no-ext", "--no-mcp", "--no-lsp", "--no-context-files"},
	}
	_, _, err := NewSessionDeps(context.Background(), spec, "test")
	require.ErrorContains(t, err, "set GROQ_API_KEY")
	require.Equal(t, before, configBytes(t))
}
