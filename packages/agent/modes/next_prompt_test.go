package modes

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/agent/session/sessiontest"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/tui"
	"github.com/stretchr/testify/mock"

	"github.com/stretchr/testify/require"
)

// Like the codemode setting tests, embed the unused base contract.
type nextPromptStoreRecorder struct {
	SettingsStore
	calls []bool
}

func (r *nextPromptStoreRecorder) SetNextPromptSuggestionsEnabled(enabled bool) error {
	r.calls = append(r.calls, enabled)
	return nil
}

func TestNextPromptSuggestionsSettingDefaultsEnabledAndToggles(t *testing.T) {
	store := &nextPromptStoreRecorder{}
	i := NewInteractive(InteractiveConfig{Terminal: &alertTestTerminal{}, SettingsStore: store})
	i.openSettingsDialog()
	var item *settingsItem
	for idx := range i.settingsDialog.items {
		if i.settingsDialog.items[idx].key == "next_prompt_suggestions_enabled" {
			item = &i.settingsDialog.items[idx]
			break
		}
	}
	require.NotNil(t, item, "next prompt suggestions setting should be listed")
	require.False(t, item.value, "next prompt suggestions should be disabled by default")

	i.ed.SetGhost("run the tests")
	require.Equal(t, "run the tests", i.ed.Ghost())
	i.applySettingToggle("next_prompt_suggestions_enabled", false)
	require.NotNil(t, i.cfg.NextPromptSuggestionsEnabled)
	require.False(t, *i.cfg.NextPromptSuggestionsEnabled)
	require.Empty(t, i.ed.Ghost(), "disabling must clear the shown suggestion")

	i.applySettingToggle("next_prompt_suggestions_enabled", true)
	require.True(t, *i.cfg.NextPromptSuggestionsEnabled)
	require.Equal(t, []bool{false, true}, store.calls)
}

// newPortNextPromptInteractive attaches an idle daemon session; tests feed
// turns through runNextPromptTurn and drain i.loopCalls themselves.
// nextPromptOn opts a test into the feature, which is off by default.
var nextPromptOn = true

func newPortNextPromptInteractive(t *testing.T, enabled *bool) (*Interactive, *sessiontest.Port, context.Context) {
	t.Helper()
	port := sessiontest.NewPort(t)
	port.MockStatePort.EXPECT().Snapshot(mock.Anything).Return(session.Snapshot{Info: session.Info{ID: "np", Run: session.RunStateIdle}, Seq: 1}, nil).Once()
	port.MockStatePort.EXPECT().Subscribe(mock.Anything, uint64(0x1)).Return(make(chan session.Event), nil).Once()
	i := NewInteractive(InteractiveConfig{Port: port, Terminal: &alertTestTerminal{}, CWD: t.TempDir(), NextPromptSuggestionsEnabled: enabled})
	i.rend = tui.NewRenderer(io.Discard)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	// Request goroutines derive from runCtx, so they end with the test.
	i.runCtx = ctx
	require.NoError(t, i.attachPort(ctx))
	return i, port, ctx
}

func runNextPromptTurn(ctx context.Context, i *Interactive, seq *uint64, queue []session.QueuedInput, end core.EvTurnEnd) {
	next := func() uint64 { *seq++; return *seq }
	i.handleSessionEvent(ctx, session.Event{Seq: next(), Kind: session.EvInfo, Data: session.InfoEvent{Info: session.Info{ID: "np", Run: session.RunStateRunning}}})
	i.handleSessionEvent(ctx, session.Event{Seq: next(), Kind: session.EvAgent, Agent: end})
	if queue != nil {
		i.handleSessionEvent(ctx, session.Event{Seq: next(), Kind: session.EvQueue, Data: session.QueueEvent{Queue: queue}})
	}
	i.handleSessionEvent(ctx, session.Event{Seq: next(), Kind: session.EvInfo, Data: session.InfoEvent{Info: session.Info{ID: "np", Run: session.RunStateIdle}}})
}

func drainLoopCall(t *testing.T, i *Interactive) {
	t.Helper()
	select {
	case fn := <-i.loopCalls:
		fn()
	case <-time.After(5 * time.Second):
		t.Fatal("no loop call delivered")
	}
}

func nextPromptInFlight(i *Interactive) bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.nextPromptCancel != nil
}

