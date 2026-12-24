package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bnema/zut/packages/agent/config"
	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/agent/tools"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/stretchr/testify/require"
)

// sessionAssemblyProvider is an OpenAI-compatible streaming endpoint; the
// assembly tests only need a final message.
func sessionAssemblyProvider(t *testing.T) *httptest.Server {
	t.Helper()
	return sessionAssemblyRecordingProvider(t, nil)
}

func sessionAssemblyRecordingProvider(t *testing.T, requests chan<- string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		// The current work side request is not a turn; leave it unrecorded.
		if requests != nil && !strings.Contains(string(body), "You write the status line") {
			select {
			case requests <- string(body):
			case <-r.Context().Done():
				return
			}
		}
		w.Header().Set("content-type", "text/event-stream")
		chunk := map[string]any{
			"choices": []any{map[string]any{"index": 0, "delta": map[string]string{"content": "done"}, "finish_reason": "stop"}},
			"usage":   map[string]int{"prompt_tokens": 8, "completion_tokens": 2},
		}
		data, _ := json.Marshal(chunk)
		_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", data)
	}))
	t.Cleanup(server.Close)
	return server
}

func sessionAssemblyEnv(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("ZUT_HOME", home)
	t.Setenv("HOME", t.TempDir())
	return home
}

func sessionAssemblyArgs(server *httptest.Server) []string {
	return append(sessionAssemblyKeylessArgs(server), "--api-key", "test-key")
}

func sessionAssemblyKeylessArgs(server *httptest.Server) []string {
	return []string{"--provider", "openai", "--model", "gpt-5", "--base-url", server.URL, "--no-ext", "--no-mcp"}
}

// toolCallProvider answers the first request with one bash call and later
// requests with a final message, recording each Authorization header.
func toolCallProvider(t *testing.T, command string, auths *[]string) *httptest.Server {
	args, _ := json.Marshal(map[string]any{"command": command, "timeout": 10})
	return toolCallProviderFor(t, "bash", string(args), auths)
}

func toolCallProviderFor(t *testing.T, tool, arguments string, auths *[]string) *httptest.Server {
	t.Helper()
	var mu sync.Mutex
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		mu.Lock()
		*auths = append(*auths, r.Header.Get("Authorization"))
		mu.Unlock()
		w.Header().Set("content-type", "text/event-stream")
		var chunk map[string]any
		if calls.Add(1) == 1 {
			chunk = map[string]any{"choices": []any{map[string]any{"index": 0, "finish_reason": "tool_calls",
				"delta": map[string]any{"tool_calls": []any{map[string]any{"index": 0, "id": "call-1", "type": "function",
					"function": map[string]string{"name": tool, "arguments": arguments}}}}}}}
		} else {
			chunk = map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]string{"content": "done"}, "finish_reason": "stop"}}}
		}
		chunk["usage"] = map[string]int{"prompt_tokens": 8, "completion_tokens": 2}
		data, _ := json.Marshal(chunk)
		_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", data)
	}))
	t.Cleanup(server.Close)
	return server
}

// promptToolResult runs one turn and returns the text of the bash result.
func promptToolResult(t *testing.T, ag *core.Agent) (string, bool) {
	t.Helper()
	if err := ag.Prompt(context.Background(), "run it", nil, func(core.AgentEvent) {}); err != nil {
		t.Fatalf("prompt: %v", err)
	}
	for _, m := range ag.Messages() {
		for _, c := range m.Content {
			if res, ok := c.(provider.ToolResultBlock); ok && res.CallID == "call-1" {
				var out strings.Builder
				for _, b := range res.Content {
					if text, ok := b.(provider.TextBlock); ok {
						out.WriteString(text.Text)
					}
				}
				return out.String(), res.IsError
			}
		}
	}
	t.Fatal("no tool result")
	return "", true
}

func newTestSessionDeps(t *testing.T, spec session.CreateSpec) (session.Deps, func()) {
	t.Helper()
	deps, cleanup, err := NewSessionDeps(context.Background(), spec, "test")
	if err != nil {
		t.Fatalf("NewSessionDeps: %v", err)
	}
	t.Cleanup(cleanup)
	return deps, cleanup
}

