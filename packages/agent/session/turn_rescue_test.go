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

// rescueController wires real TURN/COMPACT with a strict goal mock: every
// goalAfterTurn call must be expected by the test.
func rescueController(t *testing.T) (*Controller, context.Context, *mockgoalSeam, *mockconfirmSeam) {
	t.Helper()
	c, ctx := newTestController(t)
	goal, confirm := mockRescueSeams(t, c, ctx)
	return c, ctx, goal, confirm
}

// mockRescueSeams installs the seams of rescueController on c.
func mockRescueSeams(t *testing.T, c *Controller, ctx context.Context) (*mockgoalSeam, *mockconfirmSeam) {
	t.Helper()
	goal := newMockgoalSeam(t)
	goal.EXPECT().goalBeforeTurn(mock.Anything).Return().Maybe()
	confirm := newMockconfirmSeam(t)
	require.NoError(t, c.call(ctx, func() {
		c.goalSeam, c.confirmSeam = goal, confirm
		c.settings.title = "t"
	}))
	return goal, confirm
}

// rateLimitedAgent fails its single stream with a rescue-eligible error.
func rateLimitedAgent(t *testing.T) *core.Agent {
	client := providermocks.NewMockClient(t)
	failCurrentWork(client)
	client.EXPECT().Name().Return("openai").Maybe()
	client.EXPECT().Stream(mock.Anything, mock.Anything).Return(nil, errors.New("http 429: rate limit")).Once()
	ag := core.NewAgent(client, "old", "", nil)
	ag.MaxRetries = 0
	return ag
}

