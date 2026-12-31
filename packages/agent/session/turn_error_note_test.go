package session

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"unicode/utf8"

	"github.com/bnema/zut/packages/agent/tools"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/provider/providermocks"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

const modelHint = "; pick another model with /model"

// failingEndpoint answers the first model request with status and body, then
// succeeds. It counts the requests of turns.
func failingEndpoint(t *testing.T, status int, body string) (*core.Agent, *atomic.Int32) {
	t.Helper()
	requests := new(atomic.Int32)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent, _ := io.ReadAll(r.Body)
		// The current work side request is not a turn.
		if strings.Contains(string(sent), "You write the status line") || requests.Add(1) > 1 {
			w.Header().Set("content-type", "text/event-stream")
			_, _ = io.WriteString(w, `data: {"choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
			return
		}
		http.Error(w, body, status)
	}))
	t.Cleanup(server.Close)
	return core.NewAgent(provider.NewOpenAICompat("lab", "synthetic-secret-key", server.URL, ""), "lab-model", "", nil), requests
}

// runFailingTurn submits one prompt on ag, with no rescue allowed, and returns
// the error notes it published.
func runFailingTurn(t *testing.T, ag *core.Agent, queued bool) (notes []string, requestsAfter int) {
	t.Helper()
	c, ctx, goal, _ := rescueController(t)
	goal.EXPECT().goalAfterTurn(mock.Anything).Return().Maybe()
	require.NoError(t, c.call(ctx, func() { c.turn.agent = ag }))
	events, err := c.Subscribe(ctx, 0)
	require.NoError(t, err)
	var release chan struct{}
	if queued {
		release = make(chan struct{})
		ag.BeforeTurn = func(int) (bool, string) { <-release; return true, "" }
	}
	require.NoError(t, c.Submit(ctx, Input{Text: "first"}))
	if queued {
		// A failed turn drops queued user prompts, not scheduled ones.
		require.NoError(t, c.Submit(ctx, Input{Text: "second", Origin: InputOriginScheduler, Mode: SubmitModeQueue}))
		close(release)
	}
	return errorNotes(t, c, ctx, events)
}

func TestFailedTurnSaysWhy(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		hint   bool
	}{
		{"plain 400", 400, `{"error":{"message":"bad temperature"}}`, false},
		{"unsupported model", 400, `{"error":{"code":"model_not_supported","message":"The requested model is not supported."}}`, true},
		{"unknown model code", 400, `{"error":{"code":"model_not_found"}}`, true},
		{"404 naming the model", 404, `{"error":{"message":"model: lab-model"}}`, true},
		{"404 of the endpoint", 404, `page not found`, false},
		{"422", 422, `{"error":{"message":"unprocessable"}}`, false},
		{"context overflow", 400, `{"error":{"code":"context_length_exceeded"}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ag, requests := failingEndpoint(t, tc.status, tc.body)
			notes, _ := runFailingTurn(t, ag, false)
			require.Len(t, notes, 1)
			require.Contains(t, notes[0], tc.body)
			require.Equal(t, tc.hint, strings.HasSuffix(notes[0], modelHint), notes[0])
			require.NotContains(t, notes[0], "synthetic-secret-key")
			require.EqualValues(t, 1, requests.Load(), "a rejected request is not retried")
		})
	}
}

func TestQueuedTurnStartsAfterErrorNote(t *testing.T) {
	ag, requests := failingEndpoint(t, 400, "bad request")
	notes, requestsAfter := runFailingTurn(t, ag, true)
	require.Len(t, notes, 1)
	require.Positive(t, requestsAfter, "the queued turn runs after the note")
	require.EqualValues(t, 2, requests.Load())
}

func TestBlockedTurnSaysWhy(t *testing.T) {
	ag, _ := failingEndpoint(t, 400, "unused")
	ag.BeforeTurn = func(int) (bool, string) { return false, "blocked by a guard" }
	notes, _ := runFailingTurn(t, ag, false)
	require.Equal(t, []string{"blocked by a guard"}, notes)
}