func TestSessionCacheTTLOnlyForInteractiveSessions(t *testing.T) {
	require.Equal(t, provider.PromptCacheTTL1h, sessionCacheTTL(session.CreateSpec{}))
	require.Equal(t, provider.PromptCacheTTL1h, sessionCacheTTL(session.CreateSpec{Fork: &session.ForkSpec{}}))
	require.Empty(t, sessionCacheTTL(session.CreateSpec{Headless: true}))
	require.Empty(t, sessionCacheTTL(session.CreateSpec{Headless: true, Fork: &session.ForkSpec{}}))
}

func TestSessionAssemblyPublishesLaunchState(t *testing.T) {
	sessionAssemblyEnv(t)
	server := sessionAssemblyProvider(t)
	cwd := t.TempDir()
	deps, _ := newTestSessionDeps(t, session.CreateSpec{CWD: cwd, Env: []string{}, Args: append(sessionAssemblyArgs(server), "--no-yolo", "--no-session")})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	c := session.NewController(ctx, deps)
	defer func() { cancel(); <-c.Done() }()
	info := c.Info()
	require.True(t, info.NoYolo)
	require.True(t, info.SessionsDisabled)
	require.Empty(t, info.SessionPath)
	require.Equal(t, "apikey", info.AuthMethod)
	require.NotNil(t, info.Jailed)
	require.NoError(t, c.SetJail(ctx, true))
	require.True(t, deps.Sandbox.Locked())
	require.NoError(t, c.ChangeCWD(ctx, t.TempDir()))
	require.True(t, *c.Info().Jailed)
	require.NoError(t, c.SetJail(ctx, false))
	require.False(t, deps.Sandbox.Locked())
}

func TestSessionAssemblyChangeCWDFreshTranscript(t *testing.T) {
	sessionAssemblyEnv(t)
	requests := make(chan string, 2)
	server := sessionAssemblyRecordingProvider(t, requests)
	deps, _ := newTestSessionDeps(t, session.CreateSpec{CWD: t.TempDir(), Env: []string{}, Args: sessionAssemblyArgs(server)})
	deps.InitialTitle = "Workspace test" // Keep title generation off the provider.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	c := session.NewController(ctx, deps)
	defer func() { cancel(); <-c.Done() }()

	prompt := func(text string) string {
		t.Helper()
		snap, err := c.Snapshot(ctx)
		require.NoError(t, err)
		subCtx, unsubscribe := context.WithCancel(ctx)
		defer unsubscribe()
		events, err := c.Subscribe(subCtx, snap.Seq)
		require.NoError(t, err)
		require.NoError(t, c.Submit(ctx, session.Input{Text: text, Origin: session.InputOriginUser}))
		require.Equal(t, "done", waitAssistantText(t, ctx, events))
		// The streamed turn_end precedes the actor's idle transition.
		for {
			ev := nextEvent(t, events)
			if info, ok := ev.Data.(session.InfoEvent); ok && info.Info.Activity.Kind == "idle" {
				break
			}
		}
		select {
		case body := <-requests:
			require.Contains(t, body, text)
			return body
		case <-ctx.Done():
			t.Fatal("no provider request:", ctx.Err())
			return ""
		}
	}

	const first = "first workspace transcript marker"
	prompt(first)
	newCWD := t.TempDir()
	require.NoError(t, c.ChangeCWD(ctx, newCWD))
	require.Equal(t, newCWD, c.Info().CWD)
	require.NotContains(t, prompt("second workspace transcript marker"), first)
}

// CreateSpec.Jail overrides jail_by_default in both directions before the
// tools are built; nil keeps the setting.
func TestSessionAssemblyAppliesCreateSpecJail(t *testing.T) {
	sessionAssemblyEnv(t)
	server := sessionAssemblyProvider(t)
	on, off := true, false
	require.NoError(t, config.Update(func(c *config.Config) error { c.JailByDefault = &on; return nil }))
	for _, tc := range []struct {
		jail *bool
		want bool
	}{{nil, true}, {&off, false}, {&on, true}} {
		deps, _ := newTestSessionDeps(t, session.CreateSpec{CWD: t.TempDir(), Env: []string{}, Args: append(sessionAssemblyArgs(server), "--no-session"), Jail: tc.jail})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		c := session.NewController(ctx, deps)
		require.Equal(t, tc.want, deps.Sandbox.Locked())
		require.NotNil(t, c.Info().Jailed)
		require.Equal(t, tc.want, *c.Info().Jailed)
		cancel()
		<-c.Done()
	}
}