func TestNextPromptShownAfterCleanTurn(t *testing.T) {
	i, port, ctx := newPortNextPromptInteractive(t, &nextPromptOn)
	port.MockTurnPort.EXPECT().PredictNextPrompt(mock.Anything).Return("run the tests", nil).Once()
	var seq uint64 = 1
	runNextPromptTurn(ctx, i, &seq, nil, core.EvTurnEnd{Stop: provider.StopEnd})
	drainLoopCall(t, i)
	require.Equal(t, "run the tests", i.ed.Ghost())
	require.False(t, nextPromptInFlight(i))
}

func TestNextPromptNotRequested(t *testing.T) {
	disabled := false
	cases := map[string]struct {
		enabled *bool
		unset   bool
		end     core.EvTurnEnd
		queue   []session.QueuedInput
		draft   string
	}{
		"setting off":   {enabled: &disabled, end: core.EvTurnEnd{Stop: provider.StopEnd}},
		"setting unset": {unset: true, end: core.EvTurnEnd{Stop: provider.StopEnd}},
		"cancelled":     {end: core.EvTurnEnd{Stop: provider.StopAborted, Err: context.Canceled}},
		"aborted":       {end: core.EvTurnEnd{Stop: provider.StopAborted}},
		"length":        {end: core.EvTurnEnd{Stop: provider.StopLength}},
		"continue":      {end: core.EvTurnEnd{Stop: provider.StopContinue}},
		"error stop":    {end: core.EvTurnEnd{Stop: provider.StopError}},
		"errored":       {end: core.EvTurnEnd{Err: errors.New("boom")}},
		"queue pending": {end: core.EvTurnEnd{Stop: provider.StopEnd}, queue: []session.QueuedInput{{Input: session.Input{Text: "next"}}}},
		"input typed":   {end: core.EvTurnEnd{Stop: provider.StopEnd}, draft: "draft"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			// No PredictNextPrompt expectation: any call fails the mock.
			enabled := tc.enabled
			if enabled == nil && !tc.unset {
				enabled = &nextPromptOn
			}
			i, _, ctx := newPortNextPromptInteractive(t, enabled)
			i.ed.SetValue(tc.draft)
			var seq uint64 = 1
			runNextPromptTurn(ctx, i, &seq, tc.queue, tc.end)
			require.False(t, nextPromptInFlight(i))
			require.Empty(t, i.loopCalls)
		})
	}
}

// blockingPrediction makes PredictNextPrompt wait for cancellation and
// returns a channel closed once the request observed it.
func blockingPrediction(port *sessiontest.Port) chan struct{} {
	cancelled := make(chan struct{})
	port.MockTurnPort.EXPECT().PredictNextPrompt(mock.Anything).RunAndReturn(func(ctx context.Context) (string, error) {
		<-ctx.Done()
		close(cancelled)
		return "late", nil
	}).Once()
	return cancelled
}

func waitClosed(t *testing.T, ch chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s did not happen", what)
	}
}

