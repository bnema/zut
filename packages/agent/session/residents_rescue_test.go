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

// failedStream ends a reply with a rescue-eligible error after content.
func failedStream(content ...provider.Content) <-chan provider.Event {
	ch := make(chan provider.Event, 1)
	ch <- provider.EventDone{Stop: provider.StopError, Err: errors.New("http 401"), Message: provider.Message{Role: provider.RoleAssistant, Content: content}}
	close(ch)
	return ch
}

// A retry after a partial reply still ends on the user's side, and the
// persisted messages stay equal to the live transcript.
func TestRescueRetryAfterPartialReply(t *testing.T) {
	for name, partial := range map[string]provider.Content{
		"text":      provider.TextBlock{Text: "partial"},
		"tool call": provider.ToolCallBlock{ID: "a", Name: "wait", Arguments: []byte(`{}`)},
	} {
		t.Run(name, func(t *testing.T) {
			c, ctx, goal, confirm := rescueController(t)
			goal.EXPECT().goalAfterTurn(mock.Anything).Return().Maybe()
			confirm.EXPECT().awaitPending(mock.Anything, mock.Anything).Return([]tools.QuestionAnswer{{Custom: "openai/new"}}, nil).Once()
			client := providermocks.NewMockClient(t)
			client.EXPECT().Name().Return("openai").Maybe()
			retried := make(chan provider.Request, 2)
			client.EXPECT().Stream(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req provider.Request) (<-chan provider.Event, error) {
				retried <- req
				return textReply("ok"), nil
			})
			next := core.NewAgent(client, "new", "", nil)
			var persisted []provider.Message
			record := func(m provider.Message) { persisted = append(persisted, m) }
			next.OnMessageAppended = record
			builder := newMockAgentBuilderLocal(t)
			builder.EXPECT().BuildAgentForRescue("openai", "new").Return(next, "openai", "new", nil).Once()
			old, _ := scriptedAgent(t, c, ctx, nil, func(int) <-chan provider.Event { return failedStream(partial) })
			old.OnMessageAppended = record
			require.NoError(t, c.call(ctx, func() {
				c.deps.AgentBuilder = builder
				c.enqueue(reportInput())
				c.drainQueued()
			}))
			req := recv(t, ctx, retried)
			waitIdle(t, c, ctx)
			require.Empty(t, retried)
			require.Equal(t, 1, reportCount(req))
			require.Equal(t, provider.RoleUser, req.Messages[len(req.Messages)-1].Role)
			require.Equal(t, 1, transcriptReports(next))
			require.Equal(t, next.Messages(), persisted)
			hidden := persisted[len(persisted)-2]
			require.Equal(t, provider.RoleUser, hidden.Role)
			require.Equal(t, "true", hidden.Meta[AutoCompactContinueMetaKey])
		})
	}
}

