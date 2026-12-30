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

// idleAfter waits for the session to be idle. Its first idle state must come
// after want held: headless clients stop there.
func idleAfter(t *testing.T, c *Controller, ctx context.Context, want func(Event) bool) {
	t.Helper()
	events, err := c.Subscribe(ctx, 0)
	require.NoError(t, err)
	seen := false
	for {
		select {
		case ev := <-events:
			seen = seen || want(ev)
			if info, ok := ev.Data.(InfoEvent); ok && info.Info.Run == RunStateIdle {
				require.True(t, seen, "idle too early")
				return
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
}

func errorNote(text string) func(Event) bool {
	return func(ev Event) bool {
		note, ok := ev.Data.(NoteEvent)
		return ok && note.Note.Level == "error" && strings.Contains(note.Note.Text, text)
	}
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
	idleAfter(t, c, ctx, func(ev Event) bool {
		_, ok := ev.Agent.(core.EvAssistantMessage)
		return ok
	})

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
	idleAfter(t, c, ctx, errorNote("prompt is too long"))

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
	idleAfter(t, c, ctx, errorNote("prompt is too long"))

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
	idleAfter(t, c, ctx, errorNote("step limit exceeded"))

	require.Equal(t, 4, calls, "one step is left after the recovery")
	require.Equal(t, 2, ag.MaxSteps)
}

func TestRequeueKeepsOrderAndOrigin(t *testing.T) {
	c, ctx, _ := integratedController(t)
	var queue []QueuedInput
	require.NoError(t, c.call(ctx, func() {
		c.turn.queue = []QueuedInput{{ID: "2", Input: Input{Text: "newer"}}}
		c.requeue(core.QueuedMessage{Text: "older", Origin: string(InputOriginTelegram)}, 1)
		queue, c.turn.queue = c.turn.queue, nil
	}))
	require.Len(t, queue, 2)
	require.Equal(t, "older", queue[0].Input.Text)
	require.Equal(t, InputOriginTelegram, queue[0].Input.Origin)
}

func TestRescueSwapDuringCompactionKeepsSteering(t *testing.T) {
	c, ctx, _ := integratedController(t)
	old := core.NewAgent(nil, "model", "", nil)
	old.QueuePrompt(core.QueuedMessage{Text: "also check the tests"})
	replacement := core.NewAgent(nil, "rescue", "", nil)
	var swap error
	require.NoError(t, c.call(ctx, func() {
		c.turn.agent = old
		c.compact.busy = true
		swap = c.setAgent(replacement)
		c.compact.busy = false
	}))
	require.NoError(t, swap)
	require.Equal(t, 1, replacement.QueuedMessageCount())
}

func TestContextOverflowWithFailedCompactionRunsUnreadInput(t *testing.T) {
	first, firstRelease := make(chan struct{}), make(chan struct{})
	summary, summaryRelease := make(chan struct{}), make(chan struct{})
	requests := make(chan provider.Request, 8)
	ag := overflowAgent(t, func(_ context.Context, call int, req provider.Request) (<-chan provider.Event, error) {
		requests <- req
		switch call {
		case 1:
			close(first)
			<-firstRelease
			return nil, errors.New(promptTooLong)
		case 2:
			close(summary)
			<-summaryRelease
			return nil, errors.New("anthropic: http 400: summary refused")
		}
		return reply("done"), nil
	})
	c, ctx := runOverflowTurn(t, ag)
	recv(t, ctx, (<-chan struct{})(first))
	require.NoError(t, c.Submit(ctx, Input{Text: "steered", Origin: InputOriginUser}))
	close(firstRelease)
	recv(t, ctx, (<-chan struct{})(summary))
	require.NoError(t, c.Submit(ctx, Input{Text: "typed later", Origin: InputOriginUser}))
	close(summaryRelease)
	idleAfter(t, c, ctx, func(ev Event) bool {
		_, ok := ev.Agent.(core.EvAssistantMessage)
		return ok
	})

	require.Len(t, requests, 3)
	<-requests
	<-requests
	sent := lastUserText(<-requests)
	require.Equal(t, "steered\n\ntyped later", sent, "the older message stays first")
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
	idleAfter(t, c, ctx, errorNote("prompt is too long"))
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
	require.NoError(t, c.Abort(ctx))
	idleAfter(t, c, ctx, func(ev Event) bool {
		compaction, ok := ev.Data.(CompactionEvent)
		return ok && compaction.Phase == "failed"
	})

	snap, err := c.Snapshot(ctx)
	require.NoError(t, err)
	require.Len(t, snap.Queue, 1, "the typed prompt is kept")
	require.Equal(t, before+1, ag.MessageCount(), "history and prompt are kept")
	require.Empty(t, snapshotErrors(t, c, ctx))
}
