package modes

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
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

func TestLatestFrameSchedulerKeepsNewestRequest(t *testing.T) {
	s := newLatestFrameScheduler()
	started := make(chan struct{})
	release := make(chan struct{})
	type renderedFrame struct {
		req     renderRequest
		version int64
	}
	frames := make(chan renderedFrame, 4)
	done := make(chan struct{})
	var startedOnce sync.Once
	var latestVersion atomic.Int64
	go func() {
		s.run(func(req renderRequest) {
			frames <- renderedFrame{req: req, version: latestVersion.Load()}
			startedOnce.Do(func() { close(started) })
			<-release
		})
		close(done)
	}()

	latestVersion.Store(1)
	if !s.request(false, false) {
		t.Fatal("initial render request was rejected")
	}
	first := <-frames
	<-started
	if first.req.clear {
		t.Fatal("ordinary request unexpectedly requested a clear")
	}
	for n := 0; n < 1000; n++ {
		latestVersion.Store(int64(n + 2))
		if !s.request(false, false) {
			t.Fatal("request rejected before shutdown")
		}
	}
	close(release)
	second := <-frames
	if second.req.clear {
		t.Fatal("coalesced ordinary request unexpectedly requested a clear")
	}
	if second.version != 1001 {
		t.Fatalf("renderer did not observe newest state: got version %d", second.version)
	}
	s.stop()
	<-done

	select {
	case <-frames:
		t.Fatal("scheduler retained more than one pending frame")
	default:
	}
}

func TestToolRenderRevisionsAreGloballyMonotonic(t *testing.T) {
	i := &Interactive{dirty: make(chan struct{}, 1), toolCalls: make(map[string]*tui.ToolCallView)}

	i.handleEventForPresentation(core.EvToolUseStart{ID: "alpha", Name: "edit"})
	alphaStart := i.toolCalls["alpha"].Revision
	i.handleEventForPresentation(core.EvToolUseArgs{ID: "alpha", Delta: `{"path":"alpha.go"}`})
	alphaArgs := i.toolCalls["alpha"].Revision
	i.handleEventForPresentation(core.EvToolUseStart{ID: "beta", Name: "edit"})
	betaStart := i.toolCalls["beta"].Revision
	i.handleEventForPresentation(core.EvToolUseArgs{ID: "beta", Delta: `{"path":"beta.go"}`})
	betaArgs := i.toolCalls["beta"].Revision

	if alphaStart >= alphaArgs || alphaArgs >= betaStart || betaStart >= betaArgs {
		t.Fatalf("tool revisions are not globally monotonic: alpha start=%d args=%d, beta start=%d args=%d",
			alphaStart, alphaArgs, betaStart, betaArgs)
	}
}

func TestToolEventBurstUsesThrottledInvalidationPath(t *testing.T) {
	scheduler := newLatestFrameScheduler()
	i := &Interactive{dirty: make(chan struct{}, 1), toolCalls: make(map[string]*tui.ToolCallView)}
	i.renderScheduler.Store(scheduler)

	i.handleEventForPresentation(core.EvToolUseStart{ID: "call", Name: "bash"})
	i.handleEventForPresentation(core.EvToolUseArgs{ID: "call", Delta: `{"command":"pwd"}`})
	i.handleEventForPresentation(core.EvToolUseEnd{ID: "call"})

	if got := len(scheduler.wake); got != 0 {
		t.Fatalf("tool events bypassed the main-loop redraw throttle: %d direct request", got)
	}
	select {
	case <-i.dirty:
	default:
		t.Fatal("tool events did not wake the throttled redraw path")
	}
	select {
	case <-i.dirty:
		t.Fatal("tool event burst queued more than one throttled redraw")
	default:
	}
}