func TestNewSessionDepsRejectsRelativeCWD(t *testing.T) {
	sessionAssemblyEnv(t)
	if _, _, err := NewSessionDeps(context.Background(), session.CreateSpec{CWD: "relative", Env: []string{}}, "test"); err == nil {
		t.Fatal("relative cwd accepted")
	}
}

func TestNewSessionDepsResumeRequiresID(t *testing.T) {
	sessionAssemblyEnv(t)
	server := sessionAssemblyProvider(t)
	_, _, err := NewSessionDeps(context.Background(), session.CreateSpec{CWD: t.TempDir(), Env: []string{}, Args: append(sessionAssemblyArgs(server), "--resume")}, "test")
	if err == nil || !strings.Contains(err.Error(), "pick on the client") {
		t.Fatalf("err = %v, want resume-needs-id error", err)
	}
}

// The confirmation preview of worktree list runs git under the agent hook's
// context, so a hook bound to the create context fails once it is cancelled.
func TestNewSessionDepsOutlivesCreateContext(t *testing.T) {
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not available")
	}
	sessionAssemblyEnv(t)
	repo := t.TempDir()
	for _, args := range [][]string{{"init", "-q", repo}, {"-C", repo, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "init"}} {
		if out, err := exec.Command(gitPath, args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	var auths []string
	server := toolCallProviderFor(t, "worktree", `{"action":"list"}`, &auths)
	ctx, cancel := context.WithCancel(context.Background())
	deps, cleanup, err := NewSessionDeps(ctx, session.CreateSpec{CWD: repo, Env: []string{"PATH=" + os.Getenv("PATH")}, Args: append(sessionAssemblyArgs(server), "--no-yolo")}, "test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	cancel()
	deps.ConfirmGate.AllowAll()
	ag, _, _, err := deps.AgentBuilder.BuildAgent()
	if err != nil {
		t.Fatal(err)
	}
	out, isErr := promptToolResult(t, ag)
	if isErr || strings.Contains(out, "context canceled") {
		t.Fatalf("tool result after create ctx cancel = %q (error=%v)", out, isErr)
	}
}

func TestNewSessionDepsCredentialsFollowSpecEnv(t *testing.T) {
	sessionAssemblyEnv(t)
	t.Setenv("OPENAI_API_KEY", "")
	var auths []string
	server := toolCallProvider(t, "true", &auths)
	deps, _ := newTestSessionDeps(t, session.CreateSpec{CWD: t.TempDir(), Env: []string{"PATH=" + os.Getenv("PATH"), "OPENAI_API_KEY=spec-only-key"}, Args: sessionAssemblyKeylessArgs(server)})
	ag, _, _, err := deps.AgentBuilder.BuildAgent()
	if err != nil {
		t.Fatalf("spec env key not used: %v", err)
	}
	promptToolResult(t, ag)
	if len(auths) == 0 || auths[0] != "Bearer spec-only-key" {
		t.Fatalf("authorization = %v", auths)
	}

	t.Setenv("OPENAI_API_KEY", "daemon-only-key")
	other, _ := newTestSessionDeps(t, session.CreateSpec{CWD: t.TempDir(), Env: []string{"PATH=" + os.Getenv("PATH")}, Args: sessionAssemblyKeylessArgs(server)})
	if ag, _, _, err := other.AgentBuilder.BuildAgent(); err == nil {
		t.Fatalf("daemon env key leaked into session (agent %v)", ag != nil)
	}
}

// boundHooks binds the late hooks to a real controller and returns its events.
func boundHooks(t *testing.T, b *sessionBindings) <-chan session.Event {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	c := session.NewController(ctx, session.Deps{})
	events, err := c.Subscribe(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	b.setHooks(c.ExtensionHooks())
	return events
}

func nextEvent(t *testing.T, events <-chan session.Event) session.Event {
	t.Helper()
	select {
	case ev := <-events:
		return ev
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for event")
		return session.Event{}
	}
}

func TestSessionHooksKeepNotifyAndReportDrops(t *testing.T) {
	b := newSessionBindings()
	h := b.hooks()
	h.Notify("ext", "info", "first")
	for i := 0; i < maxBufferedSessionHookCalls+3; i++ {
		h.Display("ext", fmt.Sprintf("display-%d", i))
	}
	h.Notify("ext", "info", "last")
	events := boundHooks(t, b)

	var notes, displays []string
	for len(notes) < 3 || len(displays) < maxBufferedSessionHookCalls {
		ev := nextEvent(t, events)
		switch data := ev.Data.(type) {
		case session.NoteEvent:
			notes = append(notes, data.Note.Text)
		case session.ExtDisplayEvent:
			displays = append(displays, data.Text)
		}
	}
	if !strings.Contains(notes[0], "first") || !strings.Contains(notes[1], "last") || !strings.Contains(notes[2], "dropped 3") {
		t.Fatalf("notes = %q", notes)
	}
	if displays[0] != "display-3" || displays[len(displays)-1] != fmt.Sprintf("display-%d", maxBufferedSessionHookCalls+2) {
		t.Fatalf("displays kept = %q .. %q", displays[0], displays[len(displays)-1])
	}
}

func TestSessionHooksReplayPreservesOrderUnderConcurrency(t *testing.T) {
	b := newSessionBindings()
	h := b.hooks()
	for i := 0; i < 10; i++ {
		h.Notify("ext", "info", fmt.Sprintf("pre-%d", i))
	}
	const writers, perWriter = 4, 20
	var wg sync.WaitGroup
	start := make(chan struct{})
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			<-start
			for i := 0; i < perWriter; i++ {
				h.Notify("ext", "info", fmt.Sprintf("w%d-%d", w, i))
			}
		}(w)
	}
	close(start)
	events := boundHooks(t, b)
	wg.Wait()

	next := map[string]int{}
	pre := 0
	for seen := 0; seen < 10+writers*perWriter; seen++ {
		text := strings.TrimPrefix(nextEvent(t, events).Data.(session.NoteEvent).Note.Text, "[ext] ")
		var w, i int
		if _, err := fmt.Sscanf(text, "w%d-%d", &w, &i); err == nil {
			key := fmt.Sprint(w)
			if i != next[key] {
				t.Fatalf("writer %d out of order: got %d want %d", w, i, next[key])
			}
			next[key]++
			continue
		}
		if text != fmt.Sprintf("pre-%d", pre) {
			t.Fatalf("buffered note %d = %q", pre, text)
		}
		pre++
	}
}

func TestNewSessionDepsTwoCWDs(t *testing.T) {
	sessionAssemblyEnv(t)
	server := sessionAssemblyProvider(t)
	pathEnv := "PATH=" + os.Getenv("PATH")
	type built struct {
		cwd, mark string
		deps      session.Deps
		agent     *core.Agent
	}
	var sessions []built
	for _, mark := range []string{"alpha", "beta"} {
		cwd := t.TempDir()
		env := []string{pathEnv, "ZUT_L3_MARK=" + mark}
		deps, _ := newTestSessionDeps(t, session.CreateSpec{CWD: cwd, Env: env, Args: sessionAssemblyArgs(server)})
		ag, providerName, model, err := deps.AgentBuilder.BuildAgent()
		if err != nil || ag == nil {
			t.Fatalf("BuildAgent: %v", err)
		}
		if providerName != "openai" || model != "gpt-5" {
			t.Fatalf("selection = %s/%s", providerName, model)
		}
		if deps.CWD != cwd {
			t.Fatalf("deps cwd = %q, want %q", deps.CWD, cwd)
		}
		if strings.Join(deps.Env, "\n") != strings.Join(env, "\n") {
			t.Fatalf("deps env = %v, want %v", deps.Env, env)
		}
		if got := deps.SessionStore.CurrentSessionPath(); got == "" {
			t.Fatal("no session file opened")
		}
		if deps.ConfirmGate == nil || deps.Extensions == nil || deps.AuthManager == nil {
			t.Fatal("deps missing gate, extensions or auth manager")
		}
		sessions = append(sessions, built{cwd: cwd, mark: mark, deps: deps, agent: ag})
	}
	if sessions[0].deps.SessionStore.CurrentSessionPath() == sessions[1].deps.SessionStore.CurrentSessionPath() {
		t.Fatal("sessions share a session file")
	}
	for _, s := range sessions {
		reg := s.agent.ToolsSnapshot()
		bash, ok := reg["bash"].(*tools.BashTool)
		if !ok {
			t.Fatal("bash tool missing")
		}
		if bash.CWD != s.cwd {
			t.Fatalf("bash cwd = %q, want %q", bash.CWD, s.cwd)
		}
		read, ok := reg["read"].(*tools.ReadTool)
		if !ok || read.CWD != s.cwd {
			t.Fatalf("read tool not rooted at %q", s.cwd)
		}
		if runtime.GOOS == "windows" {
			continue
		}
		res, err := bash.Execute(context.Background(), json.RawMessage(`{"command":"pwd; echo mark=$ZUT_L3_MARK","timeout":10}`), nil)
		if err != nil {
			t.Fatalf("bash: %v", err)
		}
		var out strings.Builder
		for _, block := range res.Content {
			if text, ok := block.(provider.TextBlock); ok {
				out.WriteString(text.Text)
			}
		}
		resolved, _ := filepath.EvalSymlinks(s.cwd)
		if !strings.Contains(out.String(), "mark="+s.mark) {
			t.Fatalf("bash env leaked: %q", out.String())
		}
		if !strings.Contains(out.String(), s.cwd) && !strings.Contains(out.String(), resolved) {
			t.Fatalf("bash ran outside %q: %q", s.cwd, out.String())
		}
		other := "alpha"
		if s.mark == "alpha" {
			other = "beta"
		}
		if strings.Contains(out.String(), "mark="+other) {
			t.Fatalf("bash saw the other session env: %q", out.String())
		}
	}
}

func TestNewSessionDepsResume(t *testing.T) {
	home := sessionAssemblyEnv(t)
	server := sessionAssemblyProvider(t)
	cwd := t.TempDir()
	sess, err := core.NewSession(home, cwd, "openai", "gpt-5", "test")
	if err != nil {
		t.Fatal(err)
	}
	transcript := []provider.Message{
		{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "plan it"}}},
		{Role: provider.RoleAssistant, Content: []provider.Content{provider.ToolCallBlock{
			ID: "plan-1", Name: "plan", Arguments: []byte(`{"action":"set","steps":[{"step":"one","status":"pending"}]}`),
		}}},
		{Role: provider.RoleTool, Content: []provider.Content{provider.ToolResultBlock{
			CallID: "plan-1", Content: []provider.Content{provider.TextBlock{Text: "Plan updated"}},
		}}},
		{Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: "planned"}}},
	}
	for _, m := range transcript {
		if err := sess.AppendMessage(m); err != nil {
			t.Fatal(err)
		}
	}
	path, id := sess.Path, sess.ID
	if err := sess.Close(); err != nil {
		t.Fatal(err)
	}

	deps, _ := newTestSessionDeps(t, session.CreateSpec{CWD: cwd, Env: []string{}, Args: sessionAssemblyArgs(server), ResumePath: path})
	if got := deps.SessionStore.CurrentSessionPath(); got != path {
		t.Fatalf("session path = %q, want %q", got, path)
	}
	if _, ok := deps.SessionStore.InitialPlanSnapshots()["plan-1"]; !ok {
		t.Fatalf("plan snapshots = %#v", deps.SessionStore.InitialPlanSnapshots())
	}
	ag, _, _, err := deps.AgentBuilder.BuildAgent()
	if err != nil {
		t.Fatal(err)
	}
	if got := len(ag.Messages()); got != len(transcript) {
		t.Fatalf("resumed messages = %d, want %d", got, len(transcript))
	}
	if ag.SessionID() != id {
		t.Fatalf("agent session id = %q, want %q", ag.SessionID(), id)
	}
}