func TestNextPromptResultSurvivesKeypress(t *testing.T) {
	i, port, ctx := newPortNextPromptInteractive(t, &nextPromptOn)
	release := make(chan struct{})
	port.MockTurnPort.EXPECT().PredictNextPrompt(mock.Anything).RunAndReturn(func(ctx context.Context) (string, error) {
		select {
		case <-release:
			return "late", ctx.Err()
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}).Once()
	var seq uint64 = 1
	runNextPromptTurn(ctx, i, &seq, nil, core.EvTurnEnd{Stop: provider.StopEnd})
	version := startedNextPrompt(t, i)
	i.handleKey(ctx, tui.Key{Kind: tui.KeyRune, Rune: 'x'})
	require.Equal(t, version, startedNextPrompt(t, i))
	close(release)
	drainLoopCall(t, i)
	require.Equal(t, "x", i.ed.Value())
	require.Empty(t, i.ed.Ghost())
	i.handleKey(ctx, tui.Key{Kind: tui.KeyBackspace})
	require.Equal(t, "late", i.ed.Ghost())
}

func TestNextPromptStaleAfterSubmit(t *testing.T) {
	i, port, ctx := newPortNextPromptInteractive(t, &nextPromptOn)
	cancelled := blockingPrediction(port)
	submitted := make(chan struct{})
	port.MockTurnPort.EXPECT().Submit(mock.Anything, mock.Anything).RunAndReturn(func(context.Context, session.Input) error { close(submitted); return nil }).Once()
	var seq uint64 = 1
	runNextPromptTurn(ctx, i, &seq, nil, core.EvTurnEnd{Stop: provider.StopEnd})
	i.mu.Lock()
	version := i.nextPromptVersion
	i.mu.Unlock()
	i.ed.SetGhost("shown")
	i.ed.SetValue("hello")
	i.handleKey(ctx, tui.Key{Kind: tui.KeyEnter})
	require.True(t, i.ed.IsEmpty())
	require.Empty(t, i.ed.Ghost(), "submission clears the ghost before any busy event")
	waitClosed(t, cancelled, "request cancellation")
	waitClosed(t, submitted, "submit")
	i.applyNextPrompt(version, "late")
	require.Empty(t, i.ed.Ghost())
}

func TestNextPromptUnknownRequestIsSilent(t *testing.T) {
	i, port, ctx := newPortNextPromptInteractive(t, &nextPromptOn)
	finished := make(chan struct{})
	i.nextPromptFinished = func() { close(finished) }
	port.MockTurnPort.EXPECT().PredictNextPrompt(mock.Anything).Return("", fmt.Errorf("predict: %w", session.ErrUnknownRequest)).Once()
	var seq uint64 = 1
	runNextPromptTurn(ctx, i, &seq, nil, core.EvTurnEnd{Stop: provider.StopEnd})
	waitClosed(t, finished, "prediction goroutine")
	require.Empty(t, i.loopCalls, "an error must not post a result")
	require.Empty(t, i.ed.Ghost())
	i.mu.Lock()
	defer i.mu.Unlock()
	require.Empty(t, i.statusErr)
	require.Empty(t, i.statusOK)
}

func TestNextPromptTabAcceptsWithoutSubmitting(t *testing.T) {
	// No Submit/ApplyProfile expectation: Tab must neither send nor cycle.
	i, _ := newPortProfileInteractive(t, profileInfo(1, map[int]session.QuickModelShortcut{1: profSol, 2: profGPT5}))
	i.ed.SetGhost("run the tests")
	profKey(i, tui.Key{Kind: tui.KeyTab})
	require.Equal(t, "run the tests", i.ed.Value())
	require.Empty(t, i.ed.Ghost())
	for range "run the tests" {
		profKey(i, tui.Key{Kind: tui.KeyBackspace})
	}
	require.Equal(t, "run the tests", i.ed.Ghost())
}

func TestNextPromptTabWithoutShownGhostCyclesProfile(t *testing.T) {
	i, port := newPortProfileInteractive(t, profileInfo(1, map[int]session.QuickModelShortcut{1: profSol, 2: profGPT5}))
	called := profExpectApply(port, 2, nil)
	i.ed.SetGhost("run the tests")
	// Typed text hides the ghost.
	i.ed.Insert("hello")
	require.Empty(t, i.ed.Ghost())
	profKey(i, tui.Key{Kind: tui.KeyTab})
	profWait(t, called, "ApplyProfile")
	require.Equal(t, "hello", i.ed.Value())
}

func TestNextPromptEscDismissesWithoutArmingTree(t *testing.T) {
	i, _, _, _ := newTreePortInteractive(t, t.TempDir(), "/workspace/next-prompt-esc", []provider.Message{{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "message"}}}})
	require.True(t, i.canArmSessionTreeEscape(), "precondition: a bare Escape could arm the tree gesture")
	i.ed.SetGhost("run the tests")
	i.handleKey(context.Background(), tui.Key{Kind: tui.KeyEsc})
	require.Empty(t, i.ed.Ghost())
	require.True(t, i.ed.IsEmpty())
	i.mu.Lock()
	defer i.mu.Unlock()
	require.False(t, i.doubleEscape.armed, "the dismissing Escape must not arm the session-tree gesture")
}

func TestNextPromptEscapeDismissDropsLateResult(t *testing.T) {
	i, port, ctx := newPortNextPromptInteractive(t, &nextPromptOn)
	cancelled := blockingPrediction(port)
	var seq uint64 = 1
	runNextPromptTurn(ctx, i, &seq, nil, core.EvTurnEnd{Stop: provider.StopEnd})
	version := startedNextPrompt(t, i)
	i.ed.SetGhost("shown")
	i.handleKey(ctx, tui.Key{Kind: tui.KeyEsc})
	waitClosed(t, cancelled, "request cancellation")
	i.applyNextPrompt(version, "late")
	require.Empty(t, i.ed.Ghost())
}

