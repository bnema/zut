package agent

import (
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/bnema/zut/packages/agent/config"
	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/stretchr/testify/require"
)

// authServer is a provider endpoint that rejects every request, so that
// nothing is retried. It reports the Authorization header of each one.
func authServer(t *testing.T) (string, <-chan string) {
	t.Helper()
	seen := make(chan string, 64)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- r.Header.Get("Authorization")
		http.Error(w, "rejected by test server", http.StatusBadRequest)
	}))
	t.Cleanup(server.Close)
	return server.URL, seen
}

// received returns the headers sent since the previous call.
func received(seen <-chan string) []string {
	var out []string
	for {
		select {
		case header := <-seen:
			out = append(out, header)
		default:
			return out
		}
	}
}

// openLogoutSession opens a headless session, which sends no side requests, on
// openai with a stored key.
func openLogoutSession(t *testing.T, url string, env []string, args ...string) selectionSession {
	t.Helper()
	noCredentialEnv(t)
	require.NoError(t, AuthStoreFor().SetAPIKey("openai", "old-key"))
	saveSelection(t, config.Config{Provider: "openai", Model: "gpt-5"})
	return openSelectionSession(t, session.CreateSpec{Headless: true, Env: env, Args: append([]string{"--base-url", url}, args...)})
}

// turnEnd waits for the running turn to end and the session to be idle.
func (s selectionSession) turnEnd(t *testing.T) error {
	t.Helper()
	var end *core.EvTurnEnd
	for end == nil || s.ctrl.Info().Run != session.RunStateIdle {
		select {
		case ev := <-s.events:
			if e, ok := ev.Agent.(core.EvTurnEnd); ok {
				end = &e
			}
		case <-s.ctx.Done():
			t.Fatal("no turn end")
		}
	}
	return end.Err
}

func (s selectionSession) prompt(t *testing.T, text string) error {
	t.Helper()
	require.NoError(t, s.ctrl.Submit(s.ctx, session.Input{Text: text, Origin: session.InputOriginUser}))
	return s.turnEnd(t)
}

func TestLogoutStopsUsingTheKeyUntilLogin(t *testing.T) {
	url, seen := authServer(t)
	s := openLogoutSession(t, url, nil)
	require.Error(t, s.prompt(t, "before logout"))
	require.Equal(t, []string{"Bearer old-key"}, received(seen))
	path, info, saved := s.deps.SessionStore.CurrentSessionPath(), s.ctrl.Info(), configBytes(t)

	require.NoError(t, AuthStoreFor().Clear("openai"))
	err := s.ctrl.ReloadCredentials(s.ctx)
	require.ErrorIs(t, err, provider.ErrNoCredential)
	const want = "no credential for openai; set OPENAI_API_KEY, pass --api-key, or run `zut` and /login"
	require.EqualError(t, err, want)

	require.ErrorContains(t, s.prompt(t, "after logout"), want)
	require.Empty(t, received(seen))
	require.Equal(t, info.Provider, s.ctrl.Info().Provider)
	require.Equal(t, info.Model, s.ctrl.Info().Model)
	require.Equal(t, path, s.deps.SessionStore.CurrentSessionPath())
	require.Contains(t, s.sessionFile(t), "before logout")
	require.Contains(t, s.sessionFile(t), "after logout")
	require.Equal(t, saved, configBytes(t))

	require.NoError(t, AuthStoreFor().SetAPIKey("openai", "new-key"))
	require.NoError(t, s.ctrl.ReloadCredentials(s.ctx))
	require.Error(t, s.prompt(t, "after login"))
	require.Equal(t, []string{"Bearer new-key"}, received(seen))
	// The machine state block only exists on Linux, so it is not counted.
	messages := slices.DeleteFunc(s.deps.AgentBuilder.(sessionAgentBuilder).a.liveAgent().Messages(), func(m provider.Message) bool {
		text, ok := m.Content[0].(provider.TextBlock)
		return ok && core.IsInternalContextMessage(m) && strings.HasPrefix(text.Text, "[System state]")
	})
	require.Len(t, messages, 4, "time context and three prompts")
}

func TestLogoutKeepsAKeyStillAvailable(t *testing.T) {
	for _, tc := range []struct {
		name, key string
		env, args []string
	}{
		{name: "env", key: "env-key", env: []string{"OPENAI_API_KEY=env-key"}},
		{name: "--api-key", key: "flag-key", args: []string{"--api-key", "flag-key"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			url, seen := authServer(t)
			s := openLogoutSession(t, url, tc.env, tc.args...)
			require.NoError(t, AuthStoreFor().Clear("openai"))
			require.NoError(t, s.ctrl.ReloadCredentials(s.ctx))
			require.Error(t, s.prompt(t, "hi"))
			require.Equal(t, []string{"Bearer " + tc.key}, received(seen))
		})
	}
}

func TestReloadWithFailingKeyCommandKeepsTheClient(t *testing.T) {
	url, seen := authServer(t)
	s := openLogoutSession(t, url, nil)
	require.NoError(t, os.WriteFile(config.AuthPath(), []byte(`{"openai":{"api_key_command":{"program":"zut-test-no-such-program"}}}`), 0o600))
	err := s.ctrl.ReloadCredentials(s.ctx)
	require.ErrorContains(t, err, "resolve api key for openai")
	require.NotErrorIs(t, err, provider.ErrNoCredential)
	require.Error(t, s.prompt(t, "hi"))
	require.Equal(t, []string{"Bearer old-key"}, received(seen))
}

// The agent of a launch without a key is built after the login, for the
// provider that login added.
func TestFirstLoginWithoutAnyKeyKeepsTheNewClient(t *testing.T) {
	url, seen := authServer(t)
	noCredentialEnv(t)
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("ANTHROPIC_OAUTH_TOKEN", "")
	saveSelection(t, config.Config{})
	model := defaultModelForProvider("deepseek")
	loadTestModelsJSON(t, `{"providers":{"deepseek":{"models":[{"id":"`+model+`","baseUrl":"`+url+`"}]}}}`)
	s := openSelectionSession(t, session.CreateSpec{Headless: true})

	require.NoError(t, AuthStoreFor().SetAPIKey("deepseek", "new-key"))
	// The reload reports the default it still names; the prompt then picks the
	// provider that has a key.
	require.ErrorContains(t, s.ctrl.ReloadCredentials(s.ctx), "no credential for anthropic")
	require.Error(t, s.prompt(t, "hi"))
	require.Equal(t, []string{"Bearer new-key"}, received(seen))
}