func TestSessionAssemblyResumedPinsArmAfterChangeCWD(t *testing.T) {
	home := sessionAssemblyEnv(t)
	server := sessionAssemblyProvider(t)
	oldCWD, newCWD := t.TempDir(), t.TempDir()
	for _, cwd := range []string{oldCWD, newCWD} {
		dir := filepath.Join(cwd, ".zut", "skills", "workspace-pin")
		require.NoError(t, os.MkdirAll(dir, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("---\nname: workspace-pin\ndescription: Pin fixture\n---\nWorkspace guidance.\n"), 0o600))
	}
	require.NoError(t, toggleSkillPin(oldCWD, "workspace-pin", true))
	sess, err := core.NewSession(home, oldCWD, "openai", "gpt-5", "test")
	require.NoError(t, err)
	require.NoError(t, sess.AppendMessage(provider.Message{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "previous prompt"}}}))
	require.NoError(t, sess.Close())
	deps, _ := newTestSessionDeps(t, session.CreateSpec{CWD: oldCWD, Env: []string{}, Args: sessionAssemblyArgs(server), ResumePath: sess.Path})
	ctx, cancel := context.WithCancel(context.Background())
	c := session.NewController(ctx, deps)
	defer func() { cancel(); <-c.Done() }()
	require.Nil(t, c.Info().SkillPins)
	require.NoError(t, c.ChangeCWD(ctx, newCWD))
	require.Equal(t, &session.SkillPinsInfo{Pending: []session.PinnedSkill{{Name: "workspace-pin", Global: true}}}, c.Info().SkillPins)
}