// promptAgent replies to every stream and reports the prompt text.
func promptAgent(t *testing.T, prompts chan<- string) *core.Agent {
	client := providermocks.NewMockClient(t)
	failCurrentWork(client)
	client.EXPECT().Name().Return("openai").Maybe()
	client.EXPECT().Stream(mock.Anything, mock.Anything).RunAndReturn(func(ctx context.Context, req provider.Request) (<-chan provider.Event, error) {
		select {
		case prompts <- lastUserText(req):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return reply("ok"), nil
	})
	return core.NewAgent(client, "new", "", nil)
}

func TestSubmitDuringTurnRescueSteersRetry(t *testing.T) {
	c, ctx, goal, confirm := rescueController(t)
	// The retry carries "second", so one successful turn end is reported.
	goal.EXPECT().goalAfterTurn(mock.MatchedBy(func(e core.EvTurnEnd) bool { return e.Err == nil })).Return().Once()
	asked, answer := make(chan struct{}), make(chan struct{})
	confirm.EXPECT().awaitPending(mock.Anything, mock.MatchedBy(func(r PendingRequest) bool { return r.Kind == "rescue" })).
		RunAndReturn(func(context.Context, PendingRequest) ([]tools.QuestionAnswer, error) {
			close(asked)
			<-answer
			return []tools.QuestionAnswer{{Custom: "openai/new"}}, nil
		}).Once()
	prompts := make(chan string, 2)
	next := promptAgent(t, prompts)
	builder := newMockAgentBuilderLocal(t)
	builder.EXPECT().BuildAgentForRescue("openai", "new").Return(next, "openai", "new", nil).Once()
	require.NoError(t, c.call(ctx, func() { c.turn.agent = rateLimitedAgent(t); c.deps.AgentBuilder = builder }))

	require.NoError(t, c.Submit(ctx, Input{Text: "first"}))
	recv(t, ctx, (<-chan struct{})(asked))
	require.Equal(t, RunStateRunning, c.Info().Run)
	require.NoError(t, c.Submit(ctx, Input{Text: "second"}))
	snap, err := c.Snapshot(ctx)
	require.NoError(t, err)
	require.Len(t, snap.Queue, 1)
	close(answer)
	// The first retried request already carries the input typed meanwhile.
	require.Equal(t, "second", recv(t, ctx, (<-chan string)(prompts)))
	waitIdle(t, c, ctx)
	require.Empty(t, prompts)
	var texts []string
	for _, m := range next.Messages() {
		if b, ok := m.Content[len(m.Content)-1].(provider.TextBlock); ok && m.Role == provider.RoleUser {
			texts = append(texts, b.Text)
		}
	}
	require.Equal(t, []string{"first", "second"}, texts[len(texts)-2:])
}

func TestQueueModeSubmitDuringTurnRescueRunsAfterRetry(t *testing.T) {
	c, ctx, goal, confirm := rescueController(t)
	goal.EXPECT().goalAfterTurn(mock.MatchedBy(func(e core.EvTurnEnd) bool { return e.Err == nil })).Return().Once()
	asked, answer := make(chan struct{}), make(chan struct{})
	confirm.EXPECT().awaitPending(mock.Anything, mock.MatchedBy(func(r PendingRequest) bool { return r.Kind == "rescue" })).
		RunAndReturn(func(context.Context, PendingRequest) ([]tools.QuestionAnswer, error) {
			close(asked)
			<-answer
			return []tools.QuestionAnswer{{Custom: "openai/new"}}, nil
		}).Once()
	prompts := make(chan string, 2)
	next := promptAgent(t, prompts)
	builder := newMockAgentBuilderLocal(t)
	builder.EXPECT().BuildAgentForRescue("openai", "new").Return(next, "openai", "new", nil).Once()
	require.NoError(t, c.call(ctx, func() { c.turn.agent = rateLimitedAgent(t); c.deps.AgentBuilder = builder }))

	require.NoError(t, c.Submit(ctx, Input{Text: "first"}))
	recv(t, ctx, (<-chan struct{})(asked))
	require.NoError(t, c.Submit(ctx, Input{Text: "second", Mode: SubmitModeQueue}))
	close(answer)
	require.Equal(t, "first", recv(t, ctx, (<-chan string)(prompts)))
	require.Equal(t, "second", recv(t, ctx, (<-chan string)(prompts)))
	waitIdle(t, c, ctx)
}

func TestFailedTurnRescueReportsOriginalEndOnce(t *testing.T) {
	c, ctx, goal, confirm := rescueController(t)
	reported := make(chan core.EvTurnEnd, 2)
	goal.EXPECT().goalAfterTurn(mock.Anything).Run(func(e core.EvTurnEnd) { reported <- e }).Once()
	confirm.EXPECT().awaitPending(mock.Anything, mock.Anything).Return(nil, ErrNotAttached).Once()
	require.NoError(t, c.call(ctx, func() { c.turn.agent = rateLimitedAgent(t); c.deps.AgentBuilder = newMockAgentBuilderLocal(t) }))
	require.NoError(t, c.Submit(ctx, Input{Text: "first"}))
	end := recv(t, ctx, (<-chan core.EvTurnEnd)(reported))
	require.ErrorContains(t, end.Err, "rate limit")
	waitIdle(t, c, ctx)
	require.Empty(t, reported)
}

func TestSuccessfulTurnRescueReportsRetryEndOnce(t *testing.T) {
	c, ctx, goal, confirm := rescueController(t)
	reported := make(chan core.EvTurnEnd, 2)
	goal.EXPECT().goalAfterTurn(mock.Anything).Run(func(e core.EvTurnEnd) { reported <- e }).Once()
	confirm.EXPECT().awaitPending(mock.Anything, mock.Anything).Return([]tools.QuestionAnswer{{Selected: []string{"openai/new"}}}, nil).Once()
	prompts := make(chan string, 1)
	builder := newMockAgentBuilderLocal(t)
	builder.EXPECT().BuildAgentForRescue("openai", "new").Return(promptAgent(t, prompts), "openai", "new", nil).Once()
	require.NoError(t, c.call(ctx, func() { c.turn.agent = rateLimitedAgent(t); c.deps.AgentBuilder = builder }))
	require.NoError(t, c.Submit(ctx, Input{Text: "first"}))
	require.Equal(t, "first", recv(t, ctx, (<-chan string)(prompts)))
	require.NoError(t, recv(t, ctx, (<-chan core.EvTurnEnd)(reported)).Err)
	waitIdle(t, c, ctx)
	require.Empty(t, reported)
}

func TestCompactionNonEligibleErrorSkipsRescue(t *testing.T) {
	c, ctx := newTestController(t)
	turn := lane9Turn(t, c, ctx)
	turn.EXPECT().currentAgent().Return(failingAgent(t)).Maybe()
	drained := make(chan struct{})
	turn.EXPECT().drainQueued().RunAndReturn(func() { close(drained) }).Once()
	// No awaitPending expectation: a rescue prompt fails the test.
	confirm := newMockconfirmSeam(t)
	require.NoError(t, c.call(ctx, func() { c.confirmSeam = confirm; c.deps.AgentBuilder = newMockAgentBuilderLocal(t) }))
	events, err := c.Subscribe(ctx, 0)
	require.NoError(t, err)
	require.NoError(t, c.Compact(ctx))
	nextKinds(t, ctx, events, EvCompaction)
	require.Equal(t, "failed", nextKinds(t, ctx, events, EvCompaction).Data.(CompactionEvent).Phase)
	recv(t, ctx, (<-chan struct{})(drained))
}

func TestCompactionPromptStartFailureRequeuedAtFront(t *testing.T) {
	c, ctx := newTestController(t)
	turn := lane9Turn(t, c, ctx)
	turn.EXPECT().currentAgent().Return(lane9Agent(t)).Maybe()
	next := Input{Text: "pending", Origin: InputOriginUser}
	turn.EXPECT().startTurnSteeringQueued(next).Return(errors.New("no agent")).Once()
	requeued := make(chan struct{})
	turn.EXPECT().enqueueFront(next).RunAndReturn(func(Input) { close(requeued) }).Once()
	drained := make(chan struct{})
	turn.EXPECT().drainQueued().RunAndReturn(func() { close(drained) }).Once()
	events, err := c.Subscribe(ctx, 0)
	require.NoError(t, err)
	require.NoError(t, c.call(ctx, func() { require.NoError(t, c.beginCompact(&next)) }))
	defer recv(t, ctx, (<-chan struct{})(drained))
	note := nextKinds(t, ctx, events, EvNote)
	select {
	case <-requeued:
	default:
		t.Fatal("note emitted before the prompt was re-queued")
	}
	require.Contains(t, note.Data.(NoteEvent).Note.Text, "no agent")
}

func TestAbortDuringCompactionRescueCleansPendingAndHoldsPrompt(t *testing.T) {
	c, ctx := newTestController(t)
	client := providermocks.NewMockClient(t)
	client.EXPECT().Name().Return("openai").Maybe()
	client.EXPECT().Stream(mock.Anything, mock.Anything).Return(nil, errors.New("http 503 service unavailable")).Once()
	ag := core.NewAgent(client, "model", "", nil)
	for range 6 {
		ag.AppendUserContext("original", nil)
	}
	before := ag.Messages()
	trigger := Input{Text: "first", Origin: InputOriginUser}
	events, err := c.Subscribe(ctx, 0)
	require.NoError(t, err)
	// Real CONFIRM cluster: the rescue registers a pending request.
	require.NoError(t, c.call(ctx, func() {
		c.attach = AttachStateAttached
		c.settings.title = "t"
		c.turn.agent = ag
		c.deps.AgentBuilder = newMockAgentBuilderLocal(t)
		c.enqueue(Input{Text: "second"})
		require.NoError(t, c.beginCompact(&trigger))
	}))
	pending := nextKinds(t, ctx, events, EvPending).Data.(PendingEvent).Pending
	require.Equal(t, "rescue", pending.Kind)
	require.NoError(t, c.Abort(ctx))
	require.Equal(t, pending.ID, nextKinds(t, ctx, events, EvPendingResolved).Data.(PendingResolvedEvent).ID)
	require.Equal(t, "failed", nextKinds(t, ctx, events, EvCompaction).Data.(CompactionEvent).Phase)
	snap, err := c.Snapshot(ctx)
	require.NoError(t, err)
	require.Empty(t, snap.Pending)
	require.Equal(t, RunStateIdle, snap.Info.Run)
	require.Len(t, snap.Queue, 2)
	require.Equal(t, "first", snap.Queue[0].Input.Text)
	require.Equal(t, "second", snap.Queue[1].Input.Text)
	require.Equal(t, before, ag.Messages())
	require.Equal(t, "queued prompts held; they run on your next message", nextKinds(t, ctx, events, EvNote).Data.(NoteEvent).Note.Text)
}

// GO-004: after an aborted compaction rescue, the next message drains the
// held queue in order.
func TestSubmitAfterAbortedRescueRunsQueueInOrder(t *testing.T) {
	c, ctx := newTestController(t)
	goal := newMockgoalSeam(t)
	goal.EXPECT().goalBeforeTurn(mock.Anything).Return().Maybe()
	goal.EXPECT().goalAfterTurn(mock.Anything).Return().Maybe()
	prompts := make(chan string, 3)
	client := providermocks.NewMockClient(t)
	failCurrentWork(client)
	client.EXPECT().Name().Return("openai").Maybe()
	calls := 0
	client.EXPECT().Stream(mock.Anything, mock.Anything).RunAndReturn(func(ctx context.Context, req provider.Request) (<-chan provider.Event, error) {
		calls++
		if calls == 1 {
			return nil, errors.New("http 503 service unavailable")
		}
		select {
		case prompts <- lastUserText(req):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return reply("ok"), nil
	})
	ag := core.NewAgent(client, "model", "", nil)
	ag.MaxRetries = 0
	for range 6 {
		ag.AppendUserContext("original", nil)
	}
	trigger := Input{Text: "first", Origin: InputOriginUser}
	events, err := c.Subscribe(ctx, 0)
	require.NoError(t, err)
	require.NoError(t, c.call(ctx, func() {
		c.goalSeam = goal
		c.attach = AttachStateAttached
		c.settings.title = "t"
		c.turn.agent = ag
		c.deps.AgentBuilder = newMockAgentBuilderLocal(t)
		c.enqueue(Input{Text: "second"})
		require.NoError(t, c.beginCompact(&trigger))
	}))
	nextKinds(t, ctx, events, EvPending)
	require.NoError(t, c.Abort(ctx))
	nextKinds(t, ctx, events, EvNote)
	require.NoError(t, c.Submit(ctx, Input{Text: "third"}))
	require.Equal(t, "first", recv(t, ctx, (<-chan string)(prompts)))
	require.Equal(t, "second", recv(t, ctx, (<-chan string)(prompts)))
	require.Equal(t, "third", recv(t, ctx, (<-chan string)(prompts)))
	waitIdle(t, c, ctx)
}

// GO-005: a failed rescue with queued input reports exactly one turn end.
func TestFailedRescueWithQueuedInputReportsOnce(t *testing.T) {
	c, ctx, goal, confirm := rescueController(t)
	reported := make(chan core.EvTurnEnd, 3)
	goal.EXPECT().goalAfterTurn(mock.Anything).Run(func(e core.EvTurnEnd) { reported <- e }).Once()
	asked, answer := make(chan struct{}), make(chan struct{})
	confirm.EXPECT().awaitPending(mock.Anything, mock.Anything).RunAndReturn(func(context.Context, PendingRequest) ([]tools.QuestionAnswer, error) {
		close(asked)
		<-answer
		return nil, errors.New("declined")
	}).Once()
	prompts := make(chan string, 1)
	client := providermocks.NewMockClient(t)
	failCurrentWork(client)
	client.EXPECT().Name().Return("openai").Maybe()
	calls := 0
	client.EXPECT().Stream(mock.Anything, mock.Anything).RunAndReturn(func(ctx context.Context, req provider.Request) (<-chan provider.Event, error) {
		calls++
		if calls == 1 {
			return nil, errors.New("http 429: rate limit")
		}
		select {
		case prompts <- lastUserText(req):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return reply("ok"), nil
	}).Twice()
	ag := core.NewAgent(client, "old", "", nil)
	ag.MaxRetries = 0
	require.NoError(t, c.call(ctx, func() { c.turn.agent = ag; c.deps.AgentBuilder = newMockAgentBuilderLocal(t) }))
	require.NoError(t, c.Submit(ctx, Input{Text: "first"}))
	recv(t, ctx, (<-chan struct{})(asked))
	require.NoError(t, c.Submit(ctx, Input{Text: "second"}))
	close(answer)
	require.Equal(t, "second", recv(t, ctx, (<-chan string)(prompts)))
	require.NoError(t, recv(t, ctx, (<-chan core.EvTurnEnd)(reported)).Err)
	waitIdle(t, c, ctx)
	require.Empty(t, reported)
}

func TestDeclinedTurnRescueKeepsOriginalErrorAndDrainsQueue(t *testing.T) {
	c, ctx, goal, _ := rescueController(t)
	reported := make(chan core.EvTurnEnd, 3)
	goal.EXPECT().goalAfterTurn(mock.Anything).Run(func(e core.EvTurnEnd) { reported <- e }).Once()
	prompts := make(chan string, 1)
	client := providermocks.NewMockClient(t)
	failCurrentWork(client)
	client.EXPECT().Name().Return("openai").Maybe()
	calls := 0
	client.EXPECT().Stream(mock.Anything, mock.Anything).RunAndReturn(func(ctx context.Context, req provider.Request) (<-chan provider.Event, error) {
		calls++
		if calls == 1 {
			return nil, errors.New("http 429: rate limit")
		}
		select {
		case prompts <- lastUserText(req):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return reply("ok"), nil
	}).Twice()
	ag := core.NewAgent(client, "old", "", nil)
	ag.MaxRetries = 0
	// Strict builder mock: a declined rescue must never swap the model.
	require.NoError(t, c.call(ctx, func() {
		c.confirmSeam = c
		c.attach = AttachStateAttached
		c.turn.agent = ag
		c.deps.AgentBuilder = newMockAgentBuilderLocal(t)
	}))
	events, err := c.Subscribe(ctx, 0)
	require.NoError(t, err)
	require.NoError(t, c.Submit(ctx, Input{Text: "first"}))
	var id string
	for id == "" {
		ev := recv(t, ctx, (<-chan Event)(events))
		if pe, ok := ev.Data.(PendingEvent); ok && ev.Kind == EvPending && pe.Pending.Kind == "rescue" {
			id = pe.Pending.ID
		}
	}
	require.NoError(t, c.Submit(ctx, Input{Text: "second"}))
	require.NoError(t, c.AnswerQuestion(ctx, id, nil))
	require.Equal(t, "second", recv(t, ctx, (<-chan string)(prompts)))
	require.NoError(t, recv(t, ctx, (<-chan core.EvTurnEnd)(reported)).Err)
	waitIdle(t, c, ctx)
	require.Empty(t, reported)
	for {
		select {
		case ev := <-events:
			if n, ok := ev.Data.(NoteEvent); ok {
				require.NotContains(t, n.Note.Text, "rescue")
			}
			continue
		default:
		}
		break
	}
}

func TestDeclinedTurnRescueAloneReportsOriginalError(t *testing.T) {
	c, ctx, goal, _ := rescueController(t)
	reported := make(chan core.EvTurnEnd, 2)
	goal.EXPECT().goalAfterTurn(mock.Anything).Run(func(e core.EvTurnEnd) { reported <- e }).Once()
	require.NoError(t, c.call(ctx, func() {
		c.confirmSeam = c
		c.attach = AttachStateAttached
		c.turn.agent = rateLimitedAgent(t)
		c.deps.AgentBuilder = newMockAgentBuilderLocal(t)
	}))
	events, err := c.Subscribe(ctx, 0)
	require.NoError(t, err)
	require.NoError(t, c.Submit(ctx, Input{Text: "first"}))
	for {
		ev := recv(t, ctx, (<-chan Event)(events))
		if pe, ok := ev.Data.(PendingEvent); ok && ev.Kind == EvPending {
			require.NoError(t, c.AnswerQuestion(ctx, pe.Pending.ID, nil))
			break
		}
	}
	require.ErrorContains(t, recv(t, ctx, (<-chan core.EvTurnEnd)(reported)).Err, "rate limit")
	waitIdle(t, c, ctx)
	require.Empty(t, reported)
}

func TestPredictNextPromptRescueLifecycle(t *testing.T) {
	for _, outcome := range []string{"success", "declined", "failed retry"} {
		t.Run(outcome, func(t *testing.T) {
			c, ctx, goal, confirm := rescueController(t)
			goal.EXPECT().goalAfterTurn(mock.MatchedBy(func(end core.EvTurnEnd) bool {
				return (end.Err == nil) == (outcome == "success")
			})).Return().Once()
			asked, answer := make(chan struct{}), make(chan struct{})
			confirm.EXPECT().awaitPending(mock.Anything, mock.MatchedBy(func(r PendingRequest) bool { return r.Kind == "rescue" })).
				RunAndReturn(func(rescueCtx context.Context, _ PendingRequest) ([]tools.QuestionAnswer, error) {
					close(asked)
					select {
					case <-answer:
					case <-rescueCtx.Done():
						return nil, rescueCtx.Err()
					}
					if outcome == "declined" {
						return nil, tools.ErrQuestionsDeclined
					}
					return []tools.QuestionAnswer{{Custom: "openai/new"}}, nil
				}).Once()
			builder := newMockAgentBuilderLocal(t)
			started, release := make(chan struct{}), make(chan struct{})
			client := providermocks.NewMockClient(t)
			if outcome != "declined" {
				client.EXPECT().Name().Return("openai").Maybe()
				client.EXPECT().Stream(mock.Anything, mock.Anything).RunAndReturn(func(turnCtx context.Context, _ provider.Request) (<-chan provider.Event, error) {
					close(started)
					select {
					case <-release:
					case <-turnCtx.Done():
						return nil, turnCtx.Err()
					}
					if outcome == "failed retry" {
						return nil, errors.New("retry failed")
					}
					return reply("turn reply"), nil
				}).Once()
				ag := core.NewAgent(client, "new", "", nil)
				ag.MaxRetries = 0
				builder.EXPECT().BuildAgentForRescue("openai", "new").Return(ag, "openai", "new", nil).Once()
			}
			old := rateLimitedAgent(t)
			require.NoError(t, c.call(ctx, func() { c.turn.agent, c.deps.AgentBuilder = old, builder }))
			require.NoError(t, c.Submit(ctx, Input{Text: "first"}))
			waitStarted(t, ctx, asked)
			assertSkipped := func() {
				t.Helper()
				text, err := c.PredictNextPrompt(ctx)
				require.NoError(t, err)
				require.Empty(t, text)
			}
			assertSkipped() // Waiting for the rescue model choice.
			close(answer)
			if outcome != "declined" {
				waitStarted(t, ctx, started)
				assertSkipped() // The retry is still running.
				close(release)
			}
			waitIdle(t, c, ctx)
			// The published Info leaves the rescue's busy state too.
			require.Equal(t, RunStateIdle, c.Info().Run)
			if outcome != "success" {
				assertSkipped()
				return
			}
			client.EXPECT().Stream(mock.Anything, mock.Anything).Return(reply("run the tests"), nil).Once()
			text, err := c.PredictNextPrompt(ctx)
			require.NoError(t, err)
			require.Equal(t, "run the tests", text)
		})
	}
}