// The note repeats the guard's own wording, which clients show once.
func TestRepetitiveLoopKeepsGuardWording(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := providermocks.NewMockClient(t)
		failCurrentWork(client)
		client.EXPECT().Name().Return("test").Maybe()
		client.EXPECT().Stream(mock.Anything, mock.Anything).RunAndReturn(func(context.Context, provider.Request) (<-chan provider.Event, error) {
			ch := make(chan provider.Event, 1)
			ch <- provider.EventDone{Stop: provider.StopContinue, Message: provider.Message{Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: "again"}}}}
			close(ch)
			return ch, nil
		})
		c, ctx := newSyncTestController(t)
		goal, _ := mockRescueSeams(t, c, ctx)
		goal.EXPECT().goalAfterTurn(mock.Anything).Return().Maybe()
		require.NoError(t, c.call(ctx, func() { c.turn.agent = core.NewAgent(client, "test", "", nil) }))
		events, err := c.Subscribe(ctx, 0)
		require.NoError(t, err)
		require.NoError(t, c.Submit(ctx, Input{Text: "first"}))
		notes, _ := errorNotes(t, c, ctx, events)
		const reason = "stopped a repetitive loop after 8 identical attempts"
		require.Equal(t, []string{reason}, notes)
		// A client attaching now missed the guard event.
		require.Equal(t, []string{reason}, snapshotErrors(t, c, ctx))

		// A turn continued on the stopped agent has no guard event to explain it.
		require.NoError(t, c.call(ctx, func() { err = c.runTurn(Input{}, true) }))
		require.NoError(t, err)
		notes, _ = errorNotes(t, c, ctx, events)
		require.Len(t, notes, 1)
		require.Contains(t, notes[0], core.ErrRepetitiveLoop.Error())
	})
}

func TestCancelledTurnIsSilent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, ctx := newSyncTestController(t)
		goal, confirm := mockRescueSeams(t, c, ctx)
		goal.EXPECT().goalAfterTurn(mock.Anything).Return().Maybe()
		goal.EXPECT().goalOnAbort().Return().Once()
		confirm.EXPECT().denyAllPending("turn cancelled").Return().Once()
		started := make(chan struct{})
		client := providermocks.NewMockClient(t)
		failCurrentWork(client)
		client.EXPECT().Name().Return("test").Maybe()
		client.EXPECT().Stream(mock.Anything, mock.Anything).RunAndReturn(func(ctx context.Context, _ provider.Request) (<-chan provider.Event, error) {
			close(started)
			<-ctx.Done()
			return nil, ctx.Err()
		}).Once()
		require.NoError(t, c.call(ctx, func() { c.turn.agent = core.NewAgent(client, "test", "", nil) }))
		events, err := c.Subscribe(ctx, 0)
		require.NoError(t, err)
		require.NoError(t, c.Submit(ctx, Input{Text: "first"}))
		recv(t, ctx, (<-chan struct{})(started))
		require.NoError(t, c.call(ctx, c.cancelTurn))
		notes, _ := errorNotes(t, c, ctx, events)
		require.Empty(t, notes)
	})
}

func TestRescueEligibleFailureNotesOnlyWithoutRetry(t *testing.T) {
	for _, tc := range []struct {
		name    string
		answers []tools.QuestionAnswer
		err     error
		abort   bool
		want    []string
	}{
		{name: "retried", answers: []tools.QuestionAnswer{{Custom: "openai/new"}}},
		{name: "declined", err: tools.ErrQuestionsDeclined, want: []string{"http 429: rate limit"}},
		{name: "detached", err: ErrNotAttached, want: []string{"rescue failed", "http 429: rate limit"}},
		{name: "aborted", err: errors.New("turn cancelled"), abort: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, ctx := newSyncTestController(t)
				goal, confirm := mockRescueSeams(t, c, ctx)
				goal.EXPECT().goalAfterTurn(mock.Anything).Return().Once()
				asked, answer := make(chan struct{}), make(chan struct{})
				confirm.EXPECT().awaitPending(mock.Anything, mock.Anything).RunAndReturn(func(context.Context, PendingRequest) ([]tools.QuestionAnswer, error) {
					close(asked)
					<-answer
					return tc.answers, tc.err
				}).Once()
				builder := newMockAgentBuilderLocal(t)
				if tc.answers != nil {
					builder.EXPECT().BuildAgentForRescue("openai", "new").Return(promptAgent(t, make(chan string, 2)), "openai", "new", nil).Once()
				}
				require.NoError(t, c.call(ctx, func() { c.turn.agent = rateLimitedAgent(t); c.deps.AgentBuilder = builder }))
				events, err := c.Subscribe(ctx, 0)
				require.NoError(t, err)
				require.NoError(t, c.Submit(ctx, Input{Text: "first"}))
				recv(t, ctx, (<-chan struct{})(asked))
				if tc.abort {
					goal.EXPECT().goalOnAbort().Return().Once()
					confirm.EXPECT().denyAllPending("turn cancelled").Return().Once()
					require.NoError(t, c.call(ctx, c.cancelTurn))
				}
				close(answer)
				notes, _ := errorNotes(t, c, ctx, events)
				require.Len(t, notes, len(tc.want))
				for i, want := range tc.want {
					require.Contains(t, notes[i], want)
				}
			})
		})
	}
}