func TestSessionAssemblyFreshKeylessLaunchArmsPins(t *testing.T) {
	sessionAssemblyEnv(t)
	t.Setenv("OPENAI_API_KEY", "")
	server := sessionAssemblyProvider(t)
	cwd := t.TempDir()
	dir := filepath.Join(cwd, ".zut", "skills", "keyless-pin")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("---\nname: keyless-pin\ndescription: Pin fixture\n---\nWorkspace guidance.\n"), 0o600))
	require.NoError(t, toggleSkillPin(cwd, "keyless-pin", false))
	deps, _ := newTestSessionDeps(t, session.CreateSpec{CWD: cwd, Env: []string{}, Args: sessionAssemblyKeylessArgs(server)})
	ctx, cancel := context.WithCancel(context.Background())
	c := session.NewController(ctx, deps)
	defer func() { cancel(); <-c.Done() }()
	require.Equal(t, &session.SkillPinsInfo{Pending: []session.PinnedSkill{{Name: "keyless-pin", Project: true}}}, c.Info().SkillPins)
}

func TestNewSessionDepsResumeStoredTitle(t *testing.T) {
	home := sessionAssemblyEnv(t)
	server := sessionAssemblyProvider(t)
	cwd := t.TempDir()
	sess, err := core.NewSession(home, cwd, "openai", "gpt-5", "test")
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.AppendMessage(provider.Message{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "Hello"}}}); err != nil {
		t.Fatal(err)
	}
	for _, title := range []string{"Original title", "Renamed stored title"} {
		if err := sess.UpdateTitle(title); err != nil {
			t.Fatal(err)
		}
	}
	path := sess.Path
	if err := sess.Close(); err != nil {
		t.Fatal(err)
	}
	deps, _ := newTestSessionDeps(t, session.CreateSpec{CWD: cwd, Env: []string{}, Args: sessionAssemblyArgs(server), ResumePath: path})
	ctx, cancel := context.WithCancel(context.Background())
	c := session.NewController(ctx, deps)
	defer func() { cancel(); <-c.Done() }()
	if got := c.Info().Title; got != "Renamed stored title" {
		t.Fatalf("live title = %q, want latest stored title", got)
	}
}

