package session

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/bnema/zut/packages/agent/internal/orchestration"
	"github.com/bnema/zut/packages/agent/subagents"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/provider/providermocks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

const reportMarker = "REPORT-ONE"

// deliverReportNow delivers one completion report on the actor, as the
// resident observer does. It is safe to call from agent goroutines.
func deliverReportNow(t *testing.T, c *Controller, ctx context.Context) {
	assert.NoError(t, c.call(ctx, func() {
		c.res.deliver([]orchestration.Action{{Kind: orchestration.ActionRunManager, Completions: []subagents.Completion{{AgentID: "worker", Summary: reportMarker}}}})
	}))
}

// reportCount counts the report in the user messages of one model request.
func reportCount(req provider.Request) int {
	n := 0
	for _, m := range req.Messages {
		if m.Role != provider.RoleUser {
			continue
		}
		for _, content := range m.Content {
			if b, ok := content.(provider.TextBlock); ok {
				n += strings.Count(b.Text, reportMarker)
			}
		}
	}
	return n
}

func replyStream(stop provider.StopReason, content ...provider.Content) <-chan provider.Event {
	ch := make(chan provider.Event, 1)
	ch <- provider.EventDone{Stop: stop, Message: provider.Message{Role: provider.RoleAssistant, Content: content}}
	close(ch)
	return ch
}

func textReply(text string) <-chan provider.Event {
	return replyStream(provider.StopEnd, provider.TextBlock{Text: text})
}

// scriptedAgent installs an agent whose n-th model request is answered by
// script, and returns the requests it received.
func scriptedAgent(t *testing.T, c *Controller, ctx context.Context, tools core.Registry, script func(n int) <-chan provider.Event) (*core.Agent, <-chan provider.Request) {
	t.Helper()
	client := providermocks.NewMockClient(t)
	failCurrentWork(client)
	client.EXPECT().Name().Return("test").Maybe()
	requests := make(chan provider.Request, 8)
	n := 0
	client.EXPECT().Stream(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req provider.Request) (<-chan provider.Event, error) {
		n++
		requests <- req
		return script(n), nil
	}).Maybe()
	ag := core.NewAgent(client, "test", "", tools)
	require.NoError(t, c.call(ctx, func() { c.turn.agent = ag; c.settings.title = "t" }))
	return ag, requests
}