func TestNextPromptEnterDoesNotSubmitGhost(t *testing.T) {
	// No Submit expectation: Enter on the empty input must not send.
	i, _ := newPortProfileInteractive(t, profileInfo(1, nil))
	i.ed.SetGhost("run the tests")
	profKey(i, tui.Key{Kind: tui.KeyEnter})
	require.Equal(t, "run the tests", i.ed.Ghost())
	require.True(t, i.ed.IsEmpty())
}

func startedNextPrompt(t *testing.T, i *Interactive) uint64 {
	t.Helper()
	require.True(t, nextPromptInFlight(i))
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.nextPromptVersion
}

func TestNextPromptViewKeysKeepGhostAndRequest(t *testing.T) {
	i, port, ctx := newPortNextPromptInteractive(t, &nextPromptOn)
	// The request may not reach the port before the test ends.
	port.MockTurnPort.EXPECT().PredictNextPrompt(mock.Anything).RunAndReturn(func(ctx context.Context) (string, error) {
		<-ctx.Done()
		return "", ctx.Err()
	}).Maybe()
	var seq uint64 = 1
	runNextPromptTurn(ctx, i, &seq, nil, core.EvTurnEnd{Stop: provider.StopEnd})
	version := startedNextPrompt(t, i)
	i.ed.SetGhost("shown")
	for _, k := range []tui.Key{{Kind: tui.KeyPageUp}, {Kind: tui.KeyPageDown}, {Kind: tui.KeyMouseWheelUp}, {Kind: tui.KeyMouseWheelDown}, {Kind: tui.KeyCtrlO}} {
		i.handleKey(ctx, k)
		require.Equal(t, "shown", i.ed.Ghost(), "key %v dismissed the ghost", k.Kind)
		require.Equal(t, version, startedNextPrompt(t, i), "key %v invalidated the request", k.Kind)
	}
}

func TestNextPromptNewTurnDismissesGhost(t *testing.T) {
	for name, event := range map[string]session.Event{
		"turn start": {Kind: session.EvAgent, Agent: core.EvTurnStart{}},
		"busy info":  {Kind: session.EvInfo, Data: session.InfoEvent{Info: session.Info{ID: "np", Run: session.RunStateRunning}}},
	} {
		t.Run(name, func(t *testing.T) {
			i, port, ctx := newPortNextPromptInteractive(t, &nextPromptOn)
			cancelled := blockingPrediction(port)
			var seq uint64 = 1
			runNextPromptTurn(ctx, i, &seq, nil, core.EvTurnEnd{Stop: provider.StopEnd})
			version := startedNextPrompt(t, i)
			i.ed.SetGhost("shown")
			i.ed.SetValue("draft")
			event.Seq = seq + 1
			i.handleSessionEvent(ctx, event)
			waitClosed(t, cancelled, "request cancellation")
			i.ed.Clear()
			i.applyNextPrompt(version, "late")
			require.Empty(t, i.ed.Ghost())
			require.False(t, nextPromptInFlight(i))
		})
	}
}

func TestNextPromptSettingOffDropsLateResult(t *testing.T) {
	i, port, ctx := newPortNextPromptInteractive(t, &nextPromptOn)
	cancelled := blockingPrediction(port)
	var seq uint64 = 1
	runNextPromptTurn(ctx, i, &seq, nil, core.EvTurnEnd{Stop: provider.StopEnd})
	version := startedNextPrompt(t, i)
	i.ed.SetGhost("shown")
	i.ed.SetValue("draft")
	i.applySettingToggle("next_prompt_suggestions_enabled", false)
	i.ed.Clear()
	waitClosed(t, cancelled, "request cancellation")
	i.applyNextPrompt(version, "late")
	require.Empty(t, i.ed.Ghost())
}

func TestNextPromptLateResultDroppedWhileShellOrLoading(t *testing.T) {
	for name, set := range map[string]func(*Interactive){
		"shell":   func(i *Interactive) { i.shellRunning = true },
		"loading": func(i *Interactive) { i.sessionLoading = true },
	} {
		t.Run(name, func(t *testing.T) {
			i, port, ctx := newPortNextPromptInteractive(t, &nextPromptOn)
			release := make(chan struct{})
			port.MockTurnPort.EXPECT().PredictNextPrompt(mock.Anything).RunAndReturn(func(context.Context) (string, error) {
				<-release
				return "late", nil
			}).Once()
			var seq uint64 = 1
			runNextPromptTurn(ctx, i, &seq, nil, core.EvTurnEnd{Stop: provider.StopEnd})
			i.mu.Lock()
			set(i)
			i.mu.Unlock()
			close(release)
			drainLoopCall(t, i)
			require.Empty(t, i.ed.Ghost())
		})
	}
}