func TestNewSessionDepsCleanup(t *testing.T) {
	sessionAssemblyEnv(t)
	server := sessionAssemblyProvider(t)
	// Warm package-level lazies (HTTP transports, catalogs) before counting.
	_, warm, err := NewSessionDeps(context.Background(), session.CreateSpec{CWD: t.TempDir(), Env: []string{}, Args: sessionAssemblyArgs(server)}, "test")
	if err != nil {
		t.Fatal(err)
	}
	warm()
	before := packageGoroutines()

	deps, cleanup, err := NewSessionDeps(context.Background(), session.CreateSpec{CWD: t.TempDir(), Env: []string{}, Args: sessionAssemblyArgs(server)}, "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := deps.AgentBuilder.BuildAgent(); err != nil {
		t.Fatal(err)
	}
	path := deps.SessionStore.CurrentSessionPath()
	cleanup()
	cleanup() // idempotent

	deadline := time.Now().Add(5 * time.Second)
	for {
		after := packageGoroutines()
		if len(after) <= len(before) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("goroutines in zut packages = %d, want <= %d\n%s", len(after), len(before), strings.Join(after, "\n\n"))
		}
		time.Sleep(10 * time.Millisecond)
	}
	if deps.SessionStore.CurrentSessionPath() != "" {
		t.Fatal("session file still open after cleanup")
	}
	// A fresh, empty session file is removed on close.
	if _, err := os.Stat(path); err == nil {
		t.Fatalf("empty session %s was not cleaned up", path)
	}
}

