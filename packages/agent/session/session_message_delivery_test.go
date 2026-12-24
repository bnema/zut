package session

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/bnema/zut/packages/agent/tools"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/provider/providermocks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

const messageMarker = "PEER-MESSAGE"

var peer = core.SessionMessageSender{ID: "peer", Title: "other work", CWD: "/elsewhere"}

// sessionInput is what the daemon submits for a message from another session.
func sessionInput() Input {
	return Input{
		Text:      core.SessionMessageText(peer, messageMarker),
		HostEvent: true,
		Origin:    InputOriginInterSession,
		From:      &Sender{SessionID: ID(peer.ID), Title: peer.Title, CWD: peer.CWD},
		Mode:      SubmitModeAuto,
	}
}

// messageCount counts the session message in the user messages of one request.
func messageCount(messages []provider.Message) int {
	n := 0
	for _, m := range messages {
		if m.Role != provider.RoleUser {
			continue
		}
		for _, content := range m.Content {
			if b, ok := content.(provider.TextBlock); ok {
				n += strings.Count(b.Text, messageMarker)
			}
		}
	}
	return n
}

// requireDelivered requires exactly one transcript copy, tagged with its sender.
func requireDelivered(t *testing.T, ag *core.Agent) {
	t.Helper()
	messages := ag.Messages()
	require.Equal(t, 1, messageCount(messages))
	for _, m := range messages {
		if messageCount([]provider.Message{m}) == 0 {
			continue
		}
		from, ok := core.SessionMessageSenderFromMeta(m.Meta)
		require.True(t, ok, "transcript message lost its sender")
		require.Equal(t, peer, from)
	}
}

// waitingMessages returns the published queue and requires each entry to be
// renderable as the session message.
func waitingMessages(t *testing.T, c *Controller, ctx context.Context) []QueuedInput {
	snap, err := c.Snapshot(ctx)
	assert.NoError(t, err)
	for _, q := range snap.Queue {
		assert.True(t, q.Input.HostEvent)
		assert.Equal(t, InputOriginInterSession, q.Input.Origin)
		assert.Equal(t, sessionInput().From, q.Input.From)
	}
	return snap.Queue
}

// TestSessionMessageDuringToolReachesNextRequestOfSameTurn covers the running
// turn, the published queue and draft editing.
func TestSessionMessageDuringToolReachesNextRequestOfSameTurn(t *testing.T) {
	for name, orchestrate := range map[string]bool{"interactive": false, "headless orchestrate": true} {
		t.Run(name, func(t *testing.T) {
			c, ctx, _ := integratedController(t)
			require.NoError(t, c.call(ctx, func() { c.deps.HeadlessOrchestrate = orchestrate }))
			ran := 0
			registry := waitTool(t, func(context.Context) {
				ran++
				if ran != 1 {
					return
				}
				assert.NoError(t, c.Submit(ctx, sessionInput()))
				assert.Len(t, waitingMessages(t, c, ctx), 1)
				_, err := c.SlideBackQueued(ctx)
				assert.ErrorIs(t, err, ErrUnknownRequest)
				assert.NoError(t, c.ClearQueuedUser(ctx))
				assert.Len(t, waitingMessages(t, c, ctx), 1)
			})
			ag, requests := scriptedAgent(t, c, ctx, registry, func(n int) <-chan provider.Event {
				if n == 1 {
					return toolCalls("a", "b")
				}
				return textReply("done")
			})
			require.NoError(t, c.Submit(ctx, Input{Text: "go"}))
			require.Zero(t, messageCount(recv(t, ctx, requests).Messages))
			require.Equal(t, 1, messageCount(recv(t, ctx, requests).Messages))
			waitIdle(t, c, ctx)
			require.Equal(t, 2, ran, "a message never skips the rest of the batch")
			require.Empty(t, waitingMessages(t, c, ctx))
			require.Empty(t, requests)
			requireDelivered(t, ag)
		})
	}
}

func TestIdleSessionMessageStartsTurn(t *testing.T) {
	c, ctx, _ := integratedController(t)
	origins := make(chan InputOrigin, 1)
	ag, requests := scriptedAgent(t, c, ctx, nil, func(int) <-chan provider.Event {
		assert.NoError(t, c.call(ctx, func() { origins <- c.turn.live.Origin }))
		return textReply("done")
	})
	require.NoError(t, c.Submit(ctx, sessionInput()))
	require.Equal(t, 1, messageCount(recv(t, ctx, requests).Messages))
	require.Equal(t, InputOriginInterSession, recv(t, ctx, origins))
	waitIdle(t, c, ctx)
	require.Empty(t, requests)
	requireDelivered(t, ag)
}