func TestNextPromptGhostRendersMuted(t *testing.T) {
	var out bytes.Buffer
	i := NewInteractive(InteractiveConfig{Theme: tui.Dark, Terminal: &alertTestTerminal{}})
	i.rend = tui.NewRenderer(&out)
	i.rend.Resize(80, 24)
	i.ed.SetGhost("run the tests")
	i.publishEditorView()
	i.redraw()
	require.Contains(t, out.String(), tui.Dark.FGColor(tui.Dark.Muted, "run the tests"))
}

func TestNextPromptRestoredAfterErasingDraft(t *testing.T) {
	i, _, ctx := newPortNextPromptInteractive(t, &nextPromptOn)
	i.ed.SetGhost("shown")
	i.handleKey(ctx, tui.Key{Kind: tui.KeyRune, Rune: 'x'})
	require.Empty(t, i.ed.Ghost())
	i.handleKey(ctx, tui.Key{Kind: tui.KeyBackspace})
	require.Equal(t, "shown", i.ed.Ghost())
}

func TestNextPromptEscapeClearsDraftThenDismissesBeforeTreeGesture(t *testing.T) {
	i, _, _, _ := newTreePortInteractive(t, t.TempDir(), "/workspace/next-prompt-esc-draft", []provider.Message{{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "message"}}}})
	i.ed.SetGhost("shown")
	ctx := context.Background()
	esc := tui.Key{Kind: tui.KeyEsc}
	i.handleKey(ctx, tui.Key{Kind: tui.KeyRune, Rune: 'x'})
	i.handleKey(ctx, esc)
	require.True(t, i.ed.IsEmpty())
	require.Equal(t, "shown", i.ed.Ghost())
	require.False(t, i.doubleEscape.armed)
	i.handleKey(ctx, esc)
	require.Empty(t, i.ed.Ghost())
	require.False(t, i.doubleEscape.armed, "dismissing Escape must not count toward the tree gesture")
	require.False(t, i.sessionTreeDialog.Active())
	i.handleKey(ctx, esc)
	require.True(t, i.doubleEscape.armed, "the next bare Escape starts a fresh gesture")
}

func TestNextPromptDismissedBySlashSubmit(t *testing.T) {
	for _, tc := range []struct {
		text    string
		session bool // not built in: the session may know a late extension command
	}{{"/he", false}, {"/unknown-next-prompt-command", true}} {
		t.Run(tc.text, func(t *testing.T) {
			i, port, ctx := newPortNextPromptInteractive(t, &nextPromptOn)
			asked := make(chan struct{})
			if tc.session {
				port.MockExtensionPort.EXPECT().InvokeExtensionCommand(mock.Anything, strings.TrimPrefix(tc.text, "/"), "").RunAndReturn(func(context.Context, string, string) error {
					close(asked)
					return nil
				}).Once()
			}
			i.ed.SetGhost("shown")
			i.ed.SetValue(tc.text)
			i.handleKey(ctx, tui.Key{Kind: tui.KeyEnter})
			require.True(t, i.ed.IsEmpty())
			require.Empty(t, i.ed.Ghost())
			if tc.session {
				waitClosed(t, asked, "InvokeExtensionCommand")
			}
		})
	}
}

func TestNextPromptDismissedByShellSubmit(t *testing.T) {
	i, port, ctx := newPortNextPromptInteractive(t, &nextPromptOn)
	cancelled := blockingPrediction(port)
	port.MockShellPort.EXPECT().RunShell(mock.Anything, "echo hello").Return(session.ShellResult{Output: "hello\n"}, nil).Once()
	var seq uint64 = 1
	runNextPromptTurn(ctx, i, &seq, nil, core.EvTurnEnd{Stop: provider.StopEnd})
	version := startedNextPrompt(t, i)
	i.ed.SetGhost("shown")
	i.ed.SetValue("!echo hello")
	i.handleKey(ctx, tui.Key{Kind: tui.KeyEnter})
	require.True(t, i.ed.IsEmpty())
	require.Empty(t, i.ed.Ghost())
	waitClosed(t, cancelled, "request cancellation")
	runLoopCall(t, i)
	shellContext(i)
	i.mu.Lock()
	statusOK, statusErr := i.statusOK, i.statusErr
	i.mu.Unlock()
	require.Equal(t, "shell command finished", statusOK)
	require.Empty(t, statusErr)
	i.applyNextPrompt(version, "late")
	require.Empty(t, i.ed.Ghost())
}

