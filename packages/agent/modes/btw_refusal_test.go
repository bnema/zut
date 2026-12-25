package modes

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/agent/tools"
	"github.com/bnema/zut/packages/core"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func (f *btwFork) info(run session.RunState) {
	f.events <- session.Event{Kind: session.EvInfo, Data: session.InfoEvent{Info: session.Info{Run: run}}}
}

// processed returns once every event sent so far has been handled.
func (f *btwFork) processed(t *testing.T, d *btwDialog, marker string) {
	t.Helper()
	f.agent(core.EvTextDelta{Delta: marker})
	f.waitUpdate(t, marker, func() bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		return len(d.turns) > 0 && d.turns[len(d.turns)-1].Assistant != "" &&
			d.turns[len(d.turns)-1].Assistant[len(d.turns[len(d.turns)-1].Assistant)-len(marker):] == marker
	})
}

func btwTurnErr(d *btwDialog) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.turns[len(d.turns)-1].Err
}

// A provider error ends a turn with EvTurnEnd and no EvDone.
func TestBtwTurnErrorCompletesWhenIdle(t *testing.T) {
	d := newBtwDialog()
	f := openBtwFork(t, d, "question", nil)
	// Idle info published before this turn must not complete it.
	f.info(session.RunStateIdle)
	f.processed(t, d, "a")
	require.True(t, d.Loading())
	// A retried attempt ends a step without ending the turn.
	f.agent(core.EvTurnEnd{Err: errors.New("overloaded")})
	f.processed(t, d, "b")
	require.True(t, d.Loading())
	f.agent(core.EvTurnEnd{Err: errors.New("declined by the filter")})
	f.info(session.RunStateRunning)
	f.processed(t, d, "c")
	require.True(t, d.Loading())
	f.info(session.RunStateIdle)
	f.waitIdle(t, d)
	require.Equal(t, "declined by the filter", btwTurnErr(d))
}

// The side chat has no model picker: an unanswered rescue would keep the fork
// busy and every later question queued.
func TestBtwDeclinesRescue(t *testing.T) {
	d := newBtwDialog()
	f := openBtwFork(t, d, "question", nil)
	declined := make(chan struct{})
	f.port.EXPECT().AnswerQuestion(mock.Anything, "r1", mock.Anything).RunAndReturn(func(context.Context, string, []tools.QuestionAnswer) error {
		close(declined)
		return nil
	}).Once()
	f.events <- session.Event{Kind: session.EvPending, Data: session.PendingEvent{Pending: session.PendingRequest{ID: "r1", Kind: "rescue"}}}
	select {
	case <-declined:
	case <-time.After(5 * time.Second):
		t.Fatal("rescue was not declined")
	}
	// The turn then ends with its error.
	f.agent(core.EvTurnEnd{Err: errors.New("declined by the filter")})
	f.info(session.RunStateIdle)
	f.waitIdle(t, d)
	require.Equal(t, "declined by the filter", btwTurnErr(d))
}