// A declined rescue of a rejected model still says how to change it.
func TestDeclinedRescueOfRejectedModelHints(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, ctx := newSyncTestController(t)
		goal, confirm := mockRescueSeams(t, c, ctx)
		goal.EXPECT().goalAfterTurn(mock.Anything).Return().Once()
		confirm.EXPECT().awaitPending(mock.Anything, mock.Anything).Return(nil, tools.ErrQuestionsDeclined).Once()
		ag := erroringAgent(t, errors.New(`openai: http 403: {"error":{"code":"model_not_found"}}`))
		require.NoError(t, c.call(ctx, func() { c.turn.agent = ag; c.deps.AgentBuilder = newMockAgentBuilderLocal(t) }))
		events, err := c.Subscribe(ctx, 0)
		require.NoError(t, err)
		require.NoError(t, c.Submit(ctx, Input{Text: "first"}))
		notes, _ := errorNotes(t, c, ctx, events)
		require.Len(t, notes, 1)
		require.True(t, strings.HasSuffix(notes[0], modelHint), notes[0])
		require.Equal(t, notes, snapshotErrors(t, c, ctx))
	})
}

// erroringAgent fails its first stream with err and answers the next ones.
func erroringAgent(t *testing.T, err error) *core.Agent {
	client := providermocks.NewMockClient(t)
	failCurrentWork(client)
	client.EXPECT().Name().Return("openai").Maybe()
	client.EXPECT().Stream(mock.Anything, mock.Anything).Return(nil, err).Once()
	client.EXPECT().Stream(mock.Anything, mock.Anything).RunAndReturn(func(context.Context, provider.Request) (<-chan provider.Event, error) {
		return reply("ok"), nil
	}).Maybe()
	ag := core.NewAgent(client, "old", "", nil)
	ag.MaxRetries = 0
	return ag
}

func snapshotErrors(t *testing.T, c *Controller, ctx context.Context) []string {
	t.Helper()
	snap, err := c.Snapshot(ctx)
	require.NoError(t, err)
	var out []string
	for _, n := range snap.Notes {
		if n.Level == "error" {
			out = append(out, n.Text)
		}
	}
	return out
}

// failedOnce runs one turn that fails with a plain error.
func failedOnce(t *testing.T) (*Controller, context.Context) {
	t.Helper()
	c, ctx := newSyncTestController(t)
	goal, _ := mockRescueSeams(t, c, ctx)
	goal.EXPECT().goalAfterTurn(mock.Anything).Return().Maybe()
	ag := erroringAgent(t, errors.New("openai: http 400: nope"))
	require.NoError(t, c.call(ctx, func() { c.turn.agent = ag }))
	require.NoError(t, c.Submit(ctx, Input{Text: "first"}))
	waitIdle(t, c, ctx)
	return c, ctx
}