// packageGoroutines returns stacks of goroutines running zut code, excluding
// the test runner itself, so unrelated runtime/net goroutines do not count.
func packageGoroutines() []string {
	buf := make([]byte, 1<<22)
	buf = buf[:runtime.Stack(buf, true)]
	var out []string
	for _, g := range strings.Split(string(buf), "\n\n") {
		if !strings.Contains(g, "github.com/bnema/zut/packages/") {
			continue
		}
		if strings.Contains(g, "packageGoroutines") || strings.Contains(g, "testing.tRunner") && strings.Contains(g, "TestNewSessionDepsCleanup") {
			continue
		}
		out = append(out, g)
	}
	return out
}

// The daemon session persists provider retry lifecycle records into the
// session file alongside usage.
func TestSessionAgentPersistsRetryLifecycle(t *testing.T) {
	sessionAssemblyEnv(t)
	server := sessionAssemblyProvider(t)
	deps, cleanup := newTestSessionDeps(t, session.CreateSpec{CWD: t.TempDir(), Env: []string{}, Args: sessionAssemblyArgs(server)})
	ag, _, _, err := deps.AgentBuilder.BuildAgent()
	if err != nil {
		t.Fatal(err)
	}
	if ag.OnRetryLifecycle == nil {
		t.Fatal("session agent has no retry lifecycle persistence")
	}
	ag.OnRetryLifecycle(core.RetryLifecycleRecord{
		Event: core.RetryLifecycleRequestFailed, Scope: core.RetryScopeAgent,
		Attempt: 1, MaxAttempts: 1, Reason: core.RetryReasonServer, Terminal: true,
	})
	if err := ag.Prompt(context.Background(), "hello", nil, func(core.AgentEvent) {}); err != nil {
		t.Fatal(err)
	}
	path := deps.SessionStore.CurrentSessionPath()
	cleanup()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var lifecycle []core.RetryLifecycleRecord
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var row struct {
			Type           string                      `json:"type"`
			RetryLifecycle []core.RetryLifecycleRecord `json:"retry_lifecycle"`
		}
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			t.Fatal(err)
		}
		if row.Type == "usage" && len(row.RetryLifecycle) > 0 {
			lifecycle = row.RetryLifecycle
		}
	}
	if len(lifecycle) != 1 {
		t.Fatalf("retry lifecycle = %#v, want one record", lifecycle)
	}
	record := lifecycle[0]
	if record.Event != core.RetryLifecycleRequestFailed || record.Scope != core.RetryScopeAgent ||
		record.Attempt != 1 || record.MaxAttempts != 1 || record.Reason != core.RetryReasonServer || !record.Terminal {
		t.Fatalf("retry lifecycle record = %#v", record)
	}
}

func TestMoveDaemonAliasRollsBackOnWriteFailure(t *testing.T) {
	const id = "abcdefghijkl"
	old, err := core.NewSession(t.TempDir(), t.TempDir(), "p", "m", "test")
	require.NoError(t, err)
	require.NoError(t, old.AddDaemonID(id))
	require.NoError(t, old.Close()) // force the source metadata write to fail
	next, err := core.NewSession(t.TempDir(), t.TempDir(), "p", "m", "test")
	require.NoError(t, err)
	defer next.Close()
	require.Error(t, moveDaemonAlias(old, next, id))
	require.Contains(t, old.Meta.DaemonIDs, id)
	require.NotContains(t, next.Meta.DaemonIDs, id)
}

