package session_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/agent/session/sessionmocks"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/provider/providermocks"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func opsAgent(t *testing.T, model string) *core.Agent {
	ag := core.NewAgent(providermocks.NewMockClient(t), model, "", nil)
	ag.AppendUserContext("keep me", nil)
	return ag
}
func opsStore(t *testing.T) *sessionmocks.MockSessionStore {
	s := sessionmocks.NewMockSessionStore(t)
	s.EXPECT().CurrentSessionPath().Return("").Maybe()
	s.EXPECT().InitialPlanSnapshots().Return(nil).Maybe()
	s.EXPECT().CurrentGoal().Return(nil).Maybe()
	s.EXPECT().CurrentPlan().Return(nil).Maybe()
	return s
}

func TestSetModelSwapsAgentKeepingTranscript(t *testing.T) {
	old := opsAgent(t, "old")
	next := core.NewAgent(providermocks.NewMockClient(t), "new", "", nil)
	builder := sessionmocks.NewMockAgentBuilder(t)
	builder.EXPECT().BuildAgentFor("openai", "new").Return(next, "openai", "new", nil).Once()
	store := opsStore(t)
	store.EXPECT().PersistModel("openai", "new").Once()
	h := session.NewLane9Harness(t, session.Deps{AgentBuilder: builder, SessionStore: store}, old)
	require.NoError(t, h.C.SetModel(h.Ctx, "openai", "new"))
	require.Same(t, next, h.Agent(t))
	require.Equal(t, old.Messages(), next.Messages())
	require.Equal(t, "new", h.C.Info().Model)
}

func TestSetReasoningPersistsAndUpdatesAgent(t *testing.T) {
	settings := sessionmocks.NewMockSettingsStore(t)
	settings.EXPECT().SetReasoning("high").Return(nil).Once()
	ag := opsAgent(t, "m")
	h := session.NewLane9Harness(t, session.Deps{SettingsStore: settings}, ag)
	require.NoError(t, h.C.SetReasoning(h.Ctx, "high"))
	require.Equal(t, "high", h.Agent(t).Reasoning)
	require.Equal(t, "high", h.C.Info().Reasoning)
}

func TestSetFastModeValidatesProvider(t *testing.T) {
	refresh := sessionmocks.NewMockToolRefresher(t)
	refresh.EXPECT().RefreshTools().Return(nil).Once()
	ag := opsAgent(t, "m")
	h := session.NewLane9Harness(t, session.Deps{Provider: "openai", ToolRefresher: refresh}, ag)
	require.NoError(t, h.C.SetFastMode(h.Ctx, true))
	require.True(t, h.Agent(t).FastModeEnabled())
	require.True(t, h.C.Info().FastMode)

	h2 := session.NewLane9Harness(t, session.Deps{Provider: "anthropic"}, opsAgent(t, "m"))
	require.Error(t, h2.C.SetFastMode(h2.Ctx, true))
	require.False(t, h2.C.Info().FastMode)
}

func TestApplyProfileSwapsModelAndReasoning(t *testing.T) {
	next := core.NewAgent(providermocks.NewMockClient(t), "p", "", nil)
	builder := sessionmocks.NewMockAgentBuilder(t)
	builder.EXPECT().BuildAgentFor("openai", "p").Return(next, "openai", "p", nil).Once()
	store := opsStore(t)
	store.EXPECT().PersistModel("openai", "p").Once()
	deps := session.Deps{AgentBuilder: builder, SessionStore: store, QuickModelShortcuts: []session.QuickModelShortcut{{Provider: "openai", Model: "p", Reasoning: "low", FastMode: true}}}
	h := session.NewLane9Harness(t, deps, opsAgent(t, "old"))
	require.Error(t, h.C.ApplyProfile(h.Ctx, 2))
	require.NoError(t, h.C.ApplyProfile(h.Ctx, 1))
	ag := h.Agent(t)
	require.Same(t, next, ag)
	require.Equal(t, "low", ag.Reasoning)
	require.True(t, ag.FastModeEnabled())
	info := h.C.Info()
	require.Equal(t, "p", info.Model)
	require.Equal(t, "low", info.Reasoning)
}

