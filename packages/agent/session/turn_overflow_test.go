package session

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/provider/providermocks"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

const promptTooLong = `anthropic: http 400: {"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: 1000500 tokens > 1000000 maximum"}}`

const overflowPrompt = "refactor the frobnicator"

// overflowAgent answers each request with step, numbered from 1.
func overflowAgent(t *testing.T, step func(ctx context.Context, call int, req provider.Request) (<-chan provider.Event, error)) *core.Agent {
	client := providermocks.NewMockClient(t)
	failCurrentWork(client)
	client.EXPECT().Name().Return("anthropic").Maybe()
	calls := 0
	client.EXPECT().Stream(mock.Anything, mock.Anything).RunAndReturn(func(ctx context.Context, req provider.Request) (<-chan provider.Event, error) {
		calls++
		return step(ctx, calls, req)
	})
	ag := core.NewAgent(client, "model", "", nil)
	// Retries would hide behind the request count.
	ag.MaxRetries = 2
	for range 6 {
		ag.AppendUserContext("original", nil)
	}
	return ag
}

func runOverflowTurn(t *testing.T, ag *core.Agent) (*Controller, context.Context) {
	t.Helper()
	c, ctx, confirm := integratedController(t)
	confirm.EXPECT().denyAllPending(mock.Anything).Return().Maybe()
	require.NoError(t, c.call(ctx, func() { c.turn.agent = ag }))
	require.NoError(t, c.Submit(ctx, Input{Text: overflowPrompt, Origin: InputOriginUser}))
	return c, ctx
}

func TestContextOverflowCompactsAndContinues(t *testing.T) {
	requests := make(chan provider.Request, 8)
	ag := overflowAgent(t, func(_ context.Context, call int, req provider.Request) (<-chan provider.Event, error) {
		requests <- req
		switch call {
		case 1:
			return nil, errors.New(promptTooLong)
		case 2:
			return reply("summary"), nil
		}
		return reply("done"), nil
	})
	c, ctx := runOverflowTurn(t, ag)
	events, err := c.Subscribe(ctx, 0)
	require.NoError(t, err)
	for nextKinds(t, ctx, events, EvInfo).Data.(InfoEvent).Info.Run != RunStateIdle {
	}

	// Headless clients stop at the first idle state: it must be the last one.
	require.Len(t, requests, 3)
	<-requests
	<-requests
	resumed := <-requests
	var text strings.Builder
	for _, m := range resumed.Messages {
		for _, content := range m.Content {
			if b, ok := content.(provider.TextBlock); ok {
				text.WriteString(b.Text)
			}
		}
	}
	require.Contains(t, text.String(), "## Context Summary (compacted)")
	require.Equal(t, 1, strings.Count(text.String(), overflowPrompt), "the prompt is sent once")
	require.Empty(t, snapshotErrors(t, c, ctx))
}

func TestContextOverflowAfterCompactionIsReportedOnce(t *testing.T) {
	calls := 0
	ag := overflowAgent(t, func(_ context.Context, call int, _ provider.Request) (<-chan provider.Event, error) {
		calls = call
		if call == 2 {
			return reply("summary"), nil
		}
		return nil, errors.New(promptTooLong)
	})
	c, ctx := runOverflowTurn(t, ag)
	waitIdle(t, c, ctx)

	require.NoError(t, c.call(ctx, func() {}))
	require.Equal(t, 3, calls)
	notes := snapshotErrors(t, c, ctx)
	require.Len(t, notes, 1)
	require.Contains(t, notes[0], "prompt is too long")
}

func TestContextOverflowRecoveriesAreBounded(t *testing.T) {
	calls := 0
	ag := overflowAgent(t, func(_ context.Context, call int, _ provider.Request) (<-chan provider.Event, error) {
		calls = call
		switch call % 3 {
		case 1:
			// A step that works, then one that no longer fits.
			events := make(chan provider.Event, 1)
			events <- provider.EventDone{Stop: provider.StopContinue, Message: provider.Message{
				Role:    provider.RoleAssistant,
				Content: []provider.Content{provider.TextBlock{Text: strings.Repeat("step ", call)}},
			}}
			close(events)
			return events, nil
		case 2:
			return nil, errors.New(promptTooLong)
		}
		return reply("summary"), nil
	})
	c, ctx := runOverflowTurn(t, ag)
	waitIdle(t, c, ctx)

	require.NoError(t, c.call(ctx, func() {}))
	require.Equal(t, 3*maxOverflowRecoveries+2, calls)
	require.Len(t, snapshotErrors(t, c, ctx), 1)
}

