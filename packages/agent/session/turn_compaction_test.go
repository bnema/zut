package session

import (
	"context"
	"errors"
	"testing"

	"github.com/bnema/zut/packages/agent/tools"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/provider/providermocks"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// integratedController wires the real TURN and COMPACT clusters together.
// Goal and confirm are mocks; confirm has no denyAllPending expectation, so a
// cancelled turn fails the test.
func integratedController(t *testing.T) (*Controller, context.Context, *mockconfirmSeam) {
	t.Helper()
	c, ctx := newTestController(t)
	goal := newMockgoalSeam(t)
	goal.EXPECT().goalBeforeTurn(mock.Anything).Return().Maybe()
	goal.EXPECT().goalAfterTurn(mock.Anything).Return().Maybe()
	confirm := newMockconfirmSeam(t)
	require.NoError(t, c.call(ctx, func() {
		c.goalSeam = goal
		c.confirmSeam = confirm
		// A preset title keeps title generation off the provider mock.
		c.settings.title = "t"
	}))
	return c, ctx, confirm
}

// lastUserText returns the prompt text of the newest user message.
func lastUserText(req provider.Request) string {
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if req.Messages[i].Role != provider.RoleUser {
			continue
		}
		content := req.Messages[i].Content
		// The agent prefixes a message-time block; the prompt is the last block.
		for j := len(content) - 1; j >= 0; j-- {
			if b, ok := content[j].(provider.TextBlock); ok {
				return b.Text
			}
		}
	}
	return ""
}
func reply(text string) <-chan provider.Event {
	ch := make(chan provider.Event, 2)
	ch <- provider.EventTextDelta{Delta: text}
	ch <- provider.EventDone{Stop: provider.StopEnd, Message: provider.Message{Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: text}}}}
	close(ch)
	return ch
}

