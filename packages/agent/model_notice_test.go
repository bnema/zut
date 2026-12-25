package agent

import (
	"context"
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

// selectionSession is a daemon session driven through its controller.
type selectionSession struct {
	ctx    context.Context
	deps   session.Deps
	ctrl   *session.Controller
	events <-chan session.Event
	close  func()
}

func openSelectionSession(t *testing.T, spec session.CreateSpec) selectionSession {
	t.Helper()
	if spec.CWD == "" {
		spec.CWD = t.TempDir()
	}
	if spec.Env == nil {
		spec.Env = []string{}
	}
	spec.Args = append(spec.Args, "--no-ext", "--no-mcp", "--no-lsp", "--no-context-files")
	deps, cleanup, err := NewSessionDeps(context.Background(), spec, "test")
	require.NoError(t, err)
	profiles := &modelProfileStore{}
	require.NoError(t, profiles.Reload())
	deps.Profiles = profiles
	ctx := factoryTestCtx(t)
	ctrl := session.NewController(ctx, deps)
	closed := false
	s := selectionSession{ctx: ctx, deps: deps, ctrl: ctrl}
	s.close = func() {
		if !closed {
			closed = true
			require.NoError(t, ctrl.Close(context.Background(), "user_exit"))
			cleanup()
		}
	}
	t.Cleanup(s.close)
	s.events, err = ctrl.Subscribe(ctx, 0)
	require.NoError(t, err)
	confirmer, asker := ctrl.HookBindings()
	require.NoError(t, BindSessionHooks(deps, ctrl.ExtensionHooks(), confirmer, asker))
	_, err = ctrl.Snapshot(ctx) // Initialize the controller's lazy agent.
	require.NoError(t, err)
	return s
}

// modelNotes returns the model notes published since the previous call.
func (s selectionSession) modelNotes(t *testing.T) []string {
	t.Helper()
	return s.notes(t, "[model] ")
}

// notes returns the warnings with prefix published since the previous call.
func (s selectionSession) notes(t *testing.T, prefix string) []string {
	t.Helper()
	s.ctrl.ExtensionHooks().Notify("sentinel", "info", "end")
	var out []string
	for {
		select {
		case ev := <-s.events:
			note, ok := ev.Data.(session.NoteEvent)
			switch {
			case !ok:
			case note.Note.Text == "[sentinel] end":
				return out
			case strings.HasPrefix(note.Note.Text, prefix):
				require.Equal(t, "warning", note.Note.Level)
				out = append(out, note.Note.Text)
			}
		case <-s.ctx.Done():
			t.Fatal("no sentinel note")
		}
	}
}

func (s selectionSession) sessionFile(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(s.deps.SessionStore.CurrentSessionPath())
	require.NoError(t, err)
	return string(b)
}

// requireRefused runs a selection that must fail and change nothing.
func (s selectionSession) requireRefused(t *testing.T, want string, call func() error) {
	t.Helper()
	info, file, saved := s.ctrl.Info(), s.sessionFile(t), configBytes(t)
	live := s.deps.AgentBuilder.(sessionAgentBuilder).a.liveAgent()
	require.ErrorContains(t, call(), want)
	after := s.ctrl.Info()
	require.Equal(t, info.Provider, after.Provider)
	require.Equal(t, info.Model, after.Model)
	require.Equal(t, info.ActiveProfile, after.ActiveProfile)
	require.Same(t, live, s.deps.AgentBuilder.(sessionAgentBuilder).a.liveAgent())
	require.Equal(t, file, s.sessionFile(t))
	require.Equal(t, saved, configBytes(t))
}

func openAIArgs(model string) []string {
	return []string{"--provider", "openai", "--model", model, "--base-url", "http://127.0.0.1:1", "--api-key", "test-key"}
}

func TestSessionRefusesUnlistedModelSelection(t *testing.T) {
	selectionHome(t)
	saveSelection(t, config.Config{Provider: "openai", Model: "gpt-5", QuickModelShortcuts: []config.QuickModelShortcut{{Provider: "openai", Model: "gpt-nonexistent-9"}}})
	s := openSelectionSession(t, session.CreateSpec{Args: openAIArgs("gpt-5")})
	const want = `model "gpt-nonexistent-9" is not in zut's list for provider "openai"`

	s.requireRefused(t, want, func() error { return s.ctrl.SetModel(s.ctx, "openai", "gpt-nonexistent-9") })
	s.requireRefused(t, want, func() error { return s.ctrl.ApplyProfile(s.ctx, 1) })
	builder := s.deps.AgentBuilder.(sessionAgentBuilder)
	_, _, _, err := builder.BuildAgentForRescue("openai", "gpt-nonexistent-9")
	require.ErrorContains(t, err, want)
}

func TestSessionReloadsCredentialsOnUnlistedModel(t *testing.T) {
	selectionHome(t)
	s := openSelectionSession(t, session.CreateSpec{Args: openAIArgs("gpt-nonexistent-9")})
	require.NoError(t, s.ctrl.ReloadCredentials(s.ctx))
	require.Equal(t, "gpt-nonexistent-9", s.ctrl.Info().Model)
}

func TestSessionModelNoticeIsSentOnce(t *testing.T) {
	selectionHome(t)
	s := openSelectionSession(t, session.CreateSpec{Args: openAIArgs("gpt-nonexistent-9")})
	notes := s.modelNotes(t)
	require.Len(t, notes, 1)
	require.Contains(t, notes[0], "gpt-nonexistent-9")

	require.NoError(t, s.ctrl.ReloadCredentials(s.ctx))
	require.NoError(t, sessionToolRefresher{s.deps.AgentBuilder.(sessionAgentBuilder).a}.RefreshTools())
	require.NoError(t, s.ctrl.ChangeCWD(s.ctx, t.TempDir()))
	require.Empty(t, s.modelNotes(t))
}

func TestResumedSessionNoticeFollowsActiveModel(t *testing.T) {
	for _, tc := range []struct{ name, saved, resumed string }{
		{"resumed model is unlisted", "gpt-5", "gpt-nonexistent-9"},
		{"only the discarded model is unlisted", "gpt-nonexistent-9", "gpt-5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			selectionHome(t)
			cwd := t.TempDir()
			first := openSelectionSession(t, session.CreateSpec{CWD: cwd, Args: openAIArgs(tc.resumed)})
			path := first.deps.SessionStore.CurrentSessionPath()
			store := first.deps.SessionStore.(sessionFileStore)
			require.NoError(t, store.write(func(sess *core.Session) error {
				return sess.AppendMessage(provider.Message{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "hi"}}})
			}))
			first.close()

			saveSelection(t, config.Config{Provider: "openai", Model: tc.saved})
			s := openSelectionSession(t, session.CreateSpec{CWD: cwd, ResumePath: path, Args: []string{"--base-url", "http://127.0.0.1:1", "--api-key", "test-key"}})
			require.Equal(t, tc.resumed, s.ctrl.Info().Model)
			notes := s.modelNotes(t)
			require.Equal(t, tc.resumed == "gpt-nonexistent-9", len(notes) == 1, "notes: %q", notes)
			require.False(t, slices.ContainsFunc(notes, func(n string) bool { return strings.Contains(n, `"gpt-5"`) }))
		})
	}
}

