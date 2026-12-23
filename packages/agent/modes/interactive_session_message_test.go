package modes

import (
	"context"
	"strings"
	"testing"

	"github.com/bnema/zut/packages/agent/daemonproto"
	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/agent/session/sessionmocks"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/tui"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var chipSender = core.SessionMessageSender{ID: "0123abcd", Title: "Cold start", CWD: "/tmp/zut"}

func sessionChipMessage(body string) provider.Message {
	return provider.Message{
		Role:    provider.RoleUser,
		Meta:    core.SessionMessageMeta(chipSender),
		Content: []provider.Content{provider.TextBlock{Text: core.SessionMessageText(chipSender, body)}},
	}
}

// The session publishes this note right after the event that says why the turn
// stopped; both must stay visible.
func TestHeldSessionMessageNoteKeepsStopReason(t *testing.T) {
	i := newQueuePortInteractive(t, sessionmocks.NewMockPort(t), session.Snapshot{}, InteractiveConfig{Theme: tui.Dark, Terminal: &alertTestTerminal{}})
	i.mu.Lock()
	defer i.mu.Unlock()
	i.statusErr = "stopped a repetitive loop after 3 identical attempts"
	i.applyNoteLocked(session.Note{Level: "warn", Text: `message from "Cold start" kept for the next turn`})
	assert.Equal(t, "stopped a repetitive loop after 3 identical attempts", i.statusErr)
	require.NotEmpty(t, i.extNotes)
	assert.Contains(t, i.extNotes[len(i.extNotes)-1], "kept for the next turn")
}

func TestSlidingInChipShowsSessionMessages(t *testing.T) {
	input := session.Input{
		Text:      core.SessionMessageText(chipSender, "merged in main\nsecond line"),
		HostEvent: true,
		Origin:    session.InputOriginInterSession,
		From:      &session.Sender{SessionID: "0123abcd", Title: "Cold start", CWD: "/tmp/zut"},
	}
	term := &alertTestTerminal{}
	i := newQueuePortInteractive(t, sessionmocks.NewMockPort(t), session.Snapshot{
		Info:  session.Info{Run: session.RunStateRunning},
		Queue: []session.QueuedInput{{Input: input}},
	}, InteractiveConfig{Theme: tui.Dark, Terminal: term})
	i.rend = tui.NewRenderer(term)
	i.rend.Resize(term.Size())
	i.redraw()
	plain := stripANSIBytes(term.String())
	assert.Contains(t, plain, "sliding in: ⇄ Cold start: merged in main")
	assert.NotContains(t, plain, "message from session")
	assert.NotContains(t, plain, "second line")
	assert.NotContains(t, plain, "slide your message back")
}

// The live event crosses the daemon wire here, so this checks that it keeps the
// metadata. The attached client gets the same message from its snapshot.
func TestSessionMessageRendersLiveAndAfterAttach(t *testing.T) {
	msg := sessionChipMessage("merged in main")
	kind, data, err := daemonproto.EncodeAgentEvent(core.EvUserMessage{Message: msg})
	require.NoError(t, err)
	ev, err := daemonproto.DecodeAgentEvent(kind, data)
	require.NoError(t, err)

	render := func(i *Interactive) string {
		i.mu.Lock()
		i.view.Messages = filterHiddenTranscriptMessages(i.portMsgs)
		rows := i.view.Build(60)
		i.mu.Unlock()
		return stripANSIBytes(strings.Join(rows, "\n"))
	}
	live := newQueuePortInteractive(t, sessionmocks.NewMockPort(t), session.Snapshot{}, InteractiveConfig{Theme: tui.Dark})
	live.handleSessionEvent(context.Background(), session.Event{Kind: session.EvAgent, Seq: 2, Agent: ev})
	attached := newQueuePortInteractive(t, sessionmocks.NewMockPort(t),
		session.Snapshot{Messages: []provider.Message{msg}}, InteractiveConfig{Theme: tui.Dark})
	got := render(live)
	assert.Contains(t, got, "⇄ Cold start · zut")
	assert.Contains(t, got, "│ merged in main")
	assert.NotContains(t, got, "message from session")
	assert.Contains(t, render(attached), "⇄ Cold start · zut")
}

func TestSessionMessagesAreNotUserPrompts(t *testing.T) {
	msgs := []provider.Message{sessionChipMessage("merged in main")}
	assert.Empty(t, buildForkTargets(msgs))
	i := newQueuePortInteractive(t, sessionmocks.NewMockPort(t), session.Snapshot{Messages: msgs}, InteractiveConfig{})
	assert.Empty(t, i.inputHistory())
}