// compactingClient blocks its first (summary) stream until release is closed
// or its context ends, then replies to turn prompts and reports their text.
func compactingClient(t *testing.T, compactStarted chan<- struct{}, release <-chan struct{}, prompts chan<- string) *core.Agent {
	client := providermocks.NewMockClient(t)
	failCurrentWork(client)
	client.EXPECT().Name().Return("openai").Maybe()
	calls := 0
	client.EXPECT().Stream(mock.Anything, mock.Anything).RunAndReturn(func(ctx context.Context, req provider.Request) (<-chan provider.Event, error) {
		calls++
		if calls == 1 {
			ch := make(chan provider.Event, 2)
			close(compactStarted)
			go func() {
				select {
				case <-release:
					ch <- provider.EventTextDelta{Delta: "summary"}
					ch <- provider.EventDone{Stop: provider.StopEnd}
				case <-ctx.Done():
				}
				close(ch)
			}()
			return ch, nil
		}
		select {
		case prompts <- lastUserText(req):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return reply("ok"), nil
	})
	ag := core.NewAgent(client, "model", "", nil)
	for range 6 {
		ag.AppendUserContext("original", nil)
	}
	return ag
}
func waitIdle(t *testing.T, c *Controller, ctx context.Context) {
	t.Helper()
	events, err := c.Subscribe(ctx, 0)
	require.NoError(t, err)
	for {
		var idle bool
		require.NoError(t, c.call(ctx, func() { idle = !c.isBusy() && len(c.turn.queue) == 0 }))
		if idle {
			return
		}
		select {
		case <-events:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
}
func recv[T any](t *testing.T, ctx context.Context, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	var zero T
	return zero
}

func TestSubmitDuringCompactionQueuedUntilItEnds(t *testing.T) {
	c, ctx, _ := integratedController(t)
	started, release, prompts := make(chan struct{}), make(chan struct{}), make(chan string, 4)
	ag := compactingClient(t, started, release, prompts)
	require.NoError(t, c.call(ctx, func() { c.turn.agent = ag }))
	require.NoError(t, c.Compact(ctx))
	recv(t, ctx, (<-chan struct{})(started))

	info := c.Info()
	require.Equal(t, RunStateCompacting, info.Run)
	require.Equal(t, "compacting", info.Activity.Kind)
	require.NoError(t, c.Submit(ctx, Input{Text: "hello"}))
	snap, err := c.Snapshot(ctx)
	require.NoError(t, err)
	require.Len(t, snap.Queue, 1)
	require.Equal(t, "hello", snap.Queue[0].Input.Text)
	require.Empty(t, prompts)

	close(release)
	require.Equal(t, "hello", recv(t, ctx, (<-chan string)(prompts)))
	waitIdle(t, c, ctx)
	require.Equal(t, RunStateIdle, c.Info().Run)
}

func TestAbortDuringCompactionRunsTriggeringPromptFirst(t *testing.T) {
	c, ctx, _ := integratedController(t)
	started, prompts := make(chan struct{}), make(chan string, 4)
	ag := compactingClient(t, started, make(chan struct{}), prompts)
	before := ag.Messages()
	events, err := c.Subscribe(ctx, 0)
	require.NoError(t, err)
	trigger := Input{Text: "first", Origin: InputOriginUser}
	require.NoError(t, c.call(ctx, func() {
		c.turn.agent = ag
		require.NoError(t, c.beginCompact(&trigger))
	}))
	recv(t, ctx, (<-chan struct{})(started))
	require.NoError(t, c.Submit(ctx, Input{Text: "second"}))

	// No goalOnAbort/denyAllPending expectation: cancelling a turn fails here.
	require.NoError(t, c.Abort(ctx))
	ev := nextKinds(t, ctx, events, EvCompaction)
	require.Equal(t, "start", ev.Data.(CompactionEvent).Phase)
	ev = nextKinds(t, ctx, events, EvCompaction)
	require.Equal(t, "failed", ev.Data.(CompactionEvent).Phase)
	// Input stacked behind the trigger joins it, trigger first, in one turn.
	require.Equal(t, "first\n\nsecond", recv(t, ctx, (<-chan string)(prompts)))
	waitIdle(t, c, ctx)
	// The transcript keeps the pre-compaction history ahead of the turn.
	require.Equal(t, before, ag.Messages()[:len(before)])
}

func TestInputDuringAutoCompactionSteersResumedTurn(t *testing.T) {
	c, ctx, _ := integratedController(t)
	started, release, prompts := make(chan struct{}), make(chan struct{}), make(chan string, 4)
	ag := compactingClient(t, started, release, prompts)
	trigger := Input{Text: "keep working", Origin: InputOriginGoal}
	require.NoError(t, c.call(ctx, func() {
		c.turn.agent = ag
		require.NoError(t, c.beginCompact(&trigger))
	}))
	recv(t, ctx, (<-chan struct{})(started))
	require.NoError(t, c.Submit(ctx, Input{Text: "hello", Mode: SubmitModeAuto}))

	close(release)
	// The first request after compaction already carries the user input.
	require.Equal(t, "hello", recv(t, ctx, (<-chan string)(prompts)))
	waitIdle(t, c, ctx)
	require.Empty(t, prompts)
	var texts []string
	for _, m := range ag.Messages() {
		if m.Role == provider.RoleUser {
			if b, ok := m.Content[len(m.Content)-1].(provider.TextBlock); ok {
				texts = append(texts, b.Text)
			}
		}
	}
	require.Equal(t, []string{"keep working", "hello"}, texts[len(texts)-2:])
}

func TestInputDuringAutoCompactionSteersHostEventTrigger(t *testing.T) {
	c, ctx, _ := integratedController(t)
	started, release, prompts := make(chan struct{}), make(chan struct{}), make(chan string, 4)
	ag := compactingClient(t, started, release, prompts)
	trigger := Input{Text: "report", Origin: InputOriginResident, HostEvent: true}
	require.NoError(t, c.call(ctx, func() {
		c.turn.agent = ag
		require.NoError(t, c.beginCompact(&trigger))
	}))
	recv(t, ctx, (<-chan struct{})(started))
	require.NoError(t, c.Submit(ctx, Input{Text: "hello"}))

	close(release)
	// Both reach the first request: the report keeps its place before the input.
	require.Equal(t, "hello", recv(t, ctx, (<-chan string)(prompts)))
	waitIdle(t, c, ctx)
	require.Empty(t, prompts)
	msgs := ag.Messages()
	var texts []string
	for _, m := range msgs[len(msgs)-3:] {
		if b, ok := m.Content[len(m.Content)-1].(provider.TextBlock); ok && m.Role == provider.RoleUser {
			texts = append(texts, b.Text)
		}
	}
	require.Equal(t, []string{"report", "hello"}, texts)
}

func TestSteeringQueuedKeptWhenResumedTurnDoesNotStart(t *testing.T) {
	c, ctx, _ := integratedController(t)
	ag := core.NewAgent(providermocks.NewMockClient(t), "model", "", nil)
	require.NoError(t, c.call(ctx, func() {
		c.turn.agent = ag
		c.enqueue(Input{Text: "later", Origin: InputOriginUser, Mode: SubmitModeQueue})
		c.enqueue(Input{Text: "hello", Origin: InputOriginUser})
		// A start refused as busy hands nothing over.
		c.shellCancel = func() {}
		require.ErrorIs(t, c.startTurnSteeringQueued(Input{Text: "trigger", Origin: InputOriginGoal}), ErrBusy)
		c.shellCancel = nil
		require.Zero(t, ag.QueuedMessageCount())
		require.Equal(t, []string{"later", "hello"}, queuedTexts(c))
		// A start deferred by another compaction keeps the queue for its end.
		c.compact.busy = true
		require.NoError(t, c.startTurnSteeringQueued(Input{Text: "trigger", Origin: InputOriginGoal}))
		c.compact.busy = false
		require.Zero(t, ag.QueuedMessageCount())
		require.Equal(t, []string{"later", "hello", "trigger"}, queuedTexts(c))
	}))
}

func TestSteerQueuedIntoKeepsInputCoreRejects(t *testing.T) {
	c, ctx, _ := integratedController(t)
	ag := core.NewAgent(providermocks.NewMockClient(t), "model", "", nil)
	require.NoError(t, c.call(ctx, func() {
		c.turn.agent = ag
		c.enqueue(Input{Text: "  ", Origin: InputOriginUser})
		c.enqueue(Input{Text: "hello", Origin: InputOriginUser})
		c.steerQueuedInto(ag)
		require.Equal(t, []string{"  "}, queuedTexts(c))
		require.Equal(t, 1, ag.QueuedMessageCount())
	}))
}

func queuedTexts(c *Controller) []string {
	var texts []string
	for _, q := range c.turn.queue {
		texts = append(texts, q.Input.Text)
	}
	return texts
}

func TestQueueModeInputDuringAutoCompactionWaitsForTurnEnd(t *testing.T) {
	c, ctx, _ := integratedController(t)
	started, release, prompts := make(chan struct{}), make(chan struct{}), make(chan string, 4)
	ag := compactingClient(t, started, release, prompts)
	trigger := Input{Text: "keep working", Origin: InputOriginGoal}
	require.NoError(t, c.call(ctx, func() {
		c.turn.agent = ag
		require.NoError(t, c.beginCompact(&trigger))
	}))
	recv(t, ctx, (<-chan struct{})(started))
	require.NoError(t, c.Submit(ctx, Input{Text: "later", Mode: SubmitModeQueue}))

	close(release)
	require.Equal(t, "keep working", recv(t, ctx, (<-chan string)(prompts)))
	require.Equal(t, "later", recv(t, ctx, (<-chan string)(prompts)))
	waitIdle(t, c, ctx)
}

func TestDrainQueuedNoOpWhileBusy(t *testing.T) {
	c, ctx := newTestController(t)
	require.NoError(t, c.call(ctx, func() {
		c.enqueue(Input{Text: "queued"})
		c.turn.busy = true
		c.drainQueued()
		require.Len(t, c.turn.queue, 1)
		c.turn.busy = false
		c.compact.busy = true
		c.drainQueued()
		require.Len(t, c.turn.queue, 1)
		require.True(t, c.isBusy())
		require.Equal(t, RunStateCompacting, func() RunState { c.updateInfo(); return c.Info().Run }())
		c.compact.busy = false
	}))
}

func TestRescueEligibleTurnErrorRetriesOnNewAgent(t *testing.T) {
	c, ctx, confirm := integratedController(t)
	confirm.EXPECT().awaitPending(mock.Anything, mock.MatchedBy(func(r PendingRequest) bool { return r.Kind == "rescue" && r.Rescue != nil })).
		Return([]tools.QuestionAnswer{{Selected: []string{"openai/new"}}}, nil).Once()

	oldClient := providermocks.NewMockClient(t)
	failCurrentWork(oldClient)
	oldClient.EXPECT().Name().Return("openai").Maybe()
	oldClient.EXPECT().Stream(mock.Anything, mock.Anything).Return(nil, errors.New("http 429: rate limit")).Once()
	old := core.NewAgent(oldClient, "old", "", nil)
	old.MaxRetries = 0

	prompts := make(chan string, 1)
	newClient := providermocks.NewMockClient(t)
	failCurrentWork(newClient)
	newClient.EXPECT().Name().Return("openai").Maybe()
	newClient.EXPECT().Stream(mock.Anything, mock.Anything).RunAndReturn(func(ctx context.Context, req provider.Request) (<-chan provider.Event, error) {
		select {
		case prompts <- lastUserText(req):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return reply("ok"), nil
	}).Once()
	next := core.NewAgent(newClient, "new", "", nil)
	builder := newMockAgentBuilderLocal(t)
	builder.EXPECT().BuildAgentForRescue("openai", "new").Return(next, "openai", "new", nil).Once()
	require.NoError(t, c.call(ctx, func() { c.turn.agent = old; c.deps.AgentBuilder = builder }))

	require.NoError(t, c.Submit(ctx, Input{Text: "hello"}))
	require.Equal(t, "hello", recv(t, ctx, (<-chan string)(prompts)))
	waitIdle(t, c, ctx)
	var current *core.Agent
	require.NoError(t, c.call(ctx, func() { current = c.turn.agent }))
	require.Same(t, next, current)
	require.Equal(t, "new", c.Info().Model)
}

func TestNonRescueTurnErrorDoesNotRescue(t *testing.T) {
	require.True(t, rescueEligible(errors.New("HTTP 503 service unavailable")))
	require.False(t, rescueEligible(errors.New("http 400 bad request")))
	require.False(t, rescueEligible(nil))
}