func TestContextOverflowRecoveryKeepsTheStepLimit(t *testing.T) {
	calls := 0
	ag := overflowAgent(t, func(_ context.Context, call int, _ provider.Request) (<-chan provider.Event, error) {
		calls = call
		switch call {
		case 2:
			return nil, errors.New(promptTooLong)
		case 3:
			return reply("summary"), nil
		}
		events := make(chan provider.Event, 1)
		events <- provider.EventDone{Stop: provider.StopContinue, Message: provider.Message{
			Role:    provider.RoleAssistant,
			Content: []provider.Content{provider.TextBlock{Text: strings.Repeat("step ", call)}},
		}}
		close(events)
		return events, nil
	})
	ag.MaxSteps = 2
	c, ctx := runOverflowTurn(t, ag)
	waitIdle(t, c, ctx)

	require.NoError(t, c.call(ctx, func() {}))
	require.Equal(t, 4, calls, "one step is left after the recovery")
	require.Equal(t, 2, ag.MaxSteps)
}

func TestRescueSwapDuringCompactionKeepsSteering(t *testing.T) {
	c, ctx, _ := integratedController(t)
	old := core.NewAgent(nil, "model", "", nil)
	old.QueuePrompt(core.QueuedMessage{Text: "also check the tests"})
	replacement := core.NewAgent(nil, "rescue", "", nil)
	require.NoError(t, c.call(ctx, func() {
		c.turn.agent = old
		c.compact.busy = true
		require.NoError(t, c.setAgent(replacement))
		c.compact.busy = false
	}))
	require.Equal(t, 1, replacement.QueuedMessageCount())
}

func TestContextOverflowWithFailedCompactionKeepsTypedPrompts(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	ag := overflowAgent(t, func(_ context.Context, call int, _ provider.Request) (<-chan provider.Event, error) {
		if call == 1 {
			return nil, errors.New(promptTooLong)
		}
		close(started)
		<-release
		return nil, errors.New("anthropic: http 400: summary refused")
	})
	c, ctx := runOverflowTurn(t, ag)
	recv(t, ctx, (<-chan struct{})(started))
	require.NoError(t, c.Submit(ctx, Input{Text: "later", Origin: InputOriginUser}))
	events, err := c.Subscribe(ctx, 0)
	require.NoError(t, err)
	close(release)
	for nextKinds(t, ctx, events, EvInfo).Data.(InfoEvent).Info.Run != RunStateIdle {
	}

	snap, err := c.Snapshot(ctx)
	require.NoError(t, err)
	require.Len(t, snap.Queue, 1)
	require.Equal(t, "later", snap.Queue[0].Input.Text)
}

func TestContextOverflowWithFailedCompactionReportsBoth(t *testing.T) {
	ag := overflowAgent(t, func(_ context.Context, call int, _ provider.Request) (<-chan provider.Event, error) {
		if call == 1 {
			return nil, errors.New(promptTooLong)
		}
		return nil, errors.New("anthropic: http 400: summary refused")
	})
	c, ctx := runOverflowTurn(t, ag)
	events, err := c.Subscribe(ctx, 0)
	require.NoError(t, err)
	var notes []string
	for len(notes) < 2 {
		ev := nextKinds(t, ctx, events, EvNote)
		if note := ev.Data.(NoteEvent).Note; note.Level == "error" {
			notes = append(notes, note.Text)
		}
	}
	require.Contains(t, notes[0], "compaction failed")
	require.Contains(t, notes[1], "prompt is too long")
	waitIdle(t, c, ctx)
}

func TestAbortDuringOverflowCompactionStopsTheTurn(t *testing.T) {
	started := make(chan struct{})
	ag := overflowAgent(t, func(ctx context.Context, call int, _ provider.Request) (<-chan provider.Event, error) {
		if call == 1 {
			return nil, errors.New(promptTooLong)
		}
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	before := ag.MessageCount()
	c, ctx := runOverflowTurn(t, ag)
	recv(t, ctx, (<-chan struct{})(started))
	// The goal reassesses, as after any interrupted turn.
	require.NoError(t, c.call(ctx, func() { c.goalSeam.(*mockgoalSeam).EXPECT().goalOnAbort().Return().Once() }))
	require.NoError(t, c.Submit(ctx, Input{Text: "later", Origin: InputOriginUser}))
	events, err := c.Subscribe(ctx, 0)
	require.NoError(t, err)
	require.NoError(t, c.Abort(ctx))
	for {
		info := nextKinds(t, ctx, events, EvInfo).Data.(InfoEvent).Info
		if info.Run == RunStateIdle {
			break
		}
	}

	snap, err := c.Snapshot(ctx)
	require.NoError(t, err)
	require.Len(t, snap.Queue, 1, "the typed prompt is kept")
	require.Equal(t, before+1, ag.MessageCount(), "history and prompt are kept")
	require.Empty(t, snapshotErrors(t, c, ctx))
}