func TestApplySettingsPersistsAndRefreshes(t *testing.T) {
	settings := sessionmocks.NewMockSettingsStore(t)
	settings.EXPECT().SetAutoSubagents(true).Return(nil).Once()
	settings.EXPECT().SetWebSearchEnabled(false).Return(nil).Once()
	refresh := sessionmocks.NewMockToolRefresher(t)
	refresh.EXPECT().SetWebSearchAvailable(false).Once()
	refresh.EXPECT().RefreshTools().Return(nil).Once()
	auto, web, threshold := false, true, 85
	deps := session.Deps{SettingsStore: settings, ToolRefresher: refresh, AutoSubagentsEnabled: &auto, WebSearchEnabled: &web, AutoCompactThreshold: &threshold}
	h := session.NewLane9Harness(t, deps, opsAgent(t, "m"))
	bad := 101
	require.Error(t, h.C.ApplySettings(h.Ctx, session.SettingsPatch{AutoCompactThreshold: &bad}))
	on, off, ninety := true, false, 90
	require.NoError(t, h.C.ApplySettings(h.Ctx, session.SettingsPatch{AutoSubagentsEnabled: &on, WebSearchEnabled: &off, AutoCompactThreshold: &ninety}))
	// Assembly-owned pointers are updated in place.
	require.True(t, auto)
	require.False(t, web)
	require.Equal(t, 90, threshold)
}

func TestChangeCWDRejectsWithoutStore(t *testing.T) {
	h := session.NewLane9Harness(t, session.Deps{CWD: "/base"}, opsAgent(t, "m"))
	require.Error(t, h.C.ChangeCWD(h.Ctx, "child"))
	require.Equal(t, "/base", h.C.Info().CWD)
}

func TestSetJailChangesLiveStateWithoutPersisting(t *testing.T) {
	settings := sessionmocks.NewMockSettingsStore(t) // No writes expected.
	sandbox := sessionmocks.NewMockJailSandbox(t)
	locked, defaultJail := false, false
	sandbox.EXPECT().Locked().RunAndReturn(func() bool { return locked }).Maybe()
	sandbox.EXPECT().Lock().Run(func() { locked = true }).Once()
	sandbox.EXPECT().Unlock().Run(func() { locked = false }).Once()
	h := session.NewLane9Harness(t, session.Deps{Sandbox: sandbox, SettingsStore: settings, JailByDefault: &defaultJail}, opsAgent(t, "m"))
	initial := h.C.Info()
	require.NotNil(t, initial.Jailed)
	require.False(t, *initial.Jailed)
	events, err := h.C.Subscribe(h.Ctx, 0)
	require.NoError(t, err)
	for _, enabled := range []bool{true, false} {
		require.NoError(t, h.C.SetJail(h.Ctx, enabled))
		info := waitInfo(t, h, events)
		require.NotNil(t, info.Jailed)
		require.Equal(t, enabled, *info.Jailed)
		require.Equal(t, info.Jailed, h.C.Info().Jailed)
	}
	require.False(t, defaultJail)
	require.False(t, *initial.Jailed)
}

// jail_by_default persists the default and also applies it to the live session.
func TestApplyJailByDefaultUpdatesLiveSandbox(t *testing.T) {
	settings := sessionmocks.NewMockSettingsStore(t)
	sandbox := sessionmocks.NewMockJailSandbox(t)
	locked, defaultJail := false, false
	sandbox.EXPECT().Locked().RunAndReturn(func() bool { return locked }).Maybe()
	sandbox.EXPECT().Lock().Run(func() { locked = true }).Once()
	sandbox.EXPECT().Unlock().Run(func() { locked = false }).Once()
	settings.EXPECT().SetJailByDefault(true).Return(nil).Once()
	settings.EXPECT().SetJailByDefault(false).Return(nil).Once()
	h := session.NewLane9Harness(t, session.Deps{Sandbox: sandbox, SettingsStore: settings, JailByDefault: &defaultJail}, opsAgent(t, "m"))
	events, err := h.C.Subscribe(h.Ctx, 0)
	require.NoError(t, err)
	for _, enabled := range []bool{true, false} {
		v := enabled
		require.NoError(t, h.C.ApplySettings(h.Ctx, session.SettingsPatch{JailByDefault: &v}))
		info := waitInfo(t, h, events)
		require.NotNil(t, info.Jailed)
		require.Equal(t, enabled, *info.Jailed)
		require.Equal(t, enabled, defaultJail)
	}
}