// An agent swapped before a waiting message was injected passes it on.
func TestReplacedAgentPassesOnWaitingSessionMessage(t *testing.T) {
	c, ctx, _ := integratedController(t)
	ag, requests := scriptedAgent(t, c, ctx, nil, func(int) <-chan provider.Event { return textReply("done") })
	require.NoError(t, c.call(ctx, func() { c.turn.busy = true }))
	require.NoError(t, c.Submit(ctx, sessionInput()))
	require.Equal(t, 1, ag.QueuedMessageCount())
	require.Len(t, waitingMessages(t, c, ctx), 1)
	next := core.NewAgent(ag.Client, "test", "", nil)
	require.NoError(t, c.call(ctx, func() { c.turn.busy = false; c.replaceAgent(next) }))
	require.Zero(t, ag.QueuedMessageCount())
	require.NoError(t, c.Submit(ctx, Input{Text: "next"}))
	require.Equal(t, 1, messageCount(recv(t, ctx, requests).Messages))
	waitIdle(t, c, ctx)
	requireDelivered(t, next)
}

func TestSessionMessageDuringCompaction(t *testing.T) {
	for name, resumed := range map[string]bool{"joins the resumed turn": true, "starts a turn": false} {
		t.Run(name, func(t *testing.T) {
			c, ctx, _ := integratedController(t)
			started, release, prompts := make(chan struct{}), make(chan struct{}), make(chan string, 4)
			ag := compactingClient(t, started, release, prompts)
			require.NoError(t, c.call(ctx, func() {
				c.turn.agent = ag
				if resumed {
					require.NoError(t, c.beginCompact(&Input{Text: "keep working", Origin: InputOriginGoal}))
				} else {
					require.NoError(t, c.beginCompact(nil))
				}
			}))
			recv(t, ctx, (<-chan struct{})(started))
			require.NoError(t, c.Submit(ctx, sessionInput()))
			require.Len(t, waitingMessages(t, c, ctx), 1)
			close(release)
			require.Contains(t, recv(t, ctx, (<-chan string)(prompts)), messageMarker)
			waitIdle(t, c, ctx)
			require.Empty(t, prompts)
			requireDelivered(t, ag)
		})
	}
}

// An undelivered message survives a turn that did not take it, also when the
// agent is replaced or the directory changes before the next turn.
func TestStoppedTurnHoldsSessionMessage(t *testing.T) {
	for name, tc := range map[string]struct {
		failure        error
		replace, chdir bool
	}{
		"abort":                   {},
		"abort, replaced agent":   {replace: true},
		"abort, new directory":    {chdir: true},
		"error":                   {failure: errors.New("boom")},
		"error, replaced agent":   {failure: errors.New("boom"), replace: true},
		"repetition guard":        {failure: core.ErrRepetitiveLoop},
		"repetition, new workdir": {failure: core.ErrRepetitiveLoop, chdir: true},
	} {
		t.Run(name, func(t *testing.T) {
			c, ctx, confirm := integratedController(t)
			abort := tc.failure == nil
			if abort {
				confirm.EXPECT().denyAllPending("turn cancelled").Return().Once()
				require.NoError(t, c.call(ctx, func() {
					goal := c.goalSeam.(*mockgoalSeam)
					goal.EXPECT().goalOnAbort().Return().Once()
				}))
			}
			streaming := make(chan struct{})
			release := make(chan struct{})
			client := providermocks.NewMockClient(t)
			failCurrentWork(client)
			client.EXPECT().Name().Return("test").Maybe()
			requests := make(chan provider.Request, 4)
			calls := 0
			client.EXPECT().Stream(mock.Anything, mock.Anything).RunAndReturn(func(run context.Context, req provider.Request) (<-chan provider.Event, error) {
				calls++
				requests <- req
				if calls > 1 {
					return textReply("done"), nil
				}
				close(streaming)
				select {
				case <-release:
				case <-run.Done():
					return nil, run.Err()
				}
				ch := make(chan provider.Event, 1)
				ch <- provider.EventDone{Stop: provider.StopError, Err: tc.failure}
				close(ch)
				return ch, nil
			})
			ag := core.NewAgent(client, "test", "", nil)
			require.NoError(t, c.call(ctx, func() { c.turn.agent = ag }))
			require.NoError(t, c.Submit(ctx, Input{Text: "go"}))
			recv(t, ctx, (<-chan struct{})(streaming))
			require.NoError(t, c.Submit(ctx, sessionInput()))
			if abort {
				require.NoError(t, c.Abort(ctx))
			} else {
				close(release)
			}
			recv(t, ctx, requests)
			waitIdle(t, c, ctx)
			require.Empty(t, requests, "a held message starts no turn")
			require.Empty(t, waitingMessages(t, c, ctx))
			require.Zero(t, messageCount(ag.Messages()))
			live := ag
			if tc.replace {
				live = core.NewAgent(client, "test", "", nil)
				require.NoError(t, c.call(ctx, func() { c.replaceAgent(live); require.NoError(t, c.settings.replaceErr) }))
			}
			if tc.chdir {
				live = core.NewAgent(client, "test", "", nil)
				store := newMockSessionStoreLocal(t)
				store.EXPECT().ChangeCWD("/other").Return(nil).Once()
				store.EXPECT().FlushSession().Return().Maybe()
				store.EXPECT().CurrentSessionPath().Return("").Maybe()
				store.EXPECT().CurrentGoal().Return(nil).Maybe()
				store.EXPECT().CurrentPlan().Return(nil).Maybe()
				store.EXPECT().CurrentGoalHistory().Return(nil).Maybe()
				builder := newMockAgentBuilderLocal(t)
				builder.EXPECT().BuildAgent().Return(live, "p", "m", nil).Once()
				require.NoError(t, c.call(ctx, func() {
					c.deps.SessionStore, c.deps.AgentBuilder, c.deps.Headless = store, builder, true
				}))
				require.NoError(t, c.ChangeCWD(ctx, "/other"))
				require.NoError(t, c.call(ctx, func() { c.settings.title = "t" }))
			}
			require.NoError(t, c.Submit(ctx, Input{Text: "next"}))
			require.Equal(t, 1, messageCount(recv(t, ctx, requests).Messages))
			waitIdle(t, c, ctx)
			require.Empty(t, requests)
			requireDelivered(t, live)
		})
	}
}

