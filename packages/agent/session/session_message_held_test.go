package session

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/bnema/zut/packages/agent/tools"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/provider/providermocks"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

const heldNote = `message from "other work" kept for the next turn`

// notesSoFar returns the notes published since events was last read.
func notesSoFar(t *testing.T, c *Controller, ctx context.Context, events <-chan Event) []Note {
	t.Helper()
	const end = "end of notes"
	require.NoError(t, c.call(ctx, func() { c.publish(EvNote, NoteEvent{Note: Note{Text: end}}) }))
	var notes []Note
	for {
		if note, ok := recv(t, ctx, events).Data.(NoteEvent); ok {
			if note.Note.Text == end {
				return notes
			}
			notes = append(notes, note.Note)
		}
	}
}

func TestIdleSessionMessageSurvivesFailedAgentBuild(t *testing.T) {
	c, ctx, _ := integratedController(t)
	client := providermocks.NewMockClient(t)
	failCurrentWork(client)
	client.EXPECT().Name().Return("test").Maybe()
	requests := make(chan provider.Request, 2)
	client.EXPECT().Stream(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req provider.Request) (<-chan provider.Event, error) {
		requests <- req
		return textReply("done"), nil
	}).Once()
	ag := core.NewAgent(client, "test", "", nil)
	builder := newMockAgentBuilderLocal(t)
	builder.EXPECT().BuildAgent().Return(nil, "", "", errors.New("no credentials")).Once()
	builder.EXPECT().BuildAgent().Return(ag, "p", "m", nil).Once()
	require.NoError(t, c.call(ctx, func() { c.deps.AgentBuilder = builder }))
	events, err := c.Subscribe(ctx, 0)
	require.NoError(t, err)

	require.NoError(t, c.Submit(ctx, sessionInput()))
	require.Equal(t, []Note{{Level: "warn", Text: heldNote}, {Level: "error", Text: "no credentials"}}, notesSoFar(t, c, ctx, events))
	require.Empty(t, waitingMessages(t, c, ctx))

	require.NoError(t, c.Submit(ctx, Input{Text: "next"}))
	require.Equal(t, 1, messageCount(recv(t, ctx, requests).Messages))
	waitIdle(t, c, ctx)
	require.Empty(t, requests)
	requireDelivered(t, ag)
}

// With --orchestrate a report waits in the controller queue while a session
// message joins the agent queue. A message accepted after the last boundary is
// still there when that report triggers compaction.
func TestStoppedCompactionHoldsMessageInAgentQueue(t *testing.T) {
	for name, declined := range map[string]bool{"aborted": false, "rescue declined": true} {
		t.Run(name, func(t *testing.T) {
			c, ctx, _ := integratedController(t)
			client := providermocks.NewMockClient(t)
			client.EXPECT().Name().Return("openai").Maybe()
			summarizing := make(chan struct{})
			client.EXPECT().Stream(mock.Anything, mock.Anything).RunAndReturn(func(run context.Context, _ provider.Request) (<-chan provider.Event, error) {
				if declined {
					return nil, errors.New("http 503 service unavailable")
				}
				close(summarizing)
				<-run.Done()
				return nil, run.Err()
			}).Once()
			ag := core.NewAgent(client, "model", "", nil)
			ag.MaxRetries = 0
			for range 6 {
				ag.AppendUserContext("original", nil)
			}
			events, err := c.Subscribe(ctx, 0)
			require.NoError(t, err)
			require.NoError(t, c.call(ctx, func() {
				c.deps.HeadlessOrchestrate = true
				c.turn.agent = ag
				c.turn.projection.ContextUsed, c.turn.projection.ContextMax = 90, 100
				if declined {
					c.attach = AttachStateAttached
					confirm := newMockconfirmSeam(t)
					confirm.EXPECT().awaitPending(mock.Anything, mock.Anything).Return(nil, tools.ErrQuestionsDeclined).Once()
					c.confirmSeam = confirm
					c.deps.AgentBuilder = newMockAgentBuilderLocal(t)
				}
				c.turn.busy = true
				c.enqueue(sessionInput())
				c.enqueue(reportInput())
				require.Equal(t, 1, ag.QueuedMessageCount())
				c.finishTurn(context.Background(), nil)
			}))
			if !declined {
				recv(t, ctx, (<-chan struct{})(summarizing))
				require.NoError(t, c.Abort(ctx))
			}
			waitIdle(t, c, ctx)
			snap, err := c.Snapshot(ctx)
			require.NoError(t, err)
			require.Empty(t, snap.Queue, "a headless run waits for an empty queue")
			require.NoError(t, c.call(ctx, func() {
				require.Zero(t, ag.QueuedMessageCount())
				require.Len(t, c.turn.held, 2)
				require.Equal(t, string(InputOriginInterSession), c.turn.held[0].Origin, "the older update goes first")
			}))
			require.Contains(t, notesSoFar(t, c, ctx, events), Note{Level: "warn", Text: heldNote})
		})
	}
}