func TestSetJailRequiresSandbox(t *testing.T) {
	h := session.NewLane9Harness(t, session.Deps{}, opsAgent(t, "m"))
	require.ErrorContains(t, h.C.SetJail(h.Ctx, true), "sandbox unavailable")
	require.Nil(t, h.C.Info().Jailed)
}

func TestSetTitleNormalizesAndPublishes(t *testing.T) {
	store := opsStore(t)
	store.EXPECT().PersistTitle("Hello").Return(nil).Once()
	h := session.NewLane9Harness(t, session.Deps{SessionStore: store}, opsAgent(t, "m"))
	events, err := h.C.Subscribe(h.Ctx, 0)
	require.NoError(t, err)
	require.NoError(t, h.C.SetTitle(h.Ctx, "  Hello  "))
	for {
		select {
		case ev := <-events:
			if ev.Kind == session.EvTitle {
				require.Equal(t, "Hello", ev.Data.(session.TitleEvent).Title)
				return
			}
		case <-h.Ctx.Done():
			t.Fatal(h.Ctx.Err())
		}
	}
}

func TestToggleSkillPinUsesSessionCWD(t *testing.T) {
	skills := sessionmocks.NewMockSkillStore(t)
	skills.EXPECT().ToggleSkillPin("/proj", "go", true).Return(nil).Once()
	h := session.NewLane9Harness(t, session.Deps{CWD: "/proj", SkillStore: skills}, opsAgent(t, "m"))
	require.NoError(t, h.C.ToggleSkillPin(h.Ctx, "go", true))
	h2 := session.NewLane9Harness(t, session.Deps{}, opsAgent(t, "m"))
	require.Error(t, h2.C.ToggleSkillPin(h2.Ctx, "go", false))
}

func TestReloadCredentialsRebuildsCurrentModel(t *testing.T) {
	old := opsAgent(t, "m")
	next := core.NewAgent(providermocks.NewMockClient(t), "m", "", nil)
	builder := sessionmocks.NewMockAgentBuilder(t)
	builder.EXPECT().BuildAgentFor("openai", "m").Return(next, "openai", "m", nil).Once()
	store := opsStore(t)
	store.EXPECT().PersistModel("openai", "m").Once()
	h := session.NewLane9Harness(t, session.Deps{Provider: "openai", Model: "m", AgentBuilder: builder, SessionStore: store}, old)
	require.NoError(t, h.C.ReloadCredentials(h.Ctx))
	require.Same(t, next, h.Agent(t))
	require.Equal(t, old.Messages(), next.Messages())
}

func TestRescueFallbackAdoptsModelAndRetries(t *testing.T) {
	old := opsAgent(t, "old")
	next := core.NewAgent(providermocks.NewMockClient(t), "gpt", "", nil)
	builder := sessionmocks.NewMockAgentBuilder(t)
	builder.EXPECT().BuildAgentForRescue("openai", "gpt").Return(next, "openai", "gpt", nil).Once()
	store := opsStore(t)
	store.EXPECT().PersistModel("openai", "gpt").Once()
	h := session.NewLane9Harness(t, session.Deps{AgentBuilder: builder, SessionStore: store}, old)
	retry := session.Input{Text: "again", Origin: session.InputOriginUser}
	h.RescueTurn(t, "openai/gpt", retry)
	select {
	case got := <-h.Retried:
		require.Equal(t, retry, got)
	case <-time.After(5 * time.Second):
		t.Fatal("rescue did not retry (awaitPending on actor loop?)")
	}
	require.Same(t, next, h.Agent(t))
	require.Equal(t, old.Messages(), next.Messages())
	require.Equal(t, "gpt", h.C.Info().Model)
}