func waitTool(t *testing.T, run func(context.Context)) core.Registry {
	t.Helper()
	tool := newMockToolLocal(t)
	tool.EXPECT().Name().Return("wait").Maybe()
	tool.EXPECT().Description().Return("wait").Maybe()
	tool.EXPECT().Schema().Return(json.RawMessage(`{"type":"object"}`)).Maybe()
	tool.EXPECT().Execute(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(func(ctx context.Context, _ json.RawMessage, _ func(string)) (core.ToolResult, error) {
		run(ctx)
		return core.ToolResult{Content: []provider.Content{provider.TextBlock{Text: "ran"}}}, nil
	})
	return core.NewRegistry(tool)
}

func toolCalls(ids ...string) <-chan provider.Event {
	var calls []provider.Content
	for _, id := range ids {
		calls = append(calls, provider.ToolCallBlock{ID: id, Name: "wait", Arguments: []byte(`{"id":"` + id + `"}`)})
	}
	return replyStream(provider.StopToolUse, calls...)
}

// pendingReports returns the chips and requires them to be resident reports.
func pendingReports(t *testing.T, c *Controller, ctx context.Context) []QueuedInput {
	snap, err := c.Snapshot(ctx)
	assert.NoError(t, err)
	for _, q := range snap.Queue {
		assert.True(t, q.Input.HostEvent)
		assert.Equal(t, InputOriginResident, q.Input.Origin)
	}
	return snap.Queue
}

func TestReportDuringToolReachesNextRequestOfSameTurn(t *testing.T) {
	c, ctx, _ := integratedController(t)
	ran := 0
	tools := waitTool(t, func(context.Context) {
		ran++
		if ran != 1 {
			return
		}
		deliverReportNow(t, c, ctx)
		assert.Len(t, pendingReports(t, c, ctx), 1)
		// Draft editing never takes a host report.
		_, err := c.SlideBackQueued(ctx)
		assert.ErrorIs(t, err, ErrUnknownRequest)
		assert.NoError(t, c.ClearQueuedUser(ctx))
		assert.Len(t, pendingReports(t, c, ctx), 1)
	})
	_, requests := scriptedAgent(t, c, ctx, tools, func(n int) <-chan provider.Event {
		if n == 1 {
			return toolCalls("a", "b")
		}
		return textReply("done")
	})
	require.NoError(t, c.Submit(ctx, Input{Text: "go"}))
	require.Zero(t, reportCount(recv(t, ctx, requests)))
	second := recv(t, ctx, requests)
	require.Equal(t, 1, reportCount(second))
	// Even an idle-wave action is worded for work in progress mid-turn.
	require.Contains(t, lastUserText(second), "worker evidence")
	waitIdle(t, c, ctx)
	require.Equal(t, 2, ran, "a report never skips the rest of the batch")
	require.Empty(t, pendingReports(t, c, ctx))
	require.Empty(t, requests)
}

func TestAbortKeepsReportForNextTurn(t *testing.T) {
	for _, replace := range []bool{false, true} {
		t.Run(map[bool]string{false: "same agent", true: "replaced agent"}[replace], func(t *testing.T) {
			c, ctx, confirm := integratedController(t)
			confirm.EXPECT().denyAllPending("turn cancelled").Return().Once()
			goal := newMockgoalSeam(t)
			goal.EXPECT().goalBeforeTurn(mock.Anything).Return().Maybe()
			goal.EXPECT().goalAfterTurn(mock.Anything).Return().Maybe()
			goal.EXPECT().goalOnAbort().Return().Once()
			require.NoError(t, c.call(ctx, func() { c.goalSeam = goal }))
			delivered := make(chan struct{})
			tools := waitTool(t, func(run context.Context) {
				deliverReportNow(t, c, ctx)
				close(delivered)
				<-run.Done()
			})
			ag, requests := scriptedAgent(t, c, ctx, tools, func(n int) <-chan provider.Event {
				if n == 1 {
					return toolCalls("a")
				}
				return textReply("done")
			})
			require.NoError(t, c.Submit(ctx, Input{Text: "go"}))
			recv(t, ctx, requests)
			recv(t, ctx, (<-chan struct{})(delivered))
			require.NoError(t, c.Abort(ctx))
			waitIdle(t, c, ctx)
			require.Empty(t, requests, "abort starts no turn")
			require.Empty(t, pendingReports(t, c, ctx), "a held report is not runnable work")
			require.Zero(t, ag.QueuedMessageCount())
			if replace {
				next := core.NewAgent(ag.Client, "test", "", nil)
				require.NoError(t, c.call(ctx, func() { c.replaceAgent(next); require.NoError(t, c.settings.replaceErr) }))
			}
			require.NoError(t, c.Submit(ctx, Input{Text: "next"}))
			require.Equal(t, 1, reportCount(recv(t, ctx, requests)))
			waitIdle(t, c, ctx)
			require.Empty(t, requests)
		})
	}
}

func TestFailedTurnKeepsReportAcrossAgentReplacement(t *testing.T) {
	for name, failure := range map[string]error{"error": errors.New("boom"), "repetition": core.ErrRepetitiveLoop} {
		t.Run(name, func(t *testing.T) {
			c, ctx, _ := integratedController(t)
			ag, requests := scriptedAgent(t, c, ctx, nil, func(n int) <-chan provider.Event {
				if n > 1 {
					return textReply("done")
				}
				deliverReportNow(t, c, ctx)
				ch := make(chan provider.Event, 1)
				ch <- provider.EventDone{Stop: provider.StopError, Err: failure}
				close(ch)
				return ch
			})
			require.NoError(t, c.Submit(ctx, Input{Text: "go"}))
			recv(t, ctx, requests)
			waitIdle(t, c, ctx)
			require.Empty(t, requests)
			require.Empty(t, pendingReports(t, c, ctx), "a held report must not block headless completion")
			next := core.NewAgent(ag.Client, "test", "", nil)
			require.NoError(t, c.call(ctx, func() { c.replaceAgent(next); require.NoError(t, c.settings.replaceErr) }))
			require.NoError(t, c.Submit(ctx, Input{Text: "next"}))
			require.Equal(t, 1, reportCount(recv(t, ctx, requests)))
			waitIdle(t, c, ctx)
		})
	}
}

// A report accepted after core's last boundary runs in a continuation, and no
// idle state with an empty queue is published before it (headless clients
// would otherwise finish early).
func TestReportAfterFinalBoundaryContinues(t *testing.T) {
	c, ctx, _ := integratedController(t)
	_, requests := scriptedAgent(t, c, ctx, nil, func(int) <-chan provider.Event { return textReply("done") })
	require.NoError(t, c.call(ctx, func() { c.turn.busy = true }))
	before, err := c.Snapshot(ctx)
	require.NoError(t, err)
	events, err := c.Subscribe(ctx, before.Seq)
	require.NoError(t, err)
	deliverReportNow(t, c, ctx)
	require.NoError(t, c.call(ctx, func() { c.finishTurn(context.Background(), nil) }))
	queued, injected := 0, false
	for done := false; !done; {
		ev := recv(t, ctx, events)
		switch data := ev.Data.(type) {
		case QueueEvent:
			queued = len(data.Queue)
		case InfoEvent:
			done = data.Info.Run == RunStateIdle && queued == 0
		}
		if _, ok := ev.Agent.(core.EvUserMessage); ok {
			injected = true
		}
	}
	require.True(t, injected, "session looked complete before the report was injected")
	require.Equal(t, 1, reportCount(recv(t, ctx, requests)))
	require.Empty(t, requests)
}

func TestReportDuringCompactionJoinsResumedTurn(t *testing.T) {
	c, ctx, _ := integratedController(t)
	started, release, prompts := make(chan struct{}), make(chan struct{}), make(chan string, 4)
	ag := compactingClient(t, started, release, prompts)
	trigger := Input{Text: "keep working", Origin: InputOriginGoal}
	require.NoError(t, c.call(ctx, func() {
		c.turn.agent = ag
		require.NoError(t, c.beginCompact(&trigger))
	}))
	recv(t, ctx, (<-chan struct{})(started))
	deliverReportNow(t, c, ctx)
	require.Len(t, pendingReports(t, c, ctx), 1)
	close(release)
	// The first request after compaction already carries the report.
	require.Contains(t, recv(t, ctx, (<-chan string)(prompts)), reportMarker)
	waitIdle(t, c, ctx)
	require.Empty(t, prompts)
}

// Reports queued together while idle start one turn that carries all of them.
func TestIdleReportsShareOneTurn(t *testing.T) {
	c, ctx, _ := integratedController(t)
	_, requests := scriptedAgent(t, c, ctx, nil, func(int) <-chan provider.Event { return textReply("done") })
	require.NoError(t, c.call(ctx, func() {
		deliver := []orchestration.Action{{Kind: orchestration.ActionRunManager, Completions: []subagents.Completion{{AgentID: "worker", Summary: reportMarker}}}}
		c.res.deliver(deliver)
		c.res.deliver(deliver)
		c.drainQueued()
	}))
	require.Equal(t, 2, reportCount(recv(t, ctx, requests)))
	waitIdle(t, c, ctx)
	require.Empty(t, requests)
}

// An agent swapped before a waiting report was injected passes it on.
func TestReplacedAgentPassesOnWaitingReport(t *testing.T) {
	c, ctx, _ := integratedController(t)
	ag, requests := scriptedAgent(t, c, ctx, nil, func(int) <-chan provider.Event { return textReply("done") })
	require.NoError(t, c.call(ctx, func() { c.turn.busy = true }))
	deliverReportNow(t, c, ctx)
	require.Equal(t, 1, ag.QueuedMessageCount())
	next := core.NewAgent(ag.Client, "test", "", nil)
	require.NoError(t, c.call(ctx, func() { c.turn.busy = false; c.replaceAgent(next) }))
	require.Zero(t, ag.QueuedMessageCount())
	require.Empty(t, pendingReports(t, c, ctx))
	require.NoError(t, c.Submit(ctx, Input{Text: "next"}))
	require.Equal(t, 1, reportCount(recv(t, ctx, requests)))
	waitIdle(t, c, ctx)
}
