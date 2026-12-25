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

// The repetition guard explains its own stop.
func TestRepetitiveLoopAddsNoErrorNote(t *testing.T) {
	client := providermocks.NewMockClient(t)
	failCurrentWork(client)
	client.EXPECT().Name().Return("test").Maybe()
	client.EXPECT().Stream(mock.Anything, mock.Anything).RunAndReturn(func(context.Context, provider.Request) (<-chan provider.Event, error) {
		ch := make(chan provider.Event, 1)
		ch <- provider.EventDone{Stop: provider.StopContinue, Message: provider.Message{Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: "again"}}}}
		close(ch)
		return ch, nil
	})
	c, ctx, goal, _ := rescueController(t)
	goal.EXPECT().goalAfterTurn(mock.Anything).Return().Maybe()
	require.NoError(t, c.call(ctx, func() { c.turn.agent = core.NewAgent(client, "test", "", nil) }))
	events, err := c.Subscribe(ctx, 0)
	require.NoError(t, err)
	require.NoError(t, c.Submit(ctx, Input{Text: "first"}))
	notes, _ := errorNotes(t, c, ctx, events)
	require.Empty(t, notes)

	// A turn continued on the stopped agent has no guard event to explain it.
	require.NoError(t, c.call(ctx, func() { err = c.runTurn(Input{}, true) }))
	require.NoError(t, err)
	notes, _ = errorNotes(t, c, ctx, events)
	require.Len(t, notes, 1)
	require.Contains(t, notes[0], core.ErrRepetitiveLoop.Error())
}

func TestCancelledTurnIsSilent(t *testing.T) {
	c, ctx, goal, confirm := rescueController(t)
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
			c, ctx, goal, confirm := rescueController(t)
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
	}
}