func TestInteractiveChatSeparatesTranscriptAndLiveTools(t *testing.T) {
	port := sessiontest.NewPort(t)
	port.MockStatePort.EXPECT().Snapshot(mock.Anything).Return(session.Snapshot{
		Info: session.Info{ID: "render", Run: session.RunStateIdle}, Seq: 1,
		Messages: []provider.Message{
			{Role: provider.RoleAssistant, Content: []provider.Content{provider.ToolCallBlock{
				ID: "finished", Name: "bash", Arguments: json.RawMessage(`{"command":"printf finished"}`),
			}}},
			{Role: provider.RoleTool, Content: []provider.Content{provider.ToolResultBlock{
				CallID: "finished", Content: []provider.Content{provider.TextBlock{Text: "finished\n"}},
			}}},
		},
	}, nil).Once()
	port.MockStatePort.EXPECT().Subscribe(mock.Anything, uint64(1)).Return(make(chan session.Event), nil).Once()
	i := NewInteractive(InteractiveConfig{Port: port, Theme: tui.Dark})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.NoError(t, i.attachPort(ctx))

	i.mu.Lock()
	i.busy = true
	i.toolOrder = []string{"live"}
	i.toolCalls["live"] = &tui.ToolCallView{
		ID: "live", Name: "bash", Args: "printf live", RawJSONBuf: `{"command":"printf live"}`,
		Result: "live\n", Done: true,
	}
	rows := i.buildChatLocked(80)
	// The finished call must come from the attached transcript, while only
	// the distinct live call is supplied by the overlay.
	if len(i.view.Messages) != 2 || len(i.view.ToolCalls) != 1 || i.view.ToolCalls[0].ID != "live" {
		i.mu.Unlock()
		t.Fatalf("boundary fixture is not transcript + live: messages=%d tools=%#v", len(i.view.Messages), i.view.ToolCalls)
	}
	i.mu.Unlock()

	var headers []int
	for idx, row := range rows {
		plain := stripANSIBytes(row)
		if strings.Contains(plain, "▌ bash printf") {
			headers = append(headers, idx)
		}
	}
	if len(headers) != 2 || rows[headers[1]-1] != "" || rows[headers[1]-2] == "" {
		t.Fatalf("transcript/live tools do not have exactly one blank between them:\n%s", strings.Join(rows, "\n"))
	}
	// buildChatLocked intentionally trims its final blank because the
	// bottom-region assembly owns the blank above the status bar.
	if rows[len(rows)-1] == "" {
		t.Fatalf("main-screen assembly retained a duplicate final blank:\n%s", strings.Join(rows, "\n"))
	}
}

func TestStableChatCacheTracksViewInvalidation(t *testing.T) {
	i := &Interactive{
		view: &tui.View{
			Theme: tui.Dark,
			Messages: []provider.Message{{
				Role:    provider.RoleUser,
				Content: []provider.Content{provider.TextBlock{Text: "cache theme"}},
			}},
			MessagesRevision: 1,
		},
	}

	i.mu.Lock()
	before := strings.Join(i.stableChatRowsLocked(80), "\n")
	i.view.Theme = tui.Light
	i.view.InvalidateRenderCache()
	after := strings.Join(i.stableChatRowsLocked(80), "\n")
	i.mu.Unlock()

	if before == after {
		t.Fatal("stable chat cache reused rows after a theme invalidation")
	}
}

func TestStableChatCacheRevealsMessageAfterStreamFlush(t *testing.T) {
	const finalText = "final message revealed after paced flush"

	port := sessiontest.NewPort(t)
	port.MockStatePort.EXPECT().Snapshot(mock.Anything).Return(session.Snapshot{
		Info: session.Info{ID: "render", Run: session.RunStateIdle},
		Seq:  1,
		Messages: []provider.Message{{
			Role:    provider.RoleUser,
			Content: []provider.Content{provider.TextBlock{Text: "prompt"}},
		}},
	}, nil).Once()
	port.MockStatePort.EXPECT().Subscribe(mock.Anything, uint64(1)).Return(make(chan session.Event), nil).Once()
	i := NewInteractive(InteractiveConfig{Port: port})
	i.renderOutsideLock = true
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.NoError(t, i.attachPort(ctx))

	i.mu.Lock()
	i.startStreamLocked()
	i.stream.Push(finalText)
	i.stream.Finish()
	i.mu.Unlock()
	// The daemon publishes the finished reply while the pacer is still busy.
	i.mu.Lock()
	i.applyPortAgentTranscriptLocked(core.EvAssistantMessage{Message: provider.Message{
		Role:    provider.RoleAssistant,
		Content: []provider.Content{provider.TextBlock{Text: finalText}},
	}})
	i.mu.Unlock()

	i.mu.Lock()
	before := strings.Join(i.cachedChatLocked(80), "\n")
	for i.stream.Active() {
		i.stream.Tick()
	}
	after := strings.Join(i.cachedChatLocked(80), "\n")
	i.mu.Unlock()

	if strings.Contains(before, finalText) {
		t.Fatal("stable cache revealed the final message while stream flush was pending")
	}
	if !strings.Contains(after, finalText) {
		t.Fatal("stable cache did not reveal the final message after stream flush")
	}
}

func TestInteractiveToolProgressStormDoesNotInvalidate(t *testing.T) {
	i := &Interactive{dirty: make(chan struct{}, 1), toolCalls: make(map[string]*tui.ToolCallView)}
	i.handleEventForPresentation(core.EvToolUseStart{ID: "storm", Name: "bash"})
	select {
	case <-i.dirty:
	default:
		t.Fatal("tool start did not invalidate the presentation")
	}

	const progressEvents = 4096
	for n := 0; n < progressEvents; n++ {
		i.handleEventForPresentation(core.EvToolProgress{
			ID:   "storm",
			Text: strings.Repeat("progress payload ", 256),
		})
	}
	select {
	case <-i.dirty:
		t.Fatal("invisible progress created presentation invalidation")
	default:
	}

	result := strings.Repeat("completed tool output\n", 256)
	i.handleEventForPresentation(core.EvToolResult{
		ID: "storm",
		Result: core.ToolResult{Content: []provider.Content{
			provider.TextBlock{Text: result},
		}},
	})
	select {
	case <-i.dirty:
	default:
		t.Fatal("completed tool result did not invalidate the presentation")
	}
	if got := i.toolCalls["storm"].Result; got != result {
		t.Fatalf("completed tool result was not retained: got %d bytes", len(got))
	}
	if got := i.toolCalls["storm"].Revision; got != 2 {
		t.Fatalf("completed tool result revision: got %d, want 2", got)
	}

	view := &tui.View{Theme: tui.Dark, ExpandAll: false, ToolCalls: []tui.ToolCallView{*i.toolCalls["storm"]}}
	rows := view.BuildLive(80)
	if len(rows) == 0 {
		t.Fatal("completed tool result produced no live frame rows")
	}
}