// A user abort of a compaction holds the message instead of starting a turn.
func TestAbortedCompactionHoldsSessionMessage(t *testing.T) {
	c, ctx, _ := integratedController(t)
	started, release, prompts := make(chan struct{}), make(chan struct{}), make(chan string, 4)
	ag := compactingClient(t, started, release, prompts)
	require.NoError(t, c.call(ctx, func() { c.turn.agent = ag }))
	require.NoError(t, c.Compact(ctx))
	recv(t, ctx, (<-chan struct{})(started))
	require.NoError(t, c.Submit(ctx, sessionInput()))
	require.NoError(t, c.Abort(ctx))
	waitIdle(t, c, ctx)
	require.Empty(t, prompts)
	require.Empty(t, waitingMessages(t, c, ctx))
	require.NoError(t, c.Submit(ctx, Input{Text: "next"}))
	// Held updates follow the prompt of the turn that takes them.
	require.Contains(t, recv(t, ctx, (<-chan string)(prompts)), messageMarker)
	waitIdle(t, c, ctx)
	requireDelivered(t, ag)
}

// A held session message is not a sub-agent report: the goal keeps waiting.
func TestHeldSessionMessageKeepsGoalWaiting(t *testing.T) {
	c, ctx := newTestController(t)
	residents := newMockresidentSeam(t)
	residents.EXPECT().residentsRunning().Return(true).Once()
	// The held notice refreshes the session info.
	residents.EXPECT().residentSummaries().Return(nil).Maybe()
	residents.EXPECT().residentsUndelivered().Return(false).Maybe()
	require.NoError(t, c.call(ctx, func() {
		previous := c.residentSeam
		c.residentSeam = residents
		c.goal.waitingResidents = true
		c.holdUpdate(sessionInput())
		c.endGoalWait()
		require.True(t, c.goal.waitingResidents)
		c.residentSeam = previous
	}))
}

// The discard of reports on a directory change leaves a queued message alone.
func TestNewDirectoryKeepsQueuedSessionMessage(t *testing.T) {
	c, ctx, _ := integratedController(t)
	require.NoError(t, c.call(ctx, func() {
		c.enqueue(sessionInput())
		c.enqueue(reportInput())
		c.discardReports()
	}))
	require.Len(t, waitingMessages(t, c, ctx), 1)
}

// A rescue retry delivers the message once, whether it had already joined the
// transcript or was still waiting when the turn failed.
func TestRescueRetryDeliversSessionMessageOnce(t *testing.T) {
	for name, started := range map[string]bool{"started by the message": true, "waiting on the failed turn": false} {
		t.Run(name, func(t *testing.T) {
			c, ctx, goal, confirm := rescueController(t)
			goal.EXPECT().goalAfterTurn(mock.Anything).Return().Maybe()
			confirm.EXPECT().awaitPending(mock.Anything, mock.Anything).Return([]tools.QuestionAnswer{{Custom: "openai/new"}}, nil).Once()
			client := providermocks.NewMockClient(t)
			failCurrentWork(client)
			client.EXPECT().Name().Return("openai").Maybe()
			retried := make(chan provider.Request, 2)
			client.EXPECT().Stream(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req provider.Request) (<-chan provider.Event, error) {
				retried <- req
				return textReply("ok"), nil
			})
			next := core.NewAgent(client, "new", "", nil)
			builder := newMockAgentBuilderLocal(t)
			builder.EXPECT().BuildAgentForRescue("openai", "new").Return(next, "openai", "new", nil).Once()
			scriptedAgent(t, c, ctx, nil, func(int) <-chan provider.Event {
				if !started {
					assert.NoError(t, c.Submit(ctx, sessionInput()))
				}
				return failedStream()
			})
			require.NoError(t, c.call(ctx, func() { c.deps.AgentBuilder = builder }))
			if started {
				require.NoError(t, c.Submit(ctx, sessionInput()))
			} else {
				require.NoError(t, c.Submit(ctx, Input{Text: "go"}))
			}
			require.Equal(t, 1, messageCount(recv(t, ctx, retried).Messages))
			waitIdle(t, c, ctx)
			require.Empty(t, retried)
			requireDelivered(t, next)
		})
	}
}