func TestNextPromptDismissedBySessionSwitch(t *testing.T) {
	i, port, ctx := newPortNextPromptInteractive(t, &nextPromptOn)
	cancelled := blockingPrediction(port)
	var seq uint64 = 1
	runNextPromptTurn(ctx, i, &seq, nil, core.EvTurnEnd{Stop: provider.StopEnd})
	version := startedNextPrompt(t, i)
	i.ed.SetGhost("shown")
	i.ed.SetValue("draft")
	i.applySessionResult(ctx, sessionResult{
		kind: sessionResultSwitch, gen: i.sessionGen, port: port, id: "other",
		snap: session.Snapshot{Info: session.Info{ID: "other", Run: session.RunStateIdle}},
	})
	waitClosed(t, cancelled, "request cancellation")
	require.Equal(t, "draft", i.ed.Value())
	i.ed.Clear()
	i.applyNextPrompt(version, "late")
	require.Empty(t, i.ed.Ghost())
}

func TestNextPromptHydrateDropsPreviousTurnEnd(t *testing.T) {
	i, _, ctx := newPortNextPromptInteractive(t, &nextPromptOn)
	i.handleSessionEvent(ctx, session.Event{Kind: session.EvAgent, Agent: core.EvTurnEnd{Stop: provider.StopEnd}})
	require.NotNil(t, i.portTurnEnd)
	i.mu.Lock()
	i.hydrateLocked(session.Snapshot{Info: session.Info{ID: "other", Run: session.RunStateRunning}})
	i.mu.Unlock()
	require.Nil(t, i.portTurnEnd)
	i.handleSessionEvent(ctx, session.Event{Kind: session.EvInfo, Data: session.InfoEvent{Info: session.Info{ID: "other", Run: session.RunStateIdle}}})
	require.False(t, nextPromptInFlight(i))
}

func TestNextPromptNotRequestedAfterToolCancellation(t *testing.T) {
	i, _, ctx := newPortNextPromptInteractive(t, &nextPromptOn)
	i.handleSessionEvent(ctx, session.Event{Kind: session.EvInfo, Data: session.InfoEvent{Info: session.Info{ID: "np", Run: session.RunStateRunning}}})
	i.handleSessionEvent(ctx, session.Event{Kind: session.EvAgent, Agent: core.EvTurnEnd{Stop: provider.StopToolUse}})
	// Cancellation during the tool emits Done, with no further step-end event.
	i.handleSessionEvent(ctx, session.Event{Kind: session.EvAgent, Agent: core.EvDone{}})
	i.handleSessionEvent(ctx, session.Event{Kind: session.EvInfo, Data: session.InfoEvent{Info: session.Info{ID: "np", Run: session.RunStateIdle}}})
	require.False(t, nextPromptInFlight(i))
}

