package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/bnema/zut/packages/agent/tools"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/provider/providermocks"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func turnSeams(t *testing.T, c *Controller, ctx context.Context) {
	t.Helper()
	compact := newMockcompactSeam(t)
	compact.EXPECT().compacting().Return(false).Maybe()
	compact.EXPECT().maybeAutoCompact(mock.Anything).Return(false).Maybe()
	goal := newMockgoalSeam(t)
	goal.EXPECT().goalBeforeTurn(mock.Anything).Return().Maybe()
	goal.EXPECT().goalAfterTurn(mock.Anything).Return().Maybe()
	goal.EXPECT().goalOnAbort().Return().Maybe()
	confirm := newMockconfirmSeam(t)
	confirm.EXPECT().denyAllPending("turn cancelled").Return().Maybe()
	require.NoError(t, c.call(ctx, func() { c.compactSeam = compact; c.goalSeam = goal; c.confirmSeam = confirm }))
}
func TestTurnStreamAndQueue(t *testing.T) {
	c, ctx := newTestController(t)
	turnSeams(t, c, ctx)
	residents := newMockresidentSeam(t)
	residents.EXPECT().residentsRunStarted().Return().Twice()
	residents.EXPECT().residentsRunEnded().Return().Twice()
	residents.EXPECT().residentSummaries().Return(nil).Maybe()
	residents.EXPECT().residentsUndelivered().Return(false).Maybe()
	residents.EXPECT().residentsRunning().Return(false).Maybe()
	require.NoError(t, c.call(ctx, func() { c.residentSeam = residents }))

	client := providermocks.NewMockClient(t)
	client.EXPECT().Name().Return("test").Maybe()
	first := make(chan provider.Event, 8)
	second := make(chan provider.Event, 8)
	started := make(chan struct{}, 2)
	count := 0
	client.EXPECT().Stream(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req provider.Request) (<-chan provider.Event, error) {
		count++
		started <- struct{}{}
		if count == 1 {
			return first, nil
		}
		return second, nil
	}).Twice()
	ag := core.NewAgent(client, "test", "", nil)
	require.NoError(t, c.call(ctx, func() { c.turn.agent = ag }))
	clientCtx, cancel := context.WithCancel(ctx)
	require.NoError(t, c.Submit(clientCtx, Input{Text: "first"}))
	cancel()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	require.NoError(t, c.Submit(ctx, Input{Text: "second", Mode: "queue"}))
	snap, err := c.Snapshot(ctx)
	require.NoError(t, err)
	require.Len(t, snap.Queue, 1)
	first <- provider.EventTextDelta{Delta: "hel"}
	first <- provider.EventTextDelta{Delta: "lo"}
	first <- provider.EventUsage{Usage: provider.Usage{InputTokens: 12, OutputTokens: 2}}
	first <- provider.EventDone{Stop: provider.StopEnd, Message: provider.Message{Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: "hello"}}}}
	close(first)
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	snap, err = c.Snapshot(ctx)
	require.NoError(t, err)
	events, err := c.Subscribe(ctx, snap.Seq)
	require.NoError(t, err)
	second <- provider.EventTextDelta{Delta: "world"}
	second <- provider.EventDone{Stop: provider.StopEnd, Message: provider.Message{Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: "world"}}}}
	close(second)
	seq := snap.Seq
	done := false
	for !done {
		select {
		case e := <-events:
			seq++
			require.Equal(t, seq, e.Seq)
			if e.Kind == EvInfo && e.Data.(InfoEvent).Info.Run == RunStateIdle {
				done = true
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	snap, err = c.Snapshot(ctx)
	require.NoError(t, err)
	require.Empty(t, snap.Queue)
	require.Empty(t, snap.Live.AssistantText, "idle snapshot has no live turn")
	require.Empty(t, snap.Live.Tools)
	last := snap.Messages[len(snap.Messages)-1]
	require.Equal(t, "world", last.Content[0].(provider.TextBlock).Text)
	require.Equal(t, 12, snap.Info.ContextUsed)
}
func TestTurnQueueEditingAndAbort(t *testing.T) {
	c, ctx := newTestController(t)
	turnSeams(t, c, ctx)
	require.NoError(t, c.call(ctx, func() { c.turn.busy = true }))
	require.NoError(t, c.Submit(ctx, Input{Text: "a"}))
	require.NoError(t, c.Submit(ctx, Input{Text: "b"}))
	snap, err := c.Snapshot(ctx)
	require.NoError(t, err)
	require.Len(t, snap.Queue, 2)
	require.NoError(t, c.CancelQueued(ctx, snap.Queue[0].ID))
	in, err := c.SlideBackQueued(ctx)
	require.NoError(t, err)
	require.Equal(t, "b", in.Text)
	_, err = c.SlideBackQueued(ctx)
	require.ErrorIs(t, err, ErrUnknownRequest)
	require.NoError(t, c.Abort(ctx))
}
func TestTurnToolProjection(t *testing.T) {
	c, ctx := newTestController(t)
	require.NoError(t, c.call(ctx, func() {
		for _, e := range []core.AgentEvent{core.EvToolUseStart{ID: "x", Name: "bash"}, core.EvToolUseArgs{ID: "x", Delta: `{}`}, core.EvToolUseEnd{ID: "x"}, core.EvToolCall{ID: "x", Name: "bash", Args: []byte(`{}`)}, core.EvToolExecutionStarted{ID: "x", Name: "bash"}, core.EvToolProgress{ID: "x", Text: "ok"}, core.EvToolResult{ID: "x", Result: core.ToolResult{}}} {
			c.applyAgentEvent(e)
		}
	}))
	snap, err := c.Snapshot(ctx)
	require.NoError(t, err)
	require.Len(t, snap.Live.Tools, 1)
	require.Equal(t, "done", snap.Live.Tools[0].State)
	require.Equal(t, "ok", snap.Live.Tools[0].Progress)
}

func TestTurnSnapshotDropsPartialToolArgs(t *testing.T) {
	c, ctx := newTestController(t)
	require.NoError(t, c.call(ctx, func() {
		c.applyAgentEvent(core.EvToolUseStart{ID: "empty", Name: "bash"})
		c.applyAgentEvent(core.EvToolUseStart{ID: "x", Name: "bash"})
		c.applyAgentEvent(core.EvToolUseArgs{ID: "x", Delta: `{"command":"ls`})
	}))
	snap, err := c.Snapshot(ctx)
	require.NoError(t, err)
	require.Len(t, snap.Live.Tools, 2)
	for _, tool := range snap.Live.Tools {
		require.Nil(t, tool.Args, tool.ID)
	}
	require.Empty(t, snap.Live.Tools[0].ArgsPartial)
	require.Equal(t, `{"command":"ls`, snap.Live.Tools[1].ArgsPartial)
	_, err = json.Marshal(snap)
	require.NoError(t, err)
	require.NoError(t, c.call(ctx, func() {
		require.Equal(t, `{"command":"ls`, string(c.tool("x").Args), "internal buffer must keep accumulating")
		c.applyAgentEvent(core.EvToolUseArgs{ID: "x", Delta: `"}`})
	}))
	snap, err = c.Snapshot(ctx)
	require.NoError(t, err)
	require.JSONEq(t, `{"command":"ls"}`, string(snap.Live.Tools[1].Args))
	require.Empty(t, snap.Live.Tools[1].ArgsPartial)
}

func TestTurnSteerAndCancelProvider(t *testing.T) {
	c, ctx := newTestController(t)
	turnSeams(t, c, ctx)
	client := providermocks.NewMockClient(t)
	client.EXPECT().Name().Return("test").Maybe()
	started := make(chan context.Context, 1)
	client.EXPECT().Stream(mock.Anything, mock.Anything).RunAndReturn(func(run context.Context, _ provider.Request) (<-chan provider.Event, error) {
		started <- run
		return make(chan provider.Event), nil
	}).Once()
	ag := core.NewAgent(client, "test", "", nil)
	require.NoError(t, c.call(ctx, func() { c.turn.agent = ag }))
	require.NoError(t, c.Submit(ctx, Input{Text: "run"}))
	var run context.Context
	select {
	case run = <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	require.NoError(t, c.Submit(ctx, Input{Text: "steer", Mode: "steer", HostEvent: true}))
	pending := ag.PendingQueuedMessages()
	require.Len(t, pending, 1)
	require.True(t, pending[0].HostEvent)
	events, err := c.Subscribe(ctx, 0)
	require.NoError(t, err)
	require.NoError(t, c.Abort(ctx))
	select {
	case <-run.Done():
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	for {
		select {
		case e := <-events:
			if e.Kind == EvInfo && e.Data.(InfoEvent).Info.Run == RunStateIdle {
				return
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
}

func TestTurnAgentReplay(t *testing.T) {
	c, ctx := newTestController(t)
	require.NoError(t, c.call(ctx, func() {
		c.applyAgentEvent(core.EvTextDelta{Delta: "a"})
		c.applyAgentEvent(core.EvTextDelta{Delta: "b"})
	}))
	snap, err := c.Snapshot(ctx)
	require.NoError(t, err)
	ch, err := c.Subscribe(ctx, 0)
	require.NoError(t, err)
	var text string
	for seq := uint64(1); seq <= snap.Seq; seq++ {
		select {
		case e := <-ch:
			require.Equal(t, seq, e.Seq)
			if e.Kind == EvAgent {
				text += e.Agent.(core.EvTextDelta).Delta
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	require.Equal(t, "ab", text)
}

func TestTurnAbortExecutingTool(t *testing.T) {
	c, ctx := newTestController(t)
	turnSeams(t, c, ctx)
	client := providermocks.NewMockClient(t)
	client.EXPECT().Name().Return("test").Maybe()
	stream := make(chan provider.Event, 1)
	stream <- provider.EventDone{Stop: provider.StopToolUse, Message: provider.Message{Role: provider.RoleAssistant, Content: []provider.Content{provider.ToolCallBlock{ID: "bash1", Name: "bash", Arguments: []byte(`{"command":"printf 'executing\\n'; sleep 5","timeout":6}`)}}}}
	close(stream)
	client.EXPECT().Stream(mock.Anything, mock.Anything).Return((<-chan provider.Event)(stream), nil).Once()
	ag := core.NewAgent(client, "test", "", core.NewRegistry(&tools.BashTool{CWD: t.TempDir(), Env: os.Environ()}))
	require.NoError(t, c.call(ctx, func() { c.turn.agent = ag }))
	events, err := c.Subscribe(ctx, 0)
	require.NoError(t, err)
	require.NoError(t, c.Submit(ctx, Input{Text: "run tool"}))
	for {
		select {
		case e := <-events:
			if p, ok := e.Agent.(core.EvToolProgress); ok && p.Text != "" {
				goto executing
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
executing:
	require.NoError(t, c.Abort(ctx))
	result := false
	for {
		select {
		case e := <-events:
			if _, ok := e.Agent.(core.EvToolResult); ok {
				result = true
			}
			if e.Kind == EvInfo && e.Data.(InfoEvent).Info.Run == RunStateIdle {
				require.True(t, result, "tool result must precede idle")
				return
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
}

func TestTurnFollowUpErrorPolicy(t *testing.T) {
	for _, tc := range []struct {
		name               string
		err                error
		cancel             bool
		wantUser, wantHost bool
	}{
		{name: "success", wantUser: true, wantHost: true},
		{name: "provider_error", err: errors.New("provider failed"), wantHost: true},
		{name: "cancelled", cancel: true},
		{name: "repetition", err: core.ErrRepetitiveLoop, wantUser: true, wantHost: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, ctx := newTestController(t)
			turnSeams(t, c, ctx)
			ag := core.NewAgent(nil, "test", "", nil)
			// Prevent follow-up execution while inspecting the selected input and queues.
			compact := newMockcompactSeam(t)
			compact.EXPECT().compacting().Return(false).Maybe()
			var selected Input
			compact.EXPECT().maybeAutoCompact(mock.Anything).RunAndReturn(func(in Input) bool { selected = in; return true }).Maybe()
			require.NoError(t, c.call(ctx, func() {
				c.compactSeam = compact
				c.turn.agent = ag
				c.turn.busy = true
				c.enqueue(Input{Text: "scheduled", Origin: "scheduler"})
				c.enqueue(Input{Text: "user", Origin: "user"})
				ag.QueuePrompt(core.QueuedMessage{Text: "host", HostEvent: true})
				run, cancel := context.WithCancel(ctx)
				defer cancel()
				if tc.cancel {
					cancel()
				}
				c.finishTurn(run, tc.err)
			}))
			if tc.wantUser {
				require.Equal(t, "user", selected.Text)
			} else {
				require.Equal(t, "scheduled", selected.Text)
			}
			require.Equal(t, tc.wantHost, ag.QueuedMessageCount() > 0)
		})
	}
}

func TestTurnQueuedHostProvenance(t *testing.T) {
	c, ctx := newTestController(t)
	turnSeams(t, c, ctx)
	client := providermocks.NewMockClient(t)
	client.EXPECT().Name().Return("test").Maybe()
	response := make(chan provider.Event, 2)
	response <- provider.EventTextDelta{Delta: "received"}
	response <- provider.EventDone{Stop: provider.StopEnd, Message: provider.Message{Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: "received"}}}}
	close(response)
	client.EXPECT().Stream(mock.Anything, mock.Anything).Return((<-chan provider.Event)(response), nil).Once()
	ag := core.NewAgent(client, "test", "", nil)
	require.NoError(t, c.call(ctx, func() { c.turn.agent = ag }))
	events, err := c.Subscribe(ctx, 0)
	require.NoError(t, err)
	require.NoError(t, c.Submit(ctx, Input{Text: "host report", HostEvent: true, Origin: "resident"}))
	for {
		select {
		case e := <-events:
			if e.Kind == EvInfo && e.Data.(InfoEvent).Info.Run == RunStateIdle {
				messages := ag.Messages()
				require.GreaterOrEqual(t, len(messages), 2)
				require.Equal(t, "host report", messages[0].Content[0].(provider.TextBlock).Text)
				require.Equal(t, "received", messages[len(messages)-1].Content[0].(provider.TextBlock).Text)
				return
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
}

func TestTurnAgentOwnership(t *testing.T) {
	c, ctx := newTestController(t)
	first := core.NewAgent(nil, "first", "", nil)
	second := core.NewAgent(nil, "second", "", nil)
	require.NoError(t, c.call(ctx, func() {
		require.Nil(t, c.currentAgent(), "missing builder must not manufacture an agent")
		require.NoError(t, c.setAgent(first))
		require.Same(t, first, c.currentAgent(), "cached agent must not need a builder")
		c.turn.busy = true
		require.ErrorIs(t, c.setAgent(second), ErrBusy)
		require.Same(t, first, c.currentAgent())
		c.turn.busy = false
		require.NoError(t, c.setAgent(second))
		require.Same(t, second, c.currentAgent())
		require.NoError(t, c.setAgent(nil))
		require.Nil(t, c.currentAgent())
	}))
}

func TestTurnGoalHiddenBeforePrompt(t *testing.T) {
	c, ctx := newTestController(t)
	turnSeams(t, c, ctx)
	goal := newMockgoalSeam(t)
	goal.EXPECT().goalBeforeTurn(mock.Anything).RunAndReturn(func(in *Input) {
		in.Hidden = append(in.Hidden, provider.Message{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "hidden reassessment"}}, Meta: map[string]string{"goal_interrupt_reassess": "true"}})
	}).Once()
	goal.EXPECT().goalAfterTurn(mock.Anything).Return().Once()
	client := providermocks.NewMockClient(t)
	client.EXPECT().Name().Return("test").Maybe()
	response := make(chan provider.Event, 2)
	response <- provider.EventTextDelta{Delta: "answer"}
	response <- provider.EventDone{Stop: provider.StopEnd, Message: provider.Message{Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: "answer"}}}}
	close(response)
	client.EXPECT().Stream(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req provider.Request) (<-chan provider.Event, error) {
		require.GreaterOrEqual(t, len(req.Messages), 2)
		require.Equal(t, "hidden reassessment", req.Messages[0].Content[len(req.Messages[0].Content)-1].(provider.TextBlock).Text)
		require.Equal(t, "true", req.Messages[0].Meta["goal_interrupt_reassess"])
		require.Equal(t, "visible prompt", req.Messages[1].Content[len(req.Messages[1].Content)-1].(provider.TextBlock).Text)
		return response, nil
	}).Once()
	ag := core.NewAgent(client, "test", "", nil)
	require.NoError(t, c.call(ctx, func() { c.turn.agent = ag; c.goalSeam = goal }))
	events, err := c.Subscribe(ctx, 0)
	require.NoError(t, err)
	require.NoError(t, c.Submit(ctx, Input{Text: "visible prompt"}))
	for {
		select {
		case e := <-events:
			if e.Kind == EvInfo && e.Data.(InfoEvent).Info.Run == RunStateIdle {
				// Barrier includes goalAfterTurn, which follows idle publication.
				require.NoError(t, c.call(ctx, func() {}))
				return
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
}

func TestTurnCallbacksReentrantAndOrdered(t *testing.T) {
	c, ctx := newTestController(t)
	q := c.newTurnCallbacks()
	require.NoError(t, c.call(ctx, func() {
		q.push(func() { c.applyAgentEvent(core.EvTextDelta{Delta: "one"}) })
		q.push(func() { c.applyAgentEvent(core.EvTextDelta{Delta: "two"}) })
		q.push(func() { close(q.finished) })
	}))
	select {
	case <-q.finished:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	snap, err := c.Snapshot(ctx)
	require.NoError(t, err)
	require.Equal(t, "onetwo", snap.Live.AssistantText)
}

func TestTurnCallbacksBoundedBurst(t *testing.T) {
	c, ctx := newTestController(t)
	gate := make(chan struct{})
	require.NoError(t, c.post(ctx, func() { <-gate }))
	q := c.newTurnCallbacks()
	var want strings.Builder
	maxPending := 0
	for i := 0; i < 10000; i++ {
		d := fmt.Sprint(i%10, ",")
		want.WriteString(d)
		q.pushEvent(core.EvTextDelta{Delta: d})
		q.mu.Lock()
		maxPending = max(maxPending, len(q.pending))
		q.mu.Unlock()
	}
	require.LessOrEqual(t, maxPending, callbackMergeThreshold+1)
	q.push(func() { close(q.finished) })
	close(gate)
	select {
	case <-q.finished:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	snap, err := c.Snapshot(ctx)
	require.NoError(t, err)
	require.Equal(t, want.String(), snap.Live.AssistantText)
}

func TestTurnInfoOnlyOnProjectionChange(t *testing.T) {
	c, ctx := newTestController(t)
	before, err := c.Snapshot(ctx)
	require.NoError(t, err)
	require.NoError(t, c.call(ctx, func() {
		for i := 0; i < 1000; i++ {
			c.applyAgentEvent(core.EvTextDelta{Delta: "x"})
		}
		c.applyAgentEvent(core.EvUsage{Usage: provider.Usage{InputTokens: 3}})
	}))
	snap, err := c.Snapshot(ctx)
	require.NoError(t, err)
	events, err := c.Subscribe(ctx, before.Seq)
	require.NoError(t, err)
	infos := 0
	for seq := before.Seq; seq < snap.Seq; seq++ {
		if (<-events).Kind == EvInfo {
			infos++
		}
	}
	require.Equal(t, 2, infos, "streaming start and usage only")
}

func idleWithQueue(t *testing.T, c *Controller, ctx context.Context, items ...Input) {
	t.Helper()
	require.NoError(t, c.call(ctx, func() {
		c.turn.busy = true
		for _, in := range items {
			c.enqueue(in)
		}
	}))
}

func TestTurnQueuedStartFailureRestoresItem(t *testing.T) {
	c, ctx := newTestController(t)
	turnSeams(t, c, ctx)
	// No agent and no builder: ensureAgent fails when the queued item starts.
	idleWithQueue(t, c, ctx, Input{Text: "scheduled", Origin: "scheduler"}, Input{Text: "user", Origin: "user"})
	events, err := c.Subscribe(ctx, 0)
	require.NoError(t, err)
	var queue []QueuedInput
	var note Note
	require.NoError(t, c.call(ctx, func() {
		c.finishTurn(context.Background(), nil)
		queue = append(queue, c.turn.queue...)
	}))
	require.Len(t, queue, 2)
	require.Equal(t, "user", queue[1].Input.Text)
	for e := range events {
		if e.Kind == EvNote {
			note = e.Data.(NoteEvent).Note
			break
		}
	}
	require.Equal(t, "error", note.Level)
	require.Contains(t, note.Text, "builder unavailable")
}

func TestTurnUnconsumedSteerContinuesWithoutAutoCompact(t *testing.T) {
	c, ctx := newTestController(t)
	turnSeams(t, c, ctx)
	compact := newMockcompactSeam(t)
	compact.EXPECT().compacting().Return(false).Maybe()
	compactCalls := 0
	compact.EXPECT().maybeAutoCompact(mock.Anything).RunAndReturn(func(Input) bool { compactCalls++; return false }).Maybe()
	goal := newMockgoalSeam(t)
	goal.EXPECT().goalAfterTurn(mock.Anything).Return().Once()
	client := providermocks.NewMockClient(t)
	failCurrentWork(client)
	client.EXPECT().Name().Return("test").Maybe()
	response := make(chan provider.Event, 1)
	response <- provider.EventDone{Stop: provider.StopEnd, Message: provider.Message{Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: "ok"}}}}
	close(response)
	client.EXPECT().Stream(mock.Anything, mock.Anything).Return((<-chan provider.Event)(response), nil).Once()
	ag := core.NewAgent(client, "test", "", nil)
	events, err := c.Subscribe(ctx, 0)
	require.NoError(t, err)
	require.NoError(t, c.call(ctx, func() {
		c.compactSeam = compact
		c.goalSeam = goal
		c.turn.agent = ag
		c.turn.busy = true
	}))
	// Core has returned, but the finish callback has not run yet. Submit must
	// still accept steering and finishTurn must launch a continuation.
	require.NoError(t, c.Submit(ctx, Input{Text: "agent queued", Mode: SubmitModeAuto}))
	require.NoError(t, c.call(ctx, func() {
		require.Empty(t, c.turn.queue)
		require.Equal(t, 1, ag.QueuedMessageCount())
		c.finishTurn(context.Background(), nil)
	}))
	idle := 0
	for idle < 2 {
		select {
		case e := <-events:
			if e.Kind == EvInfo && e.Data.(InfoEvent).Info.Run == RunStateIdle {
				idle++
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	require.NoError(t, c.call(ctx, func() {}))
	require.Zero(t, compactCalls)
}

func TestTurnRepetitionRebuildsQueueOnce(t *testing.T) {
	c, ctx := newTestController(t)
	turnSeams(t, c, ctx)
	compact := newMockcompactSeam(t)
	compact.EXPECT().compacting().Return(false).Maybe()
	compact.EXPECT().maybeAutoCompact(mock.Anything).Return(true).Once()
	ag := core.NewAgent(nil, "test", "", nil)
	require.NoError(t, c.call(ctx, func() {
		c.compactSeam = compact
		c.turn.agent = ag
		c.turn.busy = true
		c.enqueue(Input{Text: "existing-1", Origin: "user"})
		c.enqueue(Input{Text: "existing-2", Origin: "user"})
		ag.QueuePrompt(core.QueuedMessage{Text: "typed"})
	}))
	before, err := c.Snapshot(ctx)
	require.NoError(t, err)
	var queue []QueuedInput
	require.NoError(t, c.call(ctx, func() {
		c.finishTurn(context.Background(), core.ErrRepetitiveLoop)
		queue = append(queue, c.turn.queue...)
	}))
	// Stacked user inputs start together as one turn (compaction intercepts).
	require.Empty(t, queue)
	events, err := c.Subscribe(ctx, before.Seq)
	require.NoError(t, err)
	// The turn error comes first, before anything that may report idle.
	require.Equal(t, EvNote, (<-events).Kind)
	first := (<-events)
	require.Equal(t, EvQueue, first.Kind)
	texts := []string{}
	for _, q := range first.Data.(QueueEvent).Queue {
		texts = append(texts, q.Input.Text)
	}
	require.Equal(t, []string{"existing-1", "existing-2", "typed"}, texts)
	require.NotEqual(t, EvQueue, (<-events).Kind, "rebuild publishes one queue event before info")
}

func TestTurnHiddenTextOnly(t *testing.T) {
	c, ctx := newTestController(t)
	turnSeams(t, c, ctx)
	compact := newMockcompactSeam(t)
	compact.EXPECT().compacting().Return(false).Maybe()
	compact.EXPECT().maybeAutoCompact(mock.Anything).Return(false).Maybe()
	client := providermocks.NewMockClient(t)
	client.EXPECT().Name().Return("test").Maybe()
	stream := make(chan provider.Event)
	started := make(chan struct{})
	client.EXPECT().Stream(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req provider.Request) (<-chan provider.Event, error) {
		close(started)
		return stream, nil
	}).Once()
	ag := core.NewAgent(client, "test", "", nil)
	require.NoError(t, c.call(ctx, func() { c.turn.agent = ag; c.compactSeam = compact }))
	events, err := c.Subscribe(ctx, 0)
	require.NoError(t, err)
	hidden := []provider.Message{{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "ctx"}, provider.ImageBlock{}}}}
	require.NoError(t, c.Submit(ctx, Input{Text: "go", Hidden: hidden}))
	for e := range events {
		if e.Kind == EvNote {
			require.Equal(t, "error", e.Data.(NoteEvent).Note.Level)
			require.Contains(t, e.Data.(NoteEvent).Note.Text, "non-text")
			break
		}
	}
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	// A busy steer with hidden context is queued, not steered.
	require.NoError(t, c.Submit(ctx, Input{Text: "steer", Mode: "steer", Hidden: hidden}))
	require.Zero(t, ag.QueuedMessageCount())
	snap, err := c.Snapshot(ctx)
	require.NoError(t, err)
	require.Len(t, snap.Queue, 1)
	require.NoError(t, c.Abort(ctx))
}

func TestSlideBackQueuedPreservesHostEventsAndFallsBackToAgent(t *testing.T) {
	c, ctx := newTestController(t)
	ag := core.NewAgent(nil, "test", "", nil)
	require.NoError(t, c.call(ctx, func() {
		c.turn.agent = ag
		c.turn.busy = true
		ag.QueuePrompt(core.QueuedMessage{Text: "core draft"})
		ag.QueuePrompt(core.QueuedMessage{Text: "core host", HostEvent: true})
	}))
	require.NoError(t, c.Submit(ctx, Input{Text: "controller draft", Mode: SubmitModeAuto}))
	require.NoError(t, c.Submit(ctx, Input{Text: "controller host", HostEvent: true}))
	in, err := c.SlideBackQueued(ctx)
	require.NoError(t, err)
	require.Equal(t, "controller draft", in.Text)
	in, err = c.SlideBackQueued(ctx)
	require.NoError(t, err)
	require.Equal(t, "core draft", in.Text)
	_, err = c.SlideBackQueued(ctx)
	require.ErrorIs(t, err, ErrUnknownRequest)
	snap, err := c.Snapshot(ctx)
	require.NoError(t, err)
	require.Len(t, snap.Queue, 1)
	require.Equal(t, "controller host", snap.Queue[0].Input.Text)
	require.Equal(t, 1, ag.QueuedMessageCount())
}

func TestClearQueuedUserKeepsHostEventsAndPublishes(t *testing.T) {
	c, ctx := newTestController(t)
	ag := core.NewAgent(nil, "test", "", nil)
	require.NoError(t, c.call(ctx, func() {
		c.turn.agent = ag
		c.turn.busy = true
		ag.QueuePrompt(core.QueuedMessage{Text: "core draft"})
		ag.QueuePrompt(core.QueuedMessage{Text: "core host", HostEvent: true})
	}))
	require.NoError(t, c.Submit(ctx, Input{Text: "controller draft", Mode: SubmitModeAuto}))
	require.NoError(t, c.Submit(ctx, Input{Text: "controller host", HostEvent: true}))
	before, err := c.Snapshot(ctx)
	require.NoError(t, err)
	events, err := c.Subscribe(ctx, before.Seq)
	require.NoError(t, err)
	require.NoError(t, c.ClearQueuedUser(ctx))
	var ev Event
	require.Eventually(t, func() bool {
		select {
		case ev = <-events:
			return ev.Kind == EvQueue
		default:
			return false
		}
	}, 5*time.Second, time.Millisecond)
	q := ev.Data.(QueueEvent).Queue
	require.Len(t, q, 1)
	require.Equal(t, "controller host", q[0].Input.Text)
	require.Equal(t, 1, ag.QueuedMessageCount())
	_, ok := ag.PopQueuedUserMessage()
	require.False(t, ok)
	require.NoError(t, c.ClearQueuedUser(ctx), "empty clear is not an error")
}

func TestBusyAutoHumanSteers(t *testing.T) {
	for _, tc := range []struct {
		name  string
		in    Input
		steer bool
	}{
		{"user", Input{Text: "draft", Mode: SubmitModeAuto, Origin: InputOriginUser}, true},
		{"telegram", Input{Text: "draft", Mode: SubmitModeAuto, Origin: InputOriginTelegram}, true},
		{"explicit queue", Input{Text: "draft", Mode: SubmitModeQueue, Origin: InputOriginUser}, false},
		{"scheduler", Input{Text: "draft", Mode: SubmitModeAuto, Origin: "scheduler"}, false},
		{"extension", Input{Text: "draft", Mode: SubmitModeAuto, Origin: "extension", HostEvent: true}, false},
		{"hidden", Input{Text: "draft", Mode: SubmitModeAuto, Hidden: []provider.Message{{Role: provider.RoleUser}}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, ctx := newTestController(t)
			turnSeams(t, c, ctx)
			ag := core.NewAgent(nil, "test", "", nil)
			require.NoError(t, c.call(ctx, func() { c.turn.agent = ag; c.turn.busy = true }))
			require.NoError(t, c.Submit(ctx, tc.in))
			require.NoError(t, c.call(ctx, func() {
				if tc.steer {
					require.Empty(t, c.turn.queue)
					require.Equal(t, 1, ag.QueuedMessageCount())
				} else {
					require.Len(t, c.turn.queue, 1)
					require.Zero(t, ag.QueuedMessageCount())
				}
			}))
			snap, err := c.Snapshot(ctx)
			require.NoError(t, err)
			require.Len(t, snap.Queue, 1)
			if tc.steer {
				in, err := c.SlideBackQueued(ctx)
				require.NoError(t, err)
				require.Equal(t, "draft", in.Text)
				snap, err = c.Snapshot(ctx)
				require.NoError(t, err)
				require.Empty(t, snap.Queue)
			}
		})
	}
}

func TestFailedTurnRetainedHostReportIsNotProjectedAsQueuedWork(t *testing.T) {
	c, ctx := newTestController(t)
	turnSeams(t, c, ctx)
	ag := core.NewAgent(nil, "test", "", nil)
	require.NoError(t, c.call(ctx, func() {
		c.turn.agent = ag
		c.turn.busy = true
		ag.QueuePrompt(core.QueuedMessage{Text: "[auto-subagents update]\n- worker: failed", HostEvent: true})
		c.finishTurn(context.Background(), errors.New("provider failed"))
	}))
	snap, err := c.Snapshot(ctx)
	require.NoError(t, err)
	require.Equal(t, RunStateIdle, snap.Info.Run)
	require.Empty(t, snap.Queue, "retained host evidence must not keep headless clients waiting for runnable work")
	require.Equal(t, 1, ag.QueuedMessageCount(), "host evidence survives for a later turn")
	events, err := c.Subscribe(ctx, 0)
	require.NoError(t, err)
	queue := nextKinds(t, ctx, events, EvQueue).Data.(QueueEvent).Queue
	require.Empty(t, queue)
}

func TestSlideBackMixedQueuesUsesSubmissionOrder(t *testing.T) {
	for _, coreFirst := range []bool{false, true} {
		t.Run(fmt.Sprint(coreFirst), func(t *testing.T) {
			c, ctx := newTestController(t)
			turnSeams(t, c, ctx)
			ag := core.NewAgent(nil, "test", "", nil)
			require.NoError(t, c.call(ctx, func() { c.turn.agent = ag; c.turn.busy = true }))
			hidden := Input{Text: "hidden draft", Mode: SubmitModeAuto, Hidden: []provider.Message{{Role: provider.RoleUser}}}
			steer := Input{Text: "steering draft", Mode: SubmitModeAuto}
			first, second := hidden, steer
			if coreFirst {
				first, second = steer, hidden
			}
			require.NoError(t, c.Submit(ctx, first))
			require.NoError(t, c.Submit(ctx, second))
			got, err := c.SlideBackQueued(ctx)
			require.NoError(t, err)
			require.Equal(t, second.Text, got.Text)
			got, err = c.SlideBackQueued(ctx)
			require.NoError(t, err)
			require.Equal(t, first.Text, got.Text)
			_, err = c.SlideBackQueued(ctx)
			require.ErrorIs(t, err, ErrUnknownRequest)
		})
	}
}

func TestTurnNestedToolProjection(t *testing.T) {
	c, ctx := newTestController(t)
	require.NoError(t, c.call(ctx, func() {
		c.applyAgentEvent(core.EvToolExecutionStarted{ID: "p", Name: "parent"})
		c.applyAgentEvent(core.EvToolProgress{ID: "p", Text: "no newline"})
		c.applyAgentEvent(core.EvNestedToolStarted{ID: "p/1", ParentID: "p", Name: "child"})
		require.Len(t, c.turn.live.Tools, 1)
		require.Equal(t, "child", c.turn.projection.Activity.Tool)
		for _, e := range []core.EvNestedToolResult{
			{ParentID: "p", Name: "child"}, {ParentID: "p", Name: "child", IsError: true}, {ParentID: "p", Name: "child", IsError: true, Denied: true}, {ParentID: "unknown", Name: "ignored"},
		} {
			c.applyAgentEvent(e)
		}
	}))
	snap, err := c.Snapshot(ctx)
	require.NoError(t, err)
	require.Len(t, snap.Live.Tools, 1)
	require.Equal(t, "p", snap.Live.Tools[0].ID)
	require.Equal(t, "running", snap.Live.Tools[0].State)
	require.Equal(t, "no newline↳ child ok\n↳ child error\n↳ child denied\n", snap.Live.Tools[0].Progress)
	require.Equal(t, []string{"↳ child ok\n", "↳ child error\n", "↳ child denied\n"}, snap.Live.Tools[0].Nested)
}

func TestTurnNestedCallSnapshot(t *testing.T) {
	c, ctx := newTestController(t)
	require.NoError(t, c.call(ctx, func() {
		c.applyAgentEvent(core.EvToolExecutionStarted{ID: "p", Name: "codemode"})
		c.applyAgentEvent(core.EvNestedToolStarted{ID: "child", ParentID: "p", Name: "bash", Args: json.RawMessage(`{"command":"pwd"}`)})
	}))
	snap, err := c.Snapshot(ctx)
	require.NoError(t, err)
	require.Len(t, snap.Live.Tools[0].Calls, 1)
	require.False(t, snap.Live.Tools[0].Calls[0].Done)
	require.NoError(t, c.call(ctx, func() {
		c.applyAgentEvent(core.EvNestedToolResult{ID: "child", ParentID: "p", Name: "bash", IsError: true, Denied: true, Summary: "not allowed"})
	}))
	done, err := c.Snapshot(ctx)
	require.NoError(t, err)
	require.Len(t, done.Live.Tools[0].Calls, 1)
	require.True(t, done.Live.Tools[0].Calls[0].Done)
	require.True(t, done.Live.Tools[0].Calls[0].Denied)
	require.Equal(t, "not allowed", done.Live.Tools[0].Calls[0].Summary)
	require.False(t, snap.Live.Tools[0].Calls[0].Done, "published snapshots must remain immutable")
}

func TestNestedCallsBoundedState(t *testing.T) {
	var state LiveTool
	large := strings.Repeat("界", 1000)
	for j := 0; j < 1000; j++ {
		id := fmt.Sprint(j)
		state.StartNestedCall(id, "bash", large, time.Time{})
	}
	require.Len(t, state.Calls, 8)
	require.Len(t, state.activeCalls, 1000)
	require.Equal(t, 1000, state.CallsTotal)
	require.Equal(t, 1000, state.CallsRunning)
	require.Equal(t, 992, state.CallsEarlier)
	for j := 0; j < 1000; j++ {
		state.FinishNestedCall(core.EvNestedToolResult{ID: fmt.Sprint(j), Name: "bash", IsError: j%2 == 0, Denied: j%3 == 0, Summary: large, Step: &provider.ToolStep{Name: "bash", Diff: large}})
	}
	require.Empty(t, state.activeCalls)
	require.Zero(t, state.CallsRunning)
	require.Equal(t, 1000, state.CallsTotal)
	require.Equal(t, 334, state.CallsDenied)
	require.Equal(t, 333, state.CallsErrors)
	for _, call := range state.Calls {
		require.Empty(t, call.Args)
		require.LessOrEqual(t, len(call.ArgsSummary), 200)
		require.LessOrEqual(t, len(call.Summary), 200)
		require.True(t, utf8.ValidString(call.ArgsSummary))
		require.True(t, utf8.ValidString(call.Summary))
		require.True(t, call.Done)
		require.Empty(t, call.Step.Diff, "live snapshots must not carry diffs")
	}
	state.FinishNestedCall(core.EvNestedToolResult{ID: "denied", Name: "bash", IsError: true, Denied: true, Summary: "denied before start"})
	require.Equal(t, 1001, state.CallsTotal)
	require.Equal(t, 335, state.CallsDenied)
	require.Len(t, state.Calls, 8)
}

func TestNestedTailKeepsRunningCall(t *testing.T) {
	var state LiveTool
	state.StartNestedCall("slow", "web_open", "url", time.Unix(1, 0))
	for j := range 10 {
		id := fmt.Sprint(j)
		state.StartNestedCall(id, "read", "file", time.Unix(2, 0))
		state.FinishNestedCall(core.EvNestedToolResult{ID: id, Name: "read"})
	}
	_, running, since := state.NestedActivity()
	require.Equal(t, []provider.ToolStep{{Name: "web_open", Target: "url"}}, running)
	require.Equal(t, []time.Time{time.Unix(1, 0)}, since)
}

func TestActivityNamesAToolThatStillRuns(t *testing.T) {
	c, ctx := newTestController(t)
	var whileRunning, afterAll Activity
	require.NoError(t, c.call(ctx, func() {
		c.applyAgentEvent(core.EvToolExecutionStarted{ID: "1", Name: "read"})
		c.applyAgentEvent(core.EvToolExecutionStarted{ID: "2", Name: "grep"})
		c.applyAgentEvent(core.EvToolResult{ID: "2"})
		whileRunning = c.turn.projection.Activity
		c.applyAgentEvent(core.EvToolResult{ID: "1"})
		afterAll = c.turn.projection.Activity
	}))
	require.Equal(t, "read", whileRunning.Tool)
	require.Equal(t, "waiting_model", afterAll.Kind)
}

func TestNestedCallsSnapshotReconnectOutsideTail(t *testing.T) {
	var state LiveTool
	for j := 0; j < 20; j++ {
		state.StartNestedCall(fmt.Sprint(j), "bash", "pwd", time.Time{})
	}
	snap := cloneTurn(LiveTurn{Tools: []LiveTool{state}})
	require.Len(t, snap.Tools[0].Calls, 8)
	require.Len(t, snap.Tools[0].CallsActive, 20)
	encoded, err := json.Marshal(snap.Tools[0])
	require.NoError(t, err)
	var restored LiveTool
	require.NoError(t, json.Unmarshal(encoded, &restored))
	restored.RestoreNestedCalls()
	restored.FinishNestedCall(core.EvNestedToolResult{ID: "0", Name: "bash", IsError: true, Summary: "failed"})
	require.Equal(t, 20, restored.CallsTotal)
	require.Equal(t, 19, restored.CallsRunning)
	require.Equal(t, 1, restored.CallsErrors)
	require.Len(t, restored.Calls, 8)
	require.False(t, state.Calls[0].Done)
}

func TestTurnReusedToolIDStartsOver(t *testing.T) {
	c, ctx := newTestController(t)
	require.NoError(t, c.call(ctx, func() {
		c.applyAgentEvent(core.EvToolCall{ID: "p", Name: "codemode", Args: json.RawMessage(`{}`)})
		c.applyAgentEvent(core.EvNestedToolResult{ID: "p/1", ParentID: "p", Name: "read"})
		c.applyAgentEvent(core.EvToolResult{ID: "p"})
		c.applyAgentEvent(core.EvToolUseStart{ID: "p", Name: "codemode"})
	}))
	snap, err := c.Snapshot(ctx)
	require.NoError(t, err)
	require.Len(t, snap.Live.Tools, 1)
	require.Nil(t, snap.Live.Tools[0].Result)
	require.Empty(t, snap.Live.Tools[0].Calls)
	require.Equal(t, "composing", snap.Live.Tools[0].State)
}

func TestNestedActivityFromOlderPeer(t *testing.T) {
	var state LiveTool
	state.FinishNestedCall(core.EvNestedToolResult{ID: "a", Name: "bash", IsError: true, Summary: "why it failed"})
	done, _, _ := state.NestedActivity()
	require.Equal(t, "why it failed", done.Steps[0].Output)
	restored := LiveTool{Calls: []NestedCall{{ID: "a", Name: "bash", Done: true, Denied: true, Summary: "refused"}}}
	restored.RestoreNestedCalls()
	done, _, _ = restored.NestedActivity()
	require.Equal(t, "refused", done.Steps[0].Output)
}