// Exercise the controller's set_model path with the daemon's real builder;
// catalog metadata must reach the replacement agent, not just session.Info.
func TestSessionSetModelUpdatesLimits(t *testing.T) {
	sessionAssemblyEnv(t)
	preserveProviderCatalog(t)
	models := []provider.Model{
		{Provider: "openai", ID: "fixture-small", ContextWindow: 32000, MaxOutput: 4000},
		{Provider: "openai", ID: "fixture-large", ContextWindow: 256000, MaxOutput: 24000},
	}
	provider.SetLiveModels(models)
	deps, _ := newTestSessionDeps(t, session.CreateSpec{
		CWD: t.TempDir(), Env: []string{},
		Args: []string{"--provider", "openai", "--model", models[0].ID,
			"--base-url", "http://127.0.0.1:1", "--api-key", "test-key",
			"--no-ext", "--no-mcp", "--no-lsp", "--no-context-files"},
	})
	assembly := deps.AgentBuilder.(sessionAgentBuilder).a
	ctx := factoryTestCtx(t)
	controller := session.NewController(ctx, deps)
	t.Cleanup(func() { require.NoError(t, controller.Close(context.Background(), "user_exit")) })
	_, err := controller.Snapshot(ctx) // Initialize the controller's lazy agent.
	require.NoError(t, err)
	initial := assembly.liveAgent()
	require.Equal(t, models[0].ContextWindow, initial.ContextWindow)
	require.Equal(t, models[0].MaxOutput, initial.MaxTokens)
	// Switch up and back down to catch stale or monotonically growing limits.
	for _, model := range []provider.Model{models[1], models[0]} {
		require.NoError(t, controller.SetModel(ctx, model.Provider, model.ID))
		require.Equal(t, model.ID, controller.Info().Model)
		var current *core.Agent
		require.NoError(t, controller.Do(ctx, func(context.Context) {
			current = assembly.liveAgent()
		}))
		require.NotSame(t, initial, current)
		require.Equal(t, model.ContextWindow, current.ContextWindow)
		require.Equal(t, model.MaxOutput, current.MaxTokens)
	}
}

func TestNewSessionDepsHistoricalForkMaterializesRegisteredParent(t *testing.T) {
	home := sessionAssemblyEnv(t)
	server := sessionAssemblyProvider(t)
	cwd := t.TempDir()
	parent, err := core.NewSession(home, cwd, "openai", "gpt-5", "test")
	require.NoError(t, err)
	require.NoError(t, parent.AppendMessage(provider.Message{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "historical prompt"}}}))
	require.NoError(t, parent.Close())
	segment := 0
	identity, err := os.Stat(parent.Path)
	require.NoError(t, err)
	deps, _ := newTestSessionDeps(t, session.CreateSpec{CWD: cwd, Env: []string{}, Args: append(sessionAssemblyArgs(server), "--no-yolo", "--tools", "read"), Fork: &session.ForkSpec{ParentPath: parent.Path, Hidden: true, UpToMessage: 1, HistorySegment: &segment, ParentFile: identity}})
	require.NotEqual(t, parent.Path, deps.SessionStore.CurrentSessionPath())
	ag, _, _, err := deps.AgentBuilder.BuildAgent()
	require.NoError(t, err)
	require.Len(t, ag.Messages(), 1)
}

func TestLoadSessionClosesReplacedAgentLSP(t *testing.T) {
	sessionAssemblyEnv(t)
	cwd := t.TempDir()
	listener := fakeLSPWorkspace(t, cwd)
	server := sessionAssemblyProvider(t)
	deps, _ := newTestSessionDeps(t, session.CreateSpec{CWD: cwd, Env: []string{}, Args: sessionAssemblyArgs(server)})
	old, _, _, err := deps.AgentBuilder.BuildAgent()
	require.NoError(t, err)
	conn := startFakeLSP(t, old.ToolsSnapshot(), cwd, listener)
	store := deps.SessionStore.(sessionFileStore)
	targetCWD := t.TempDir()
	target, err := core.NewSession(agentSessionsRoot(config.ZutHome(), store.a.args), targetCWD, "openai", "gpt-5", "test")
	require.NoError(t, err)
	require.NoError(t, target.AppendMessage(provider.Message{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "resume"}}}))
	require.NoError(t, target.Close())
	require.NoError(t, store.LoadSession(target.Path))
	next, _, _, err := deps.AgentBuilder.BuildAgent()
	require.NoError(t, err)
	require.NotSame(t, old, next)
	waitFakeLSPExit(t, conn)
}

func TestSessionShellHonorsJailAndBashPermissions(t *testing.T) {
	sandbox := tools.NewSandbox(t.TempDir())
	a := &sessionAssembly{sandbox: sandbox, args: Args{CWD: sandbox.Root, Env: []string{}}}
	runner := sessionShellRunner{a}
	sandbox.Lock()
	_, err := runner.RunShell(context.Background(), "cd ..", nil)
	require.Error(t, err)
	sandbox.Unlock()
	sandbox.SetPermissions(&tools.PermissionSet{})
	_, err = runner.RunShell(context.Background(), "echo hi", nil)
	require.ErrorContains(t, err, "no bash permission")
}