func TestNextPromptFinderDismissesBeforeAttach(t *testing.T) {
	i, _, ctx := newPortNextPromptInteractive(t, &nextPromptOn)
	client := newMockSessionClient(t)
	i.client = client
	entered := make(chan struct{})
	release := make(chan struct{})
	client.EXPECT().Attach(mock.Anything, session.ID("other")).RunAndReturn(func(ctx context.Context, _ session.ID) (session.Port, error) {
		close(entered)
		select {
		case <-release:
			return nil, errors.New("attach failed")
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}).Once()
	i.ed.SetGhost("shown")
	plan := resumePlan{Live: true, LiveID: "other"}
	i.openFinderResume(plan)
	i.handleFinderResumeKey(tui.Key{Kind: tui.KeyEsc})
	require.Equal(t, "shown", i.ed.Ghost())
	i.finderExecuteResume(resumePlan{Live: true, LiveID: "np"}, resumeChoiceAttach)
	require.Equal(t, "shown", i.ed.Ghost())
	i.openFinderResume(plan)
	i.handleFinderResumeKey(tui.Key{Kind: tui.KeyEnter})
	require.Equal(t, "shown", i.ed.Ghost(), "keep the stored ghost until the target is resolved")
	require.False(t, i.handleNextPromptKey(tui.Key{Kind: tui.KeyTab}))
	require.Empty(t, i.ed.Value())
	drainLoopCall(t, i)
	waitClosed(t, entered, "attach started")
	require.Empty(t, i.ed.Ghost())
	require.Equal(t, session.ID("np"), i.SessionID())
	i.handleKey(ctx, tui.Key{Kind: tui.KeyTab})
	require.Empty(t, i.ed.Value())
	var seq uint64 = 1
	runNextPromptTurn(ctx, i, &seq, nil, core.EvTurnEnd{Stop: provider.StopEnd})
	require.False(t, nextPromptInFlight(i), "old session must not start a prediction during attach")
	close(release)
	res := awaitResumeResult(t, i)
	require.ErrorContains(t, res.err, "attach failed")
	i.applySessionResult(ctx, res)
	require.False(t, i.sessionLoading)
}

func TestNextPromptProgrammaticSubmitDismissesOnLoop(t *testing.T) {
	i, port, _ := newPortNextPromptInteractive(t, &nextPromptOn)
	submitted := make(chan struct{})
	port.MockTurnPort.EXPECT().Submit(mock.Anything, mock.Anything).RunAndReturn(func(context.Context, session.Input) error {
		close(submitted)
		return nil
	}).Once()
	i.ed.SetGhost("shown")
	i.publishEditorView()
	go i.Submit("programmatic prompt")
	waitClosed(t, submitted, "programmatic submit")
	require.Equal(t, "shown", i.ed.Ghost(), "submit worker must not edit the live buffer")
	require.Equal(t, "shown", i.edView.Ghost())
	i.flushNextPromptDismissal()
	require.Empty(t, i.ed.Ghost())
	require.Empty(t, i.edView.Ghost(), "a queued render must not see the old ghost")
}

func TestNextPromptPendingDismissalPreventsTabAcceptance(t *testing.T) {
	i, _, _ := newPortNextPromptInteractive(t, &nextPromptOn)
	i.ed.SetGhost("shown")
	i.flushNextPromptDismissal()
	// Model a submit arriving after the early handleKey flush.
	i.requestNextPromptDismissal()
	require.False(t, i.handleNextPromptKey(tui.Key{Kind: tui.KeyTab}))
	require.Empty(t, i.ed.Value())
	require.Empty(t, i.ed.Ghost())
}

func TestNextPromptRedrawSuppressesHiddenGhost(t *testing.T) {
	for _, reason := range []string{"dismiss pending", "switch pending"} {
		t.Run(reason, func(t *testing.T) {
			var out bytes.Buffer
			i := NewInteractive(InteractiveConfig{Theme: tui.Dark, Terminal: &alertTestTerminal{}})
			i.rend = tui.NewRenderer(&out)
			i.rend.Resize(80, 24)
			i.ed.SetGhost("ghost should not render")
			i.publishEditorView()
			if reason == "dismiss pending" {
				i.requestNextPromptDismissal()
			} else {
				i.sessionLoading = true
			}
			i.redraw()
			require.NotEmpty(t, out.String())
			require.NotContains(t, out.String(), "ghost should not render")
			require.Equal(t, "ghost should not render", i.edView.Ghost(), "redraw must not mutate the published editor")
		})
	}
}

func TestNextPromptResumeResolutionKeepsGhostOnFailureOrSameSession(t *testing.T) {
	for _, listErr := range []error{nil, errors.New("list failed")} {
		i, _, ctx := newPortNextPromptInteractive(t, &nextPromptOn)
		client := newMockSessionClient(t)
		i.client = client
		path := filepath.Join(i.cfg.CWD, "current.jsonl")
		client.EXPECT().List(mock.Anything).Return([]session.Info{{ID: "np", SessionPath: path}}, listErr).Once()
		i.ed.SetGhost("shown")
		i.portResumeSession(path, "")
		require.False(t, i.handleNextPromptKey(tui.Key{Kind: tui.KeyTab}))
		res := awaitResumeResult(t, i)
		require.ErrorIs(t, res.err, listErr)
		i.applySessionResult(ctx, res)
		require.False(t, i.sessionLoading)
		require.Equal(t, "shown", i.ed.Ghost())
		require.True(t, i.handleNextPromptKey(tui.Key{Kind: tui.KeyTab}))
		require.Equal(t, "shown", i.ed.Value())
	}
}