func TestRescueDetachedFails(t *testing.T) {
	h := session.NewLane9Harness(t, session.Deps{AgentBuilder: sessionmocks.NewMockAgentBuilder(t)}, opsAgent(t, "m"))
	h.SetConfirm(t, nil, session.ErrNotAttached)
	_, err := h.Rescue(errors.New("overflow"))
	require.ErrorIs(t, err, session.ErrNotAttached)
}

func TestRescueTurnDetachedPublishesNote(t *testing.T) {
	h := session.NewLane9Harness(t, session.Deps{AgentBuilder: sessionmocks.NewMockAgentBuilder(t)}, opsAgent(t, "m"))
	h.SetConfirm(t, nil, session.ErrNotAttached)
	events, err := h.C.Subscribe(h.Ctx, 0)
	require.NoError(t, err)
	h.StartRescueTurn(t, errors.New("overflow"), session.Input{Text: "x"})
	for {
		select {
		case ev := <-events:
			if ev.Kind == session.EvNote {
				require.Contains(t, ev.Data.(session.NoteEvent).Note.Text, session.ErrNotAttached.Error())
				return
			}
		case <-h.Ctx.Done():
			t.Fatal(h.Ctx.Err())
		}
	}
}

func waitInfo(t *testing.T, h *session.Lane9Harness, events <-chan session.Event) session.Info {
	t.Helper()
	for {
		select {
		case ev := <-events:
			if ev.Kind == session.EvInfo {
				return ev.Data.(session.InfoEvent).Info
			}
		case <-h.Ctx.Done():
			t.Fatal(h.Ctx.Err())
		}
	}
}

func TestChangeCWDRefreshFailureStillApplied(t *testing.T) {
	store := opsStore(t)
	store.EXPECT().ChangeCWD("/base/child").Return(nil).Once()
	refresh := sessionmocks.NewMockToolRefresher(t)
	boom := errors.New("boom")
	refresh.EXPECT().RefreshTools().Return(boom).Once()
	builder := sessionmocks.NewMockAgentBuilder(t)
	builder.EXPECT().BuildAgent().Return(opsAgent(t, "m"), "p", "m", nil).Once()
	h := session.NewLane9Harness(t, session.Deps{CWD: "/base", SessionStore: store, ToolRefresher: refresh, AgentBuilder: builder}, opsAgent(t, "m"))
	events, err := h.C.Subscribe(h.Ctx, 0)
	require.NoError(t, err)
	err = h.C.ChangeCWD(h.Ctx, "child")
	require.ErrorIs(t, err, boom)
	require.ErrorContains(t, err, "applied")
	require.ErrorContains(t, err, "refresh tools")
	require.Equal(t, "/base/child", waitInfo(t, h, events).CWD)
}

// The fresh transcript after /cd starts untitled and without a checklist.
func TestChangeCWDResetsTitleAndPlan(t *testing.T) {
	store := sessionmocks.NewMockSessionStore(t)
	store.EXPECT().CurrentSessionPath().Return("").Maybe()
	store.EXPECT().InitialPlanSnapshots().Return(map[string]core.PlanUpdate{"c1": {}}).Once()
	store.EXPECT().CurrentGoal().Return(nil).Maybe()
	store.EXPECT().CurrentPlan().Return(nil).Maybe()
	store.EXPECT().CurrentGoalHistory().Return(nil).Maybe()
	store.EXPECT().ChangeCWD("/base/child").Return(nil).Once()
	builder := sessionmocks.NewMockAgentBuilder(t)
	builder.EXPECT().BuildAgent().Return(opsAgent(t, "m"), "p", "m", nil).Twice()
	h := session.NewLane9Harness(t, session.Deps{CWD: "/base", SessionStore: store, AgentBuilder: builder, InitialTitle: "Old work"}, opsAgent(t, "m"))
	snap, err := h.C.Snapshot(h.Ctx)
	require.NoError(t, err)
	require.Equal(t, "Old work", snap.Info.Title)
	require.Len(t, snap.Plan, 1)
	events, err := h.C.Subscribe(h.Ctx, snap.Seq)
	require.NoError(t, err)
	require.NoError(t, h.C.ChangeCWD(h.Ctx, "child"))
	var sawTitle, sawPlan bool
	for !sawTitle || !sawPlan {
		select {
		case ev := <-events:
			switch d := ev.Data.(type) {
			case session.TitleEvent:
				require.Empty(t, d.Title)
				sawTitle = true
			case session.PlanEvent:
				require.Empty(t, d.Plan)
				sawPlan = true
			}
		case <-h.Ctx.Done():
			t.Fatal(h.Ctx.Err())
		}
	}
	snap, err = h.C.Snapshot(h.Ctx)
	require.NoError(t, err)
	require.Empty(t, snap.Info.Title)
	require.Empty(t, snap.Plan)
}