// Other entries of the agent queue stay there, in order, with their metadata.
func TestHoldUpdatesKeepsOtherQueuedEntries(t *testing.T) {
	c, ctx, _ := integratedController(t)
	ag := core.NewAgent(providermocks.NewMockClient(t), "model", "", nil)
	first := core.QueuedMessage{Text: "mine", SubmissionSequence: 7, Meta: map[string]string{"k": "v"}}
	second := core.QueuedMessage{Text: "note", HostEvent: true}
	require.NoError(t, c.call(ctx, func() {
		c.turn.agent = ag
		ag.QueuePrompt(first)
		ag.QueuePrompt(queuedFrom(sessionInput(), sessionInput().Text))
		ag.QueuePrompt(second)
		c.holdUpdates()
	}))
	kept := ag.DrainQueuedMessages()
	require.Len(t, kept, 2)
	for i := range kept {
		kept[i].Accepted = time.Time{}
	}
	require.Equal(t, []core.QueuedMessage{first, second}, kept)
}

func TestHeldSessionMessageIsAnnouncedOnce(t *testing.T) {
	c, ctx, _ := integratedController(t)
	events, err := c.Subscribe(ctx, 0)
	require.NoError(t, err)
	require.NoError(t, c.call(ctx, func() {
		c.turn.agent = core.NewAgent(providermocks.NewMockClient(t), "model", "", nil)
		c.holdUpdate(sessionInput())
		c.holdUpdate(reportInput())
	}))
	require.Equal(t, []Note{{Level: "warn", Text: heldNote}}, notesSoFar(t, c, ctx, events))
	// Back into an agent queue, then held again by an agent swap.
	require.NoError(t, c.call(ctx, func() {
		for _, message := range c.turn.held {
			c.turn.agent.QueuePrompt(message)
		}
		c.turn.held = nil
		require.NoError(t, c.setAgent(core.NewAgent(providermocks.NewMockClient(t), "model", "", nil)))
		require.Len(t, c.turn.held, 2)
	}))
	require.Empty(t, notesSoFar(t, c, ctx, events))
	// An equal message sent again is a new one.
	require.NoError(t, c.call(ctx, func() { c.holdUpdate(sessionInput()) }))
	require.Len(t, notesSoFar(t, c, ctx, events), 1)
}

func TestHeldNoticeNeutralisesSender(t *testing.T) {
	for name, tc := range map[string]struct{ title, want string }{
		"control characters": {title: "a\nb\x1b[2J", want: `message from "a b [2J" kept for the next turn`},
		"no title":           {want: `message from "peer" kept for the next turn`},
	} {
		t.Run(name, func(t *testing.T) {
			meta := core.SessionMessageMeta(core.SessionMessageSender{ID: "peer", Title: tc.title})
			require.Equal(t, tc.want, heldNotice(core.QueuedMessage{Meta: meta}))
		})
	}
}

// A held update reaches the model with the time it was held, not the time of the
// turn that takes it.
func TestHeldUpdateKeepsItsTime(t *testing.T) {
	c, ctx, _ := integratedController(t)
	held := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	now := held
	ag, requests := scriptedAgent(t, c, ctx, nil, func(int) <-chan provider.Event { return textReply("done") })
	require.NoError(t, c.call(ctx, func() {
		c.deps.Clock = func() time.Time { return now }
		c.enqueue(sessionInput())
		c.enqueue(reportInput())
		// Neither the wait in the queue nor being held changes the time.
		now = held.Add(time.Hour)
		c.holdUpdates()
		now = held.Add(2 * time.Hour)
	}))
	require.NoError(t, c.Submit(ctx, Input{Text: "next"}))
	recv(t, ctx, requests)
	waitIdle(t, c, ctx)
	updates := 0
	for _, m := range ag.Messages() {
		if messageCount([]provider.Message{m})+reportCount(provider.Request{Messages: []provider.Message{m}}) > 0 {
			require.Equal(t, held, m.Time)
			updates++
		}
	}
	require.Equal(t, 2, updates)
}
