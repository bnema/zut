package agent

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/bnema/zut/packages/agent/config"
	"github.com/bnema/zut/packages/agent/daemon"
	"github.com/bnema/zut/packages/agent/daemonclient"
	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/stretchr/testify/require"
)

type resumeFixture struct {
	ctx    context.Context
	cwd    string
	path   string
	socket string
	// live is the session created on path by a client that has since
	// disconnected.
	live session.Info
}

// newResumeFixture starts a real daemon holding a stored transcript. With
// open set, the transcript is left live and detached, as after closing the
// terminal.
func newResumeFixture(t *testing.T, open bool) resumeFixture {
	t.Helper()
	home := sessionAssemblyEnv(t)
	t.Setenv("OPENAI_API_KEY", "test-resume-key")
	require.NoError(t, config.Save(config.Config{Provider: "openai", Model: "gpt-5"}))
	cwd := t.TempDir()
	stored, err := core.NewSession(home, cwd, "openai", "gpt-5", "test")
	require.NoError(t, err)
	require.NoError(t, stored.AppendMessage(provider.Message{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "saved"}}}))
	require.NoError(t, stored.Close())
	td := startFactoryDaemon(t, home, daemonTestSocket(t))
	f := resumeFixture{ctx: factoryTestCtx(t), cwd: cwd, path: stored.Path, socket: td.socket}
	if open {
		c := dialTestDaemon(t, f.socket)
		f.live, err = c.Create(f.ctx, f.spec(t, "--session", f.path))
		require.NoError(t, err)
		_, err = c.Port(session.ID(f.live.ID), true).Subscribe(f.ctx, 0)
		require.NoError(t, err)
		require.NoError(t, c.Disconnect())
	}
	return f
}

// spec builds the CreateSpec the TUI launch would send for rawArgs.
func (f resumeFixture) spec(t *testing.T, rawArgs ...string) session.CreateSpec {
	t.Helper()
	args, err := ParseArgs(rawArgs)
	require.NoError(t, err)
	spec, err := buildCreateSpec(f.ctx, args, rawArgs, f.cwd, []string{"OPENAI_API_KEY=test-resume-key"}, defaultSessionLocator())
	require.NoError(t, err)
	return *spec
}

func (f resumeFixture) sessions(t *testing.T, c *daemonclient.Client) []string {
	t.Helper()
	list, err := c.List(f.ctx)
	require.NoError(t, err)
	ids := []string{}
	for _, info := range list {
		ids = append(ids, info.ID)
	}
	return ids
}

func TestLaunchResumeAttachesLiveSession(t *testing.T) {
	f := newResumeFixture(t, true)
	// --continue picks the latest session of the process directory.
	t.Chdir(f.cwd)
	c := dialTestDaemon(t, f.socket)
	link := filepath.Join(t.TempDir(), "link.jsonl")
	require.NoError(t, os.Symlink(f.path, link))
	dirLink := filepath.Join(t.TempDir(), "dir")
	require.NoError(t, os.Symlink(filepath.Dir(f.path), dirLink))
	sep := string(filepath.Separator)
	unclean := filepath.Dir(f.path) + sep + "." + sep + filepath.Base(f.path)
	for name, args := range map[string][]string{
		"resume id":         {"--resume", f.live.ID},
		"short flag":        {"-r", f.live.ID},
		"continue":          {"--continue"},
		"session and id":    {"--session", f.path, "--resume", f.live.ID},
		"matching cwd":      {"--cwd", f.cwd, "-c"},
		"session":           {"--session", f.path},
		"symlinked file":    {"--session", link},
		"symlinked dir":     {"--session", filepath.Join(dirLink, filepath.Base(f.path))},
		"unnormalized path": {"--session", unclean},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := openLaunchSession(f.ctx, newDaemonSessionClient(c), f.spec(t, args...))
			require.NoError(t, err)
			require.Equal(t, launchSession{id: session.ID(f.live.ID), live: true}, got)
			require.Equal(t, []string{f.live.ID}, f.sessions(t, c))
		})
	}
}

func TestLaunchResumeRefusesOptionsForLiveSession(t *testing.T) {
	f := newResumeFixture(t, true)
	c := dialTestDaemon(t, f.socket)
	zutfile := f.spec(t, "--session", f.path)
	zutfile.Zutfile = &session.ZutfileSpec{Name: "agent"}
	specs := map[string]session.CreateSpec{"a zutfile": zutfile}
	for option, args := range map[string][]string{
		"--no-yolo":   {"--no-yolo"},
		"--tools":     {"--tools", "read"},
		"--no-tools":  {"--no-tools"},
		"--max-steps": {"--max-steps", "1"},
		"--model":     {"--model", "gpt-5"},
		"a prompt":    {"secret words"},
		"--":          {"--", "secret words"},
		"--cwd":       {"--cwd", t.TempDir()},
	} {
		specs[option] = f.spec(t, append([]string{"--resume", f.live.ID}, args...)...)
	}
	for option, spec := range specs {
		t.Run(option, func(t *testing.T) {
			_, err := openLaunchSession(f.ctx, newDaemonSessionClient(c), spec)
			require.ErrorContains(t, err, "already open")
			require.ErrorContains(t, err, "zut attach "+f.live.ID)
			require.ErrorContains(t, err, "zut kill "+f.live.ID)
			require.NotContains(t, err.Error(), "secret")
			require.Equal(t, []string{f.live.ID}, f.sessions(t, c))
		})
	}
	// The refused launches neither attached nor took control.
	list, err := c.List(f.ctx)
	require.NoError(t, err)
	require.Equal(t, session.AttachStateDetached, list[0].Attach)
}

func TestLaunchResumeCreatesWhenNotLive(t *testing.T) {
	f := newResumeFixture(t, false)
	c := dialTestDaemon(t, f.socket)
	got, err := openLaunchSession(f.ctx, newDaemonSessionClient(c), f.spec(t, "--session", f.path, "--no-tools"))
	require.NoError(t, err)
	require.False(t, got.live)
	require.Equal(t, []string{string(got.id)}, f.sessions(t, c))
}

// The attach reports a session that closed after the listing as unknown,
// which the TUI turns into a retry hint.
func TestLaunchResumeLiveSessionClosedBeforeAttach(t *testing.T) {
	f := newResumeFixture(t, true)
	c := dialTestDaemon(t, f.socket)
	client := newDaemonSessionClient(c)
	got, err := openLaunchSession(f.ctx, client, f.spec(t, "--session", f.path))
	require.NoError(t, err)
	_, err = c.Port(got.id, true).Subscribe(f.ctx, 0)
	require.NoError(t, err)
	require.NoError(t, c.Close(f.ctx, got.id, "user_exit"))
	port, err := client.Attach(f.ctx, got.id)
	require.NoError(t, err)
	_, err = port.Snapshot(f.ctx)
	require.ErrorContains(t, err, daemon.ErrUnknownSession.Error())
	require.Empty(t, f.sessions(t, c))
}

// Headless clients send no resume_path and are refused, never attached.
func TestHeadlessResumeOfLiveSessionNamesIt(t *testing.T) {
	f := newResumeFixture(t, true)
	c := dialTestDaemon(t, f.socket)
	_, err := c.Create(f.ctx, session.CreateSpec{CWD: f.cwd, Env: []string{"OPENAI_API_KEY=test-resume-key"}, Args: []string{"--resume", f.live.ID}, Headless: true})
	require.ErrorContains(t, err, "session is already open in this daemon as "+f.live.ID)
	require.Equal(t, []string{f.live.ID}, f.sessions(t, c))
}