func TestSetJailRefreshFailureStillApplied(t *testing.T) {
	sandbox := sessionmocks.NewMockJailSandbox(t)
	locked := false
	sandbox.EXPECT().Locked().RunAndReturn(func() bool { return locked }).Maybe()
	sandbox.EXPECT().Lock().Run(func() { locked = true }).Once()
	refresh := sessionmocks.NewMockToolRefresher(t)
	boom := errors.New("boom")
	refresh.EXPECT().RefreshTools().Return(boom).Once()
	h := session.NewLane9Harness(t, session.Deps{Sandbox: sandbox, ToolRefresher: refresh}, opsAgent(t, "m"))
	events, err := h.C.Subscribe(h.Ctx, 0)
	require.NoError(t, err)
	err = h.C.SetJail(h.Ctx, true)
	require.ErrorIs(t, err, boom)
	require.ErrorContains(t, err, "applied")
	info := waitInfo(t, h, events)
	require.NotNil(t, info.Jailed)
	require.True(t, *info.Jailed)
}

func TestApplySettingsPartialStoreFailure(t *testing.T) {
	settings := sessionmocks.NewMockSettingsStore(t)
	settings.EXPECT().SetAutoSubagents(true).Return(nil).Once()
	boom := errors.New("disk full")
	settings.EXPECT().SetJailByDefault(true).Return(boom).Once()
	auto, jail := false, false
	h := session.NewLane9Harness(t, session.Deps{SettingsStore: settings, AutoSubagentsEnabled: &auto, JailByDefault: &jail}, opsAgent(t, "m"))
	on := true
	require.ErrorIs(t, h.C.ApplySettings(h.Ctx, session.SettingsPatch{AutoSubagentsEnabled: &on, JailByDefault: &on}), boom)
	// The persisted field is live; the failed one is untouched.
	require.True(t, auto)
	require.False(t, jail)
}

func TestApplySettingsRejectsUnsupportedThreshold(t *testing.T) {
	threshold := 85
	h := session.NewLane9Harness(t, session.Deps{AutoCompactThreshold: &threshold}, opsAgent(t, "m"))
	for _, v := range []int{-1, 1, 50, 75, 100} {
		err := h.C.ApplySettings(h.Ctx, session.SettingsPatch{AutoCompactThreshold: &v})
		require.ErrorContains(t, err, "must be one of 0 (off), 70, 80, 85, 90, 95")
	}
	require.Equal(t, 85, threshold)
	for _, v := range []int{0, 70, 80, 85, 90, 95} {
		require.NoError(t, h.C.ApplySettings(h.Ctx, session.SettingsPatch{AutoCompactThreshold: &v}))
		require.Equal(t, v, threshold)
	}
}

