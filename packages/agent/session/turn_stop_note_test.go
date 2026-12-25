package session

import (
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/bnema/zut/packages/agent/tools"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/provider/providermocks"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func stopStream(stop provider.StopReason, err error) <-chan provider.Event {
	ch := make(chan provider.Event, 1)
	ch <- provider.EventDone{Stop: stop, Err: err, Message: provider.Message{Role: provider.RoleAssistant}}
	close(ch)
	return ch
}

// errorNotes reads events until the turn has ended for good and returns the
// error notes published on the way, and how many model requests started after
// the last of them.
func errorNotes(t *testing.T, c *Controller, ctx context.Context, events <-chan Event) (notes []string, requestsAfter int) {
	t.Helper()
	waitIdle(t, c, ctx)
	snap, err := c.Snapshot(ctx)
	require.NoError(t, err)
	for {
		ev := recv(t, ctx, events)
		if n, ok := ev.Data.(NoteEvent); ok && n.Note.Level == "error" {
			notes = append(notes, n.Note.Text)
			requestsAfter = 0
		}
		if _, ok := ev.Agent.(core.EvRequestStarted); ok {
			requestsAfter++
		}
		if ev.Seq >= snap.Seq {
			return notes, requestsAfter
		}
	}
}

func TestProviderStopIsShownWithoutRescue(t *testing.T) {
	extraction := &provider.RefusalError{Provider: "anthropic", Category: "reasoning_extraction"}
	unknown := &provider.StopReasonError{Provider: "anthropic", StopReason: "brand_new"}
	for _, tc := range []struct {
		name   string
		stream func() <-chan provider.Event
		calls  int
		want   string
		queued bool
	}{
		{"refusal", func() <-chan provider.Event { return stopStream(provider.StopError, extraction) }, 1, extraction.Error(), false},
		{"refusal_with_queued_input", func() <-chan provider.Event { return stopStream(provider.StopError, extraction) }, 1, extraction.Error(), true},
		{"unknown_stop", func() <-chan provider.Event { return stopStream(provider.StopError, unknown) }, 1, unknown.Error(), false},
		{"incomplete_turn", func() <-chan provider.Event { return stopStream(provider.StopEnd, nil) }, 2, core.ErrIncompleteTurn.Error(), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, ctx, goal, _ := rescueController(t)
			goal.EXPECT().goalAfterTurn(mock.Anything).Return().Maybe()
			release := make(chan struct{})
			client := providermocks.NewMockClient(t)
			failCurrentWork(client)
			client.EXPECT().Name().Return("test").Maybe()
			calls := 0
			client.EXPECT().Stream(mock.Anything, mock.Anything).RunAndReturn(func(context.Context, provider.Request) (<-chan provider.Event, error) {
				<-release
				calls++
				if calls > tc.calls {
					return reply("ok"), nil
				}
				return tc.stream(), nil
			})
			ag := core.NewAgent(client, "test", "", nil)
			require.NoError(t, c.call(ctx, func() { c.turn.agent = ag }))
			events, err := c.Subscribe(ctx, 0)
			require.NoError(t, err)
			require.NoError(t, c.Submit(ctx, Input{Text: "first"}))
			if tc.queued {
				// A failed turn drops queued user prompts, not scheduled ones.
				require.NoError(t, c.Submit(ctx, Input{Text: "second", Origin: InputOriginScheduler, Mode: SubmitModeQueue}))
			}
			close(release)
			notes, requestsAfter := errorNotes(t, c, ctx, events)
			require.Equal(t, []string{tc.want}, notes)
			if tc.queued {
				require.Equal(t, 1, requestsAfter, "the queued turn runs after the note")
			} else {
				require.Zero(t, requestsAfter)
			}
		})
	}
}

func TestRefusalIsShownWhenRescueDoesNotRetry(t *testing.T) {
	refusal := &provider.RefusalError{Provider: "anthropic", Category: "cyber"}
	for _, tc := range []struct {
		name    string
		answers []tools.QuestionAnswer
		err     error
		want    []string
	}{
		{"declined", nil, tools.ErrQuestionsDeclined, []string{refusal.Error()}},
		{"failed", []tools.QuestionAnswer{{Custom: "nonsense"}}, nil, []string{"rescue failed: invalid rescue model", refusal.Error()}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, ctx, goal, confirm := rescueController(t)
			goal.EXPECT().goalAfterTurn(mock.Anything).Return().Once()
			confirm.EXPECT().awaitPending(mock.Anything, mock.Anything).Return(tc.answers, tc.err).Once()
			client := providermocks.NewMockClient(t)
			failCurrentWork(client)
			client.EXPECT().Name().Return("test").Maybe()
			client.EXPECT().Stream(mock.Anything, mock.Anything).Return(stopStream(provider.StopError, refusal), nil).Once()
			ag := core.NewAgent(client, "test", "", nil)
			require.NoError(t, c.call(ctx, func() { c.turn.agent = ag; c.deps.AgentBuilder = newMockAgentBuilderLocal(t) }))
			events, err := c.Subscribe(ctx, 0)
			require.NoError(t, err)
			require.NoError(t, c.Submit(ctx, Input{Text: "first"}))
			notes, _ := errorNotes(t, c, ctx, events)
			require.Equal(t, tc.want, notes)
		})
	}
}

func TestCompactionFailureLogDescribesProviderStop(t *testing.T) {
	c, ctx, _, confirm := rescueController(t)
	confirm.EXPECT().awaitPending(mock.Anything, mock.Anything).Return(nil, tools.ErrQuestionsDeclined).Maybe()
	buf := &lockedBuffer{}
	client := providermocks.NewMockClient(t)
	client.EXPECT().Name().Return("test").Maybe()
	client.EXPECT().Stream(mock.Anything, mock.Anything).RunAndReturn(func(context.Context, provider.Request) (<-chan provider.Event, error) {
		return stopStream(provider.StopError, &provider.RefusalError{Provider: "anthropic", StopReason: "refusal", RequestID: "req_compact", Explanation: "SECRET"}), nil
	})
	ag := core.NewAgent(client, "test", "", nil)
	var msgs []provider.Message
	for range 12 {
		msgs = append(msgs, provider.Message{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "question"}}},
			provider.Message{Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: "answer"}}})
	}
	ag.SetMessages(msgs)
	require.NoError(t, c.call(ctx, func() { c.turn.agent = ag; c.deps.Logger = slog.New(slog.NewTextHandler(buf, nil)) }))
	require.NoError(t, c.Compact(ctx))
	waitIdle(t, c, ctx)
	var line string
	for l := range strings.Lines(buf.String()) {
		if strings.Contains(l, "compaction failed") {
			line = l
		}
	}
	require.Contains(t, line, "stop_reason=refusal")
	require.Contains(t, line, "request_id=req_compact")
	require.NotContains(t, buf.String(), "SECRET")
}