func TestSnapshotKeepsLastTurnError(t *testing.T) {
	for _, tc := range []struct {
		name  string
		after func(t *testing.T, c *Controller, ctx context.Context)
		kept  bool
	}{
		{name: "reattach", after: func(*testing.T, *Controller, context.Context) {}, kept: true},
		{name: "next turn", after: func(t *testing.T, c *Controller, ctx context.Context) {
			require.NoError(t, c.Submit(ctx, Input{Text: "again"}))
			waitIdle(t, c, ctx)
		}},
		{name: "transcript cleared", after: func(t *testing.T, c *Controller, ctx context.Context) {
			require.NoError(t, c.call(ctx, func() { require.NoError(t, c.setAgent(nil)) }))
		}},
		{name: "model switched", after: func(t *testing.T, c *Controller, ctx context.Context) {
			builder := newMockAgentBuilderLocal(t)
			builder.EXPECT().BuildAgentFor("openai", "new").Return(core.NewAgent(providermocks.NewMockClient(t), "new", "", nil), "openai", "new", nil).Once()
			require.NoError(t, c.call(ctx, func() { c.deps.AgentBuilder = builder }))
			require.NoError(t, c.SetModel(ctx, "openai", "new"))
		}},
		{name: "compacted", after: func(t *testing.T, c *Controller, ctx context.Context) {
			require.NoError(t, c.call(ctx, func() {
				var messages []provider.Message
				for range 20 {
					messages = append(messages,
						provider.Message{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "question"}}},
						provider.Message{Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: "answer"}}})
				}
				c.turn.agent.RestoreMessages(messages)
			}))
			events, err := c.Subscribe(ctx, 0)
			require.NoError(t, err)
			require.NoError(t, c.Compact(ctx))
			nextKinds(t, ctx, events, EvMessagesReplaced)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, ctx := failedOnce(t)
				require.Equal(t, []string{"openai: http 400: nope"}, snapshotErrors(t, c, ctx))
				tc.after(t, c, ctx)
				if tc.kept {
					require.Equal(t, []string{"openai: http 400: nope"}, snapshotErrors(t, c, ctx))
				} else {
					require.Empty(t, snapshotErrors(t, c, ctx))
				}
			})
		})
	}
}

// Clients apply notes in order, so a retained extension note must not hide the
// turn error.
func TestSnapshotPutsTurnErrorLast(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, ctx := failedOnce(t)
		require.NoError(t, c.call(ctx, func() {
			c.ext.notes = append(c.ext.notes, ownedExtNote{note: Note{Level: "info", Text: "extension"}})
		}))
		snap, err := c.Snapshot(ctx)
		require.NoError(t, err)
		require.Equal(t, []Note{{Level: "info", Text: "extension"}, {Level: "error", Text: "openai: http 400: nope"}}, snap.Notes)
	})
}

// A pending rescue keeps the session busy: no idle info may end an RPC prompt
// before the failure is explained.
func TestRescueStaysBusyUntilErrorNote(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, ctx := newSyncTestController(t)
		goal, confirm := mockRescueSeams(t, c, ctx)
		goal.EXPECT().goalAfterTurn(mock.Anything).Return().Once()
		confirm.EXPECT().awaitPending(mock.Anything, mock.Anything).Return(nil, tools.ErrQuestionsDeclined).Once()
		require.NoError(t, c.call(ctx, func() { c.turn.agent = rateLimitedAgent(t); c.deps.AgentBuilder = newMockAgentBuilderLocal(t) }))
		events, err := c.Subscribe(ctx, 0)
		require.NoError(t, err)
		require.NoError(t, c.Submit(ctx, Input{Text: "first"}))
		requireNoteBeforeIdle(t, ctx, events)
		// The goal hears of the failed turn after the note is published.
		synctest.Wait()
	})
}

func requireNoteBeforeIdle(t *testing.T, ctx context.Context, events <-chan Event) {
	t.Helper()
	running := false
	for {
		ev := recv(t, ctx, events)
		if n, ok := ev.Data.(NoteEvent); ok && n.Note.Level == "error" {
			return
		}
		if info, ok := ev.Data.(InfoEvent); ok {
			require.False(t, running && info.Info.Run == RunStateIdle, "idle before the error note")
			running = running || info.Info.Run == RunStateRunning
		}
	}
}

// An RPC client ends its prompt on the idle info, so the note comes first.
func TestErrorNotePrecedesIdleInfo(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, ctx := failedOnce(t)
		events, err := c.Subscribe(ctx, 0)
		require.NoError(t, err)
		requireNoteBeforeIdle(t, ctx, events)
	})
}

func TestLongTurnErrorIsCutAndKeepsHint(t *testing.T) {
	// The odd prefix puts a two-byte rune across the limit.
	long := "x" + strings.Repeat("é", 4096)
	got := turnErrorText(errors.New(long+" model_not_found"), "m")
	text, hinted := strings.CutSuffix(got, modelHint)
	require.True(t, hinted, "classified on the full error")
	require.LessOrEqual(t, len(text), 4096)
	require.Greater(t, len(text), 4090)
	require.True(t, utf8.ValidString(text))
	require.True(t, strings.HasPrefix(long, text))
}