func TestRunShellStreamsAndAppendsBoundedContext(t *testing.T) {
	store := opsStore(t)
	store.EXPECT().FlushSession().Once()
	ag := opsAgent(t, "m")
	runner := sessionmocks.NewMockShellRunner(t)
	release := make(chan struct{})
	runner.EXPECT().RunShell(mock.Anything, "ls", mock.Anything).RunAndReturn(func(ctx context.Context, _ string, progress func(string)) (core.ToolResult, error) {
		progress("file")
		select {
		case <-release:
		case <-ctx.Done():
		}
		return core.ToolResult{Content: []provider.Content{provider.TextBlock{Text: strings.Repeat("x", session.MaxShellContextBytes) + "TAIL"}}}, nil
	}).Once()
	ext := sessionmocks.NewMockExtensionHost(t)
	ext.EXPECT().Commands().Return(nil).Once()
	h := session.NewLane9Harness(t, session.Deps{SessionStore: store, ShellRunner: runner, Extensions: ext}, ag)
	events, err := h.C.Subscribe(h.Ctx, 0)
	require.NoError(t, err)
	type result struct {
		out session.ShellResult
		err error
	}
	done := make(chan result, 1)
	go func() { out, err := h.C.RunShell(h.Ctx, "ls"); done <- result{out, err} }()
	waitInfo(t, h, events)
	select {
	case ev := <-events:
		require.Equal(t, session.ShellOutputEvent{Chunk: "file"}, ev.Data)
	case <-h.Ctx.Done():
		t.Fatal(h.Ctx.Err())
	}
	_, err = h.C.RunShell(h.Ctx, "second")
	require.ErrorIs(t, err, session.ErrBusy)
	// No Reload expectation: busy admission must not call the host.
	require.ErrorIs(t, h.C.ReloadExtensions(h.Ctx), session.ErrBusy)
	close(release)
	select {
	case got := <-done:
		require.NoError(t, got.err)
		require.Len(t, got.out.Output, session.MaxShellContextBytes)
		require.True(t, strings.HasSuffix(got.out.Output, "TAIL"))
		msgs := ag.Messages()
		last := msgs[len(msgs)-1]
		require.Equal(t, provider.RoleUser, last.Role)
		require.Equal(t, "true", last.Meta[session.ShellEscapeMetaKey])
		require.Equal(t, []provider.Content{provider.TextBlock{Text: got.out.Output}}, last.Content)
	case <-h.Ctx.Done():
		t.Fatal(h.Ctx.Err())
	}
}