func TestInteractiveNestedToolActivity(t *testing.T) {
	now := time.Unix(100, 0)
	i := &Interactive{dirty: make(chan struct{}, 1), toolCalls: make(map[string]*tui.ToolCallView), clock: func() time.Time { return now }}
	i.handleEvent(core.EvToolCall{ID: "p", Name: "codemode"})
	i.handleEvent(core.EvToolExecutionStarted{ID: "p", Name: "codemode"})
	now = now.Add(2 * time.Second)
	i.handleEvent(core.EvNestedToolStarted{ID: "p/1", ParentID: "p", Name: "bash", Args: json.RawMessage(`{"command":"make"}`)})
	tc := i.toolCalls["p"]
	require.Equal(t, []provider.ToolStep{{Name: "bash", Target: "make"}}, tc.Running)
	now = now.Add(3 * time.Second)
	view := timedToolView(*tc, now)
	require.Equal(t, 5*time.Second, view.Elapsed)
	require.Equal(t, []time.Duration{3 * time.Second}, view.RunningElapsed)

	step := provider.ToolStep{Name: "bash", Target: "make", IsError: true, Output: "FAIL"}
	i.handleEvent(core.EvNestedToolResult{ID: "p/1", ParentID: "p", Name: "bash", IsError: true, Step: &step})
	require.Empty(t, tc.Running)
	require.Equal(t, []provider.ToolStep{step}, tc.Activity.Steps)

	final := &provider.ToolActivity{Steps: []provider.ToolStep{step}, Error: "boom"}
	i.handleEvent(core.EvToolResult{ID: "p", Result: core.ToolResult{Activity: final, Content: []provider.Content{provider.TextBlock{Text: "real result"}}}})
	require.Equal(t, "real result", tc.Result)
	require.Same(t, final, tc.Activity)
	require.Empty(t, i.nestedTools)
	require.Zero(t, timedToolView(*tc, now).Elapsed)
}

func TestActivityNestedResultsDoNotCompleteParent(t *testing.T) {
	var a agentActivity
	a.apply(core.EvToolCall{ID: "p", Name: "parent"})
	a.apply(core.EvToolExecutionStarted{ID: "p", Name: "parent"})
	a.apply(core.EvNestedToolStarted{ID: "p/1", ParentID: "p", Name: "child"})
	a.apply(core.EvNestedToolResult{ID: "p/1", ParentID: "p", Name: "child"})
	require.Equal(t, activityRunningTool, a.kind)
	require.Equal(t, map[string]string{"p": "parent"}, a.pendingToolCalls)
}

func TestInteractiveHydrateNestedCalls(t *testing.T) {
	i := NewInteractive(InteractiveConfig{})
	i.mu.Lock()
	defer i.mu.Unlock()
	calls := []session.NestedCall{
		{ID: "a", Name: "read", ArgsSummary: "a.go", Done: true, Step: &provider.ToolStep{Name: "read", Target: "a.go"}},
		{ID: "b", Name: "bash", ArgsSummary: "make"},
	}
	i.hydrateLocked(session.Snapshot{Live: session.LiveTurn{Tools: []session.LiveTool{{ID: "p", Name: "codemode", State: "running", Calls: calls}}}})
	require.Equal(t, []provider.ToolStep{{Name: "read", Target: "a.go"}}, i.toolCalls["p"].Activity.Steps)
	require.Equal(t, []provider.ToolStep{{Name: "bash", Target: "make"}}, i.toolCalls["p"].Running)

	final := &provider.ToolActivity{Steps: []provider.ToolStep{{Name: "read"}}}
	i.hydrateLocked(session.Snapshot{Live: session.LiveTurn{Tools: []session.LiveTool{{ID: "p", Name: "codemode", State: "done", Calls: calls, Result: &core.ToolResult{Activity: final, Content: []provider.Content{provider.TextBlock{Text: "out"}}}}}}})
	require.Equal(t, "out", i.toolCalls["p"].Result)
	require.Same(t, final, i.toolCalls["p"].Activity)
	require.Empty(t, i.toolCalls["p"].Running)
}
