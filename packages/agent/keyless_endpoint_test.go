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
		"OPENAI_API_KEY", "OLLAMA_API_KEY", "LAB_API_KEY", "OPENCODE_API_KEY",
		"LLAMA_BASE_URL", "LLAMA_API_KEY", "LLAMA.CPP_API_KEY",
		"GOOGLE_CLOUD_API_KEY", "GOOGLE_APPLICATION_CREDENTIALS", "GOOGLE_VERTEX_API_KEY", "OPENAI_CODEX_API_KEY",
		// Where the gcloud default credentials file is looked up on Windows.
		"APPDATA",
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

func TestIsOfficialURL(t *testing.T) {
	for _, tc := range []struct{ provider, url string }{
		{"azure-openai-responses", "https://mine.openai.azure.com/openai/v1"},
		{"amazon-bedrock", "https://bedrock-runtime-fips.us-gov-west-1.amazonaws.com"},
		{"amazon-bedrock", "https://bedrock-runtime.cn-north-1.amazonaws.com.cn"},
		{"amazon-bedrock", "https://bedrock-runtime-fips.cn-north-1.amazonaws.com.cn"},
	} {
		require.True(t, isOfficialURL(tc.provider, tc.url), tc.url)
	}
	require.False(t, isOfficialURL("azure-openai-responses", "https://openai.azure.com.example.test"))
	require.False(t, isOfficialURL("amazon-bedrock", "https://s3.us-east-1.amazonaws.com"))
	require.True(t, isOfficialURL("anthropic", "https://api.anthropic.com/v1"))
	require.True(t, isOfficialURL("openai", "https://api.openai.com:443"))
	for _, url := range []string{"", "://bad", "api.groq.com", "http://localhost:9", "https://api.groq.com.example.test"} {
		require.False(t, isOfficialURL("groq", url), url)
	}
}

// A sub-agent receives its parent's resolved URL as --base-url.
func TestOfficialURLNeedsKey(t *testing.T) {
	for _, tc := range []struct{ name, provider, model, url string }{
		{"groq", "groq", "llama-3.3-70b-versatile", "https://api.groq.com/openai/v1"},
		{"trailing slash", "groq", "llama-3.3-70b-versatile", "https://api.groq.com/openai/v1/"},
		{"opencode sibling", "opencode", "", "https://opencode.ai/zen"},
		{"opencode sibling v1", "opencode", "", "https://opencode.ai/zen/v1/"},
		{"opencode-go", "opencode-go", "", provider.OpenCodeGoDefaultBaseURL},
		{"copilot account host", "github-copilot", "", "https://api.business.githubcopilot.com"},
		{"mistral other path", "mistral", "", "https://api.mistral.ai/v1"},
		{"deepseek other path", "deepseek", "", "https://api.deepseek.com/v1"},
		{"host case", "groq", "llama-3.3-70b-versatile", "https://API.Groq.com/openai/v1"},
		{"bedrock other region", "amazon-bedrock", "", "https://bedrock-runtime.ap-south-1.amazonaws.com"},
	} {
		model := func(t *testing.T) string {
			if tc.model != "" {
				return tc.model
			}
			if tc.provider == "opencode-go" {
				return defaultModelForProvider(tc.provider)
			}
			return catalogModelWithURL(t, tc.provider)
		}
		t.Run(tc.name+"/--base-url", func(t *testing.T) {
			noCredentialEnv(t)
			args := Args{Provider: tc.provider, Model: model(t), BaseURL: tc.url}
			r, err := Resolve(args, false)
			require.NoError(t, err)
			require.False(t, r.HasCredential())
			require.Empty(t, r.Credential)
			_, err = Resolve(args, true)
			require.ErrorContains(t, err, "no credential for "+tc.provider)

			args.APIKey = selectionKey
			r, err = Resolve(args, true)
			require.NoError(t, err)
			require.Equal(t, selectionKey, r.Credential)
		})
		t.Run(tc.name+"/models.json", func(t *testing.T) {
			noCredentialEnv(t)
			require.NoError(t, config.Save(config.Config{}))
			id := model(t)
			loadTestModelsJSON(t, `{"providers":{"`+tc.provider+`":{"models":[{"id":"`+id+`","baseUrl":"`+tc.url+`"}]}}}`)
			_, err := Resolve(Args{Provider: tc.provider, Model: id}, true)
			require.ErrorContains(t, err, "no credential for "+tc.provider)
		})
	}
}

func TestLlamaCPPCredential(t *testing.T) {
	t.Run("session env", func(t *testing.T) {
		noCredentialEnv(t)
		r, err := Resolve(Args{Provider: "llama.cpp", Model: "local", Env: []string{"LLAMA_BASE_URL=http://127.0.0.1:9"}}, true)
		require.NoError(t, err)
		require.Equal(t, "local", r.Credential)
		require.Equal(t, "http://127.0.0.1:9/v1", r.BaseURL)
	})
	t.Run("unconfigured", func(t *testing.T) {
		noCredentialEnv(t)
		args := Args{Provider: "llama.cpp", Model: "local"}
		r, err := Resolve(args, false)
		require.NoError(t, err)
		require.False(t, r.HasCredential())
		_, err = Resolve(args, true)
		require.ErrorContains(t, err, "no credential for llama.cpp; set LLAMA_BASE_URL, or run `zut` and /login")
		// The session still opens, to /login.
		s := openSelectionSession(t, session.CreateSpec{Args: []string{"--provider", "llama.cpp", "--model", "local"}})
		require.Equal(t, "llama.cpp", s.ctrl.Info().Provider)
	})
}

func TestCredentialHint(t *testing.T) {
	for _, tc := range []struct{ provider, model, want string }{
		{"google-vertex", "", "set GOOGLE_CLOUD_API_KEY or GOOGLE_APPLICATION_CREDENTIALS, or run `zut` and /login"},
		{"openai-codex", "", "no credential for openai-codex; run `zut` and /login"},
		{"llama.cpp", "local", "set LLAMA_BASE_URL, or run `zut` and /login"},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			noCredentialEnv(t)
			_, err := Resolve(Args{Provider: tc.provider, Model: tc.model}, true)
			require.ErrorContains(t, err, tc.want)
			require.NotContains(t, err.Error(), "--api-key")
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
