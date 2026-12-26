package modes

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/agent/tools"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/tui"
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
		return len(d.turns) > 0 && strings.HasSuffix(d.turns[len(d.turns)-1].Assistant, marker)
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
	f.port.MockRequestPort.EXPECT().AnswerQuestion(mock.Anything, "r1", mock.Anything).RunAndReturn(func(context.Context, string, []tools.QuestionAnswer) error {
		close(declined)
		return nil
	}).Once()
	f.events <- session.Event{Kind: session.EvPending, Data: session.PendingEvent{Pending: session.PendingRequest{ID: "r1", Kind: "rescue"}}}
	waitSignal(t, declined, "rescue decline")
	// The turn then ends with its error.
	f.agent(core.EvTurnEnd{Err: errors.New("declined by the filter")})
	f.info(session.RunStateIdle)
	f.waitIdle(t, d)
	require.Equal(t, "declined by the filter", btwTurnErr(d))
}

// Core sends EvDone even when the turn ends without a final answer.
func TestBtwDoneWithoutAnswerShowsError(t *testing.T) {
	for _, tc := range []struct {
		name   string
		events []core.AgentEvent
		want   string
	}{
		{"empty", []core.AgentEvent{core.EvTurnEnd{}, core.EvTurnEnd{}}, "no answer received"},
		{"blank_text", []core.AgentEvent{core.EvTextDelta{Delta: " \n"}}, "no answer received"},
		{"blocked_turn", []core.AgentEvent{core.EvTurnEnd{Err: errors.New("turn blocked")}}, "turn blocked"},
		{"answer", []core.AgentEvent{core.EvTurnStart{}, core.EvTextDelta{Delta: "yes"}, assistantEvent(provider.TextBlock{Text: "yes"}), core.EvTurnEnd{}}, ""},
		{"answer_then_tool", []core.AgentEvent{
			core.EvTurnStart{}, assistantEvent(provider.TextBlock{Text: "yes"}), core.EvToolCall{ID: "t1", Name: "echo"},
			core.EvToolResult{ID: "t1", Result: echoResult()}, core.EvTurnEnd{},
		}, ""},
		{"image_only", []core.AgentEvent{core.EvTurnStart{}, assistantEvent(provider.ImageBlock{MimeType: "image/png"}), core.EvTurnEnd{}}, ""},
		// Only the latest step counts, not what was said before the tool.
		{"preamble_tool_then_empty", []core.AgentEvent{
			core.EvTurnStart{}, core.EvTextDelta{Delta: "Let me check"}, assistantEvent(provider.TextBlock{Text: "Let me check"}),
			core.EvToolCall{ID: "t1", Name: "echo"}, core.EvToolResult{ID: "t1", Result: echoResult()}, core.EvTurnEnd{},
			core.EvTurnStart{}, core.EvTurnEnd{}, core.EvTurnStart{}, core.EvTurnEnd{},
		}, "no answer received"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newBtwDialog()
			f := openBtwFork(t, d, "question", nil)
			for _, ev := range tc.events {
				f.agent(ev)
			}
			f.agent(core.EvDone{})
			f.waitIdle(t, d)
			require.Equal(t, tc.want, btwTurnErr(d))
		})
	}
}

func assistantEvent(content ...provider.Content) core.AgentEvent {
	return core.EvAssistantMessage{Message: provider.Message{Role: provider.RoleAssistant, Content: content}}
}

// A user abort is not a failure, however the turn then ends.
func TestBtwAbortShowsNoError(t *testing.T) {
	for _, tc := range []struct {
		name string
		end  func(*btwFork)
	}{
		// Aborted while a tool ran, before any text.
		{"during_tool", func(f *btwFork) {
			f.agent(core.EvTurnEnd{})
			f.agent(core.EvDone{})
		}},
		// Aborted while streaming: no EvDone follows.
		{"during_stream", func(f *btwFork) {
			f.agent(core.EvTurnEnd{Err: context.Canceled})
			f.info(session.RunStateIdle)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) { testBtwAbort(t, tc.end) })
	}
}

func testBtwAbort(t *testing.T, end func(*btwFork)) {
	d := newBtwDialog()
	f := openBtwFork(t, d, "question", nil)
	aborted := make(chan struct{})
	f.port.MockTurnPort.EXPECT().Abort(mock.Anything).RunAndReturn(func(context.Context) error {
		close(aborted)
		return nil
	}).Once()
	f.agent(core.EvTurnStart{})
	f.agent(core.EvToolCall{ID: "t1", Name: "echo"})
	d.HandleKey(tui.Key{Kind: tui.KeyEsc}, func() {})
	waitSignal(t, aborted, "abort")
	end(f)
	f.waitIdle(t, d)
	require.Empty(t, btwTurnErr(d))
}
