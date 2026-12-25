package session

import (
	"context"
	"testing"
	"testing/synctest"

	"github.com/bnema/zut/packages/agent/tools"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/provider/providermocks"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// textCount counts the text blocks of messages that are exactly text.
func textCount(messages []provider.Message, text string) int {
	n := 0
	for _, m := range messages {
		for _, block := range m.Content {
			if b, ok := block.(provider.TextBlock); ok && b.Text == text {
				n++
			}
		}
	}
	return n
}

// The input of a failed turn is already in the transcript, so the rescue model
// gets it once, whatever started the turn and wherever the reply broke off.
func TestRescueSendsPromptOnce(t *testing.T) {
	for name, in := range map[string]Input{
		"user":       {Text: "first", Origin: InputOriginUser},
		"goal":       {Text: "first", Origin: InputOriginGoal},
		"scheduler":  {Text: "first", Origin: InputOriginScheduler},
		"host event": {Text: "first", HostEvent: true},
	} {
		for reply, partial := range map[string][]provider.Content{
			"no reply":     nil,
			"partial text": {provider.TextBlock{Text: "partial"}},
			"tool call":    {provider.ToolCallBlock{ID: "a", Name: "wait", Arguments: []byte(`{}`)}},
		} {
			t.Run(name+"/"+reply, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					c, ctx := newSyncTestController(t)
					goal, confirm := mockRescueSeams(t, c, ctx)
					goal.EXPECT().goalAfterTurn(mock.Anything).Return().Maybe()
					// The first rescue model fails too.
					confirm.EXPECT().awaitPending(mock.Anything, mock.Anything).Return([]tools.QuestionAnswer{{Custom: "openai/new"}}, nil).Twice()
					var persisted []provider.Message
					record := func(m provider.Message) { persisted = append(persisted, m) }
					old, _ := scriptedAgent(t, c, ctx, nil, func(int) <-chan provider.Event { return failedStream(partial...) })
					old.OnMessageAppended = record
					var retried []provider.Request
					client := providermocks.NewMockClient(t)
					failCurrentWork(client)
					client.EXPECT().Name().Return("openai").Maybe()
					client.EXPECT().Stream(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req provider.Request) (<-chan provider.Event, error) {
						retried = append(retried, req)
						if len(retried) == 1 {
							return failedStream(partial...), nil
						}
						return textReply("ok"), nil
					})
					builder := newMockAgentBuilderLocal(t)
					var last *core.Agent
					builder.EXPECT().BuildAgentForRescue("openai", "new").RunAndReturn(func(string, string) (*core.Agent, string, string, error) {
						last = core.NewAgent(client, "new", "", nil)
						last.OnMessageAppended = record
						return last, "openai", "new", nil
					}).Twice()
					events, err := c.Subscribe(ctx, 0)
					require.NoError(t, err)
					require.NoError(t, c.call(ctx, func() {
						c.deps.AgentBuilder = builder
						c.enqueue(in)
						c.drainQueued()
					}))
					synctest.Wait()

					require.Len(t, retried, 2)
					for _, req := range retried {
						require.Equal(t, 1, textCount(req.Messages, "first"))
						require.Equal(t, provider.RoleUser, req.Messages[len(req.Messages)-1].Role)
					}
					require.Equal(t, 1, textCount(last.Messages(), "first"))
					require.Equal(t, last.Messages(), persisted)
					shown := 0
					for len(events) > 0 {
						if e, ok := (<-events).Agent.(core.EvUserMessage); ok {
							shown += textCount([]provider.Message{e.Message}, "first")
						}
					}
					require.Equal(t, 1, shown, "clients show the prompt once")
					require.Equal(t, RunStateIdle, c.Info().Run)
				})
			})
		}
	}
}

// A retry that waits in the queue, such as after a stopped compaction, neither
// repeats its prompt nor swallows the messages queued with it.
func TestQueuedRescueRetryOnlyContinues(t *testing.T) {
	for name, tc := range map[string]struct {
		queue    []Input
		requests int
	}{
		"alone":              {[]Input{{Text: "first", Origin: InputOriginUser, delivered: true}}, 1},
		"with a new message": {[]Input{{Text: "first", Origin: InputOriginUser, delivered: true}, {Text: "second", Origin: InputOriginUser}}, 1},
		// Another turn answers the whole transcript: nothing is left to retry.
		"behind another turn": {[]Input{{Text: "first", Origin: InputOriginScheduler, delivered: true}, {Text: "second", Origin: InputOriginUser}}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, ctx := newSyncTestController(t)
				goal, _ := mockRescueSeams(t, c, ctx)
				goal.EXPECT().goalAfterTurn(mock.Anything).Return().Maybe()
				ag, requests := scriptedAgent(t, c, ctx, nil, func(int) <-chan provider.Event { return textReply("ok") })
				ag.AppendUserContext("first", nil)
				require.NoError(t, c.call(ctx, func() {
					for _, in := range tc.queue {
						c.enqueue(in)
					}
					c.drainQueued()
				}))
				synctest.Wait()
				require.Len(t, requests, tc.requests)
				require.Equal(t, 1, textCount(ag.Messages(), "first"))
				require.Equal(t, len(tc.queue)-1, textCount(ag.Messages(), "second"))
				require.Zero(t, textCount(ag.Messages(), rescueContinuePrompt))
				require.NoError(t, c.call(ctx, func() { require.Empty(t, c.turn.queue) }))
			})
		})
	}
}

// A waiting retry cannot be pulled back to the editor, where sending it again
// would repeat the prompt.
func TestQueuedRescueRetryIsNotADraft(t *testing.T) {
	c, ctx := newTestController(t)
	require.NoError(t, c.call(ctx, func() { c.enqueue(Input{Text: "first", Origin: InputOriginUser, delivered: true}) }))
	_, err := c.SlideBackQueued(ctx)
	require.ErrorIs(t, err, ErrUnknownRequest)
	require.NoError(t, c.call(ctx, func() { require.Len(t, c.turn.queue, 1) }))
}
