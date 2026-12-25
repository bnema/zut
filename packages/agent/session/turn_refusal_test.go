package session

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/bnema/zut/packages/agent/tools"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/provider/providermocks"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestRescueEligibleRefusal(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  *provider.RefusalError
		want bool
	}{
		{"plain", &provider.RefusalError{Provider: "anthropic"}, true},
		{"cyber", &provider.RefusalError{Provider: "anthropic", Category: "cyber"}, true},
		{"overflow_words", &provider.RefusalError{Provider: "anthropic", Explanation: "maximum context length"}, true},
		{"reasoning_extraction", &provider.RefusalError{Provider: "anthropic", Category: "reasoning_extraction", Explanation: "timeout 500"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, rescueEligible(fmt.Errorf("turn: %w", tc.err)))
		})
	}
}

// A rescued refusal retries the prompt on the new model, like other errors.
func TestRefusalRescueRetriesLikeOtherErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		fail func() (<-chan provider.Event, error)
	}{
		{"rate_limit", func() (<-chan provider.Event, error) { return nil, errors.New("http 429: rate limit") }},
		{"refusal", func() (<-chan provider.Event, error) {
			ch := make(chan provider.Event, 1)
			ch <- provider.EventDone{Stop: provider.StopError, Err: &provider.RefusalError{Provider: "anthropic"}}
			close(ch)
			return ch, nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, ctx, goal, confirm := rescueController(t)
			goal.EXPECT().goalAfterTurn(mock.Anything).Return().Once()
			confirm.EXPECT().awaitPending(mock.Anything, mock.MatchedBy(func(r PendingRequest) bool { return r.Kind == "rescue" })).
				Return([]tools.QuestionAnswer{{Custom: "openai/new"}}, nil).Once()
			failing := providermocks.NewMockClient(t)
			failCurrentWork(failing)
			failing.EXPECT().Name().Return("openai").Maybe()
			failing.EXPECT().Stream(mock.Anything, mock.Anything).RunAndReturn(func(context.Context, provider.Request) (<-chan provider.Event, error) {
				return tc.fail()
			}).Once()
			old := core.NewAgent(failing, "old", "", nil)
			old.MaxRetries = 0

			requests := make(chan provider.Request, 1)
			client := providermocks.NewMockClient(t)
			failCurrentWork(client)
			client.EXPECT().Name().Return("openai").Maybe()
			client.EXPECT().Stream(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req provider.Request) (<-chan provider.Event, error) {
				requests <- req
				return reply("ok"), nil
			}).Once()
			next := core.NewAgent(client, "new", "", nil)
			builder := newMockAgentBuilderLocal(t)
			builder.EXPECT().BuildAgentForRescue("openai", "new").RunAndReturn(func(string, string) (*core.Agent, string, string, error) {
				next.SetMessages(old.Messages())
				return next, "openai", "new", nil
			}).Once()
			require.NoError(t, c.call(ctx, func() { c.turn.agent = old; c.deps.AgentBuilder = builder }))

			require.NoError(t, c.Submit(ctx, Input{Text: "first"}))
			req := recv(t, ctx, (<-chan provider.Request)(requests))
			waitIdle(t, c, ctx)
			require.Equal(t, "first", lastUserText(req))
		})
	}
}