// An abort while the chosen rescue model is being built, or just after
// it was adopted, starts no retry. The built model is adopted either way.
func TestAbortWhileRescueAdoptsStartsNoTurn(t *testing.T) {
	for _, tc := range []struct {
		name            string
		report, adopted bool
	}{
		{name: "report while building", report: true},
		{name: "prompt while building"},
		{name: "report after adoption", report: true, adopted: true},
		{name: "prompt after adoption", adopted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, ctx, goal, confirm := rescueController(t)
			goal.EXPECT().goalOnAbort().Return().Once()
			reported := make(chan struct{}, 2)
			goal.EXPECT().goalAfterTurn(mock.Anything).Run(func(core.EvTurnEnd) { reported <- struct{}{} }).Once()
			confirm.EXPECT().awaitPending(mock.Anything, mock.Anything).Return([]tools.QuestionAnswer{{Custom: "openai/new"}}, nil).Once()
			confirm.EXPECT().denyAllPending("turn cancelled").Return().Once()
			client := providermocks.NewMockClient(t)
			failCurrentWork(client)
			client.EXPECT().Name().Return("openai").Maybe()
			next := core.NewAgent(client, "new", "", nil)
			building, release := make(chan struct{}), make(chan struct{})
			builder := newMockAgentBuilderLocal(t)
			builder.EXPECT().BuildAgentForRescue("openai", "new").RunAndReturn(func(string, string) (*core.Agent, string, string, error) {
				close(building)
				<-release
				return next, "openai", "new", nil
			}).Once()
			var streams int
			old, requests := scriptedAgent(t, c, ctx, nil, func(int) <-chan provider.Event {
				streams++
				if streams == 1 {
					return failedStream()
				}
				return textReply("ok")
			})
			require.NoError(t, c.call(ctx, func() {
				c.deps.AgentBuilder = builder
				if tc.adopted {
					// PersistModel runs on the actor as the model is adopted: an
					// abort there is ordered before the retry.
					store := newMockSessionStoreLocal(t)
					store.EXPECT().PersistModel("openai", "new").Run(func(string, string) { c.cancelTurn() }).Once()
					store.EXPECT().FlushSession().Return().Maybe()
					store.EXPECT().CurrentSessionPath().Return("").Maybe()
					store.EXPECT().CurrentGoal().Return(nil).Maybe()
					store.EXPECT().CurrentPlan().Return(nil).Maybe()
					store.EXPECT().CurrentGoalHistory().Return(nil).Maybe()
					c.deps.SessionStore = store
					// The replacement answers through the same client.
					next.Client = old.Client
				}
			}))
			if tc.report {
				require.NoError(t, c.call(ctx, func() { c.enqueue(reportInput()); c.drainQueued() }))
			} else {
				require.NoError(t, c.Submit(ctx, Input{Text: "go"}))
			}
			recv(t, ctx, requests)
			recv(t, ctx, (<-chan struct{})(building))
			if !tc.adopted {
				require.NoError(t, c.Abort(ctx))
			}
			close(release)
			recv(t, ctx, (<-chan struct{})(reported))
			waitIdle(t, c, ctx)
			require.Empty(t, requests, "aborted rescue must not retry")
			require.NoError(t, c.call(ctx, func() {
				require.Same(t, next, c.turn.agent)
				require.Empty(t, c.turn.held, "the report is already in the transcript")
			}))
		})
	}
}

// An aborted compaction rescue adopts the built model but never asks it for a
// summary.
func TestAbortWhileCompactionRescueBuildsSendsNoSummary(t *testing.T) {
	c, ctx, _, confirm := rescueController(t)
	confirm.EXPECT().awaitPending(mock.Anything, mock.Anything).Return([]tools.QuestionAnswer{{Custom: "openai/new"}}, nil).Once()
	// No Stream expectation: any request on the replacement fails the test.
	client := providermocks.NewMockClient(t)
	client.EXPECT().Name().Return("openai").Maybe()
	next := core.NewAgent(client, "new", "", nil)
	building, release := make(chan struct{}), make(chan struct{})
	builder := newMockAgentBuilderLocal(t)
	builder.EXPECT().BuildAgentForRescue("openai", "new").RunAndReturn(func(string, string) (*core.Agent, string, string, error) {
		close(building)
		<-release
		return next, "openai", "new", nil
	}).Once()
	old := rateLimitedAgent(t)
	for range 6 {
		old.AppendUserContext("original", nil)
	}
	events, err := c.Subscribe(ctx, 0)
	require.NoError(t, err)
	require.NoError(t, c.call(ctx, func() {
		c.turn.agent, c.deps.AgentBuilder = old, builder
		require.NoError(t, c.beginCompact(nil))
	}))
	recv(t, ctx, (<-chan struct{})(building))
	require.NoError(t, c.Abort(ctx))
	close(release)
	nextKinds(t, ctx, events, EvCompaction)
	require.Equal(t, "failed", nextKinds(t, ctx, events, EvCompaction).Data.(CompactionEvent).Phase)
	require.NoError(t, c.call(ctx, func() {
		require.Same(t, next, c.turn.agent)
		require.Equal(t, old.Messages(), next.Messages())
	}))
}