func TestClosePersistsCancelledShellWithoutStartingQueuedInput(t *testing.T) {
	store := opsStore(t)
	ag := opsAgent(t, "m")
	flushed := make(chan []provider.Message, 1)
	store.EXPECT().FlushSession().Run(func() { flushed <- ag.Messages() }).Once()
	runner := sessionmocks.NewMockShellRunner(t)
	started := make(chan struct{})
	runner.EXPECT().RunShell(mock.Anything, "cmd", mock.Anything).RunAndReturn(func(ctx context.Context, _ string, progress func(string)) (core.ToolResult, error) {
		progress("partial output")
		close(started)
		<-ctx.Done()
		return core.ToolResult{Content: []provider.Content{provider.TextBlock{Text: "partial output"}}}, nil
	}).Once()
	builder := sessionmocks.NewMockAgentBuilder(t)
	builder.EXPECT().BuildAgent().Return(ag, "p", "m", nil).Once()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c := session.NewController(ctx, session.Deps{SessionStore: store, ShellRunner: runner, AgentBuilder: builder})
	defer func() { cancel(); <-c.Done() }()
	events, err := c.Subscribe(ctx, 0)
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { _, err := c.RunShell(ctx, "cmd"); done <- err }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	require.NoError(t, c.Submit(ctx, session.Input{Text: "queued", Mode: session.SubmitModeQueue}))
	require.NoError(t, c.Close(ctx, "test"))
	select {
	case err := <-done:
		require.ErrorIs(t, err, session.ErrClosed)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	var live strings.Builder
	var contextMessages int
	for ev := range events {
		if output, ok := ev.Data.(session.ShellOutputEvent); ok {
			require.Zero(t, contextMessages)
			live.WriteString(output.Chunk)
		}
		if msg, ok := ev.Agent.(core.EvUserMessage); ok && msg.Message.Meta[session.ShellEscapeMetaKey] == "true" {
			contextMessages++
		}
	}
	require.Equal(t, "partial output", live.String())
	require.Equal(t, 1, contextMessages)
	select {
	case msgs := <-flushed:
		require.Len(t, msgs, 2)
		require.Equal(t, "true", msgs[1].Meta[session.ShellEscapeMetaKey])
		require.Equal(t, []provider.Content{provider.TextBlock{Text: "partial output\n\n[cancelled]"}}, msgs[1].Content)
	default:
		t.Fatal("shell context was not flushed before close")
	}
	require.Len(t, ag.Messages(), 2, "queued input must not start")
}

func TestApplySettingsWebSearchPersistFailureKeepsSettingAndTools(t *testing.T) {
	settings := sessionmocks.NewMockSettingsStore(t)
	settings.EXPECT().SetWebSearchEnabled(false).Return(errors.New("disk full")).Once()
	refresh := sessionmocks.NewMockToolRefresher(t)
	web := true
	h := session.NewLane9Harness(t, session.Deps{SettingsStore: settings, ToolRefresher: refresh, WebSearchEnabled: &web}, opsAgent(t, "m"))
	off := false
	require.ErrorContains(t, h.C.ApplySettings(h.Ctx, session.SettingsPatch{WebSearchEnabled: &off}), "disk full")
	require.True(t, web)
}

// shellEvents runs one RunShell whose runner emits chunks, then returns the
// live output events published before the shell context message.
func shellEvents(t *testing.T, chunks []string) (session.ShellResult, []string) {
	t.Helper()
	store := opsStore(t)
	store.EXPECT().FlushSession().Once()
	runner := sessionmocks.NewMockShellRunner(t)
	runner.EXPECT().RunShell(mock.Anything, "cmd", mock.Anything).RunAndReturn(func(_ context.Context, _ string, progress func(string)) (core.ToolResult, error) {
		for _, c := range chunks {
			progress(c)
		}
		return core.ToolResult{Content: []provider.Content{provider.TextBlock{Text: "done"}}}, nil
	}).Once()
	h := session.NewLane9Harness(t, session.Deps{SessionStore: store, ShellRunner: runner}, opsAgent(t, "m"))
	events, err := h.C.Subscribe(h.Ctx, 0)
	require.NoError(t, err)
	type result struct {
		out session.ShellResult
		err error
	}
	done := make(chan result, 1)
	go func() { out, err := h.C.RunShell(h.Ctx, "cmd"); done <- result{out, err} }()
	var got []string
	for {
		select {
		case ev, ok := <-events:
			require.True(t, ok, "subscription closed (slow consumer)")
			switch ev.Kind {
			case session.EvShellOutput:
				got = append(got, ev.Data.(session.ShellOutputEvent).Chunk)
			case session.EvAgent:
				// The appended shell context follows all live output.
				select {
				case res := <-done:
					require.NoError(t, res.err)
					return res.out, got
				case <-h.Ctx.Done():
					t.Fatal(h.Ctx.Err())
				}
			}
		case <-h.Ctx.Done():
			t.Fatal(h.Ctx.Err())
		}
	}
}

// A multibyte rune split across progress calls is never published as
// invalid UTF-8, and nothing is lost.
func TestRunShellKeepsRunesWhole(t *testing.T) {
	euro := "€" // 3 bytes
	_, got := shellEvents(t, []string{"a" + euro[:1], euro[1:2], euro[2:] + "b", "c" + euro[:2], euro[2:]})
	for _, chunk := range got {
		require.True(t, utf8.ValidString(chunk), "chunk %q", chunk)
	}
	require.Equal(t, "a"+euro+"bc"+euro, strings.Join(got, ""))

	_, got = shellEvents(t, []string{"z" + euro[:2]})
	require.Equal(t, "z\uFFFD", strings.Join(got, ""), "a dangling partial rune ends as U+FFFD")
}

// Many tiny chunks arrive as the same text in order, all published before
// RunShell returns, without overflowing the subscriber buffer.
// (shell_stream_test.go covers the coalescing rule deterministically.)
func TestRunShellDeliversLiveOutputInOrder(t *testing.T) {
	var chunks []string
	var want strings.Builder
	for n := range 500 {
		line := fmt.Sprintf("line %d\n", n)
		chunks = append(chunks, line)
		want.WriteString(line)
	}
	_, got := shellEvents(t, chunks)
	require.Equal(t, want.String(), strings.Join(got, ""))
}

// The live output budget never splits a rune.
func TestRunShellLiveBudgetCutsAtRuneBoundary(t *testing.T) {
	big := strings.Repeat("x", session.MaxShellContextBytes-1) + "€tail"
	_, got := shellEvents(t, []string{big})
	joined := strings.Join(got, "")
	require.True(t, utf8.ValidString(joined))
	require.Equal(t, strings.Repeat("x", session.MaxShellContextBytes-1), joined)
}