func TestLoadedSessionNoticeFollowsItsModel(t *testing.T) {
	selectionHome(t)
	cwd := t.TempDir()
	stored := openSelectionSession(t, session.CreateSpec{CWD: cwd, Args: openAIArgs("gpt-nonexistent-9")})
	path := stored.deps.SessionStore.CurrentSessionPath()
	require.NoError(t, stored.deps.SessionStore.(sessionFileStore).write(func(sess *core.Session) error {
		return sess.AppendMessage(provider.Message{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "hi"}}})
	}))
	stored.close()

	s := openSelectionSession(t, session.CreateSpec{CWD: cwd, Args: openAIArgs("gpt-5")})
	require.Empty(t, s.modelNotes(t))
	require.NoError(t, s.deps.SessionStore.LoadSession(path))
	notes := s.modelNotes(t)
	require.Len(t, notes, 1)
	require.Contains(t, notes[0], "gpt-nonexistent-9")
}

func TestSessionChangeCWDKeepsSelectedModel(t *testing.T) {
	selectionHome(t)
	saveSelection(t, config.Config{Provider: "openai", Model: "gpt-5"})
	s := openSelectionSession(t, session.CreateSpec{Args: openAIArgs("gpt-5")})
	require.NoError(t, s.ctrl.SetModel(s.ctx, "openai", "gpt-5.5"))
	// Another session may save a different default meanwhile.
	saveSelection(t, config.Config{Provider: "openai", Model: "gpt-5"})
	require.NoError(t, s.ctrl.ChangeCWD(s.ctx, t.TempDir()))
	require.Equal(t, "gpt-5.5", s.ctrl.Info().Model)
}

func TestResumeWithRemovedProvider(t *testing.T) {
	selectionHome(t)
	cwd := t.TempDir()
	first := openSelectionSession(t, session.CreateSpec{CWD: cwd, Args: openAIArgs("gpt-5")})
	path := first.deps.SessionStore.CurrentSessionPath()
	first.deps.SessionStore.PersistModel("gone-provider", "gone-model")
	require.NoError(t, first.deps.SessionStore.(sessionFileStore).write(func(sess *core.Session) error {
		return sess.AppendMessage(provider.Message{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "hi"}}})
	}))
	first.close()
	saveSelection(t, config.Config{Provider: "openai", Model: "gpt-5"})

	spec := session.CreateSpec{CWD: cwd, ResumePath: path, Env: []string{"OPENAI_API_KEY=test-key"}, Args: []string{"--no-ext", "--no-mcp"}}
	_, _, err := NewSessionDeps(context.Background(), spec, "test")
	require.ErrorContains(t, err, `unknown provider "gone-provider"`)
	require.ErrorContains(t, err, "resume with --provider and --model to choose another one")

	s := openSelectionSession(t, session.CreateSpec{CWD: cwd, ResumePath: path, Args: openAIArgs("gpt-5")})
	require.Equal(t, "openai", s.ctrl.Info().Provider)
	require.Equal(t, "gpt-5", s.ctrl.Info().Model)
}

func TestBuiltinProviderDefaultsAreInCatalog(t *testing.T) {
	for _, name := range knownProviders {
		// OpenCode Go only has a runtime catalog.
		if name == provider.ProviderOpenCodeGo {
			continue
		}
		id := defaultModelForProvider(name)
		if id == "" {
			continue
		}
		listed := slices.ContainsFunc(provider.Catalog, func(m provider.Model) bool { return m.Provider == name && m.ID == id })
		require.True(t, listed, "default %s/%s is not in the catalog", name, id)
	}
}
