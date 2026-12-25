package modes

import (
	"context"
	"testing"

	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/agent/session/sessionmocks"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/tui"
	"github.com/stretchr/testify/require"
)

// A retained info note must not take an error off screen, nor bring one back.
func TestSnapshotInfoNoteKeepsShownError(t *testing.T) {
	note := session.Note{Level: "error", Text: "http 400: nope"}
	snap := session.Snapshot{Notes: []session.Note{{Level: "info", Text: "[ext] ready"}, note}}
	i := NewInteractive(InteractiveConfig{Theme: tui.Dark, Port: sessionmocks.NewMockPort(t)})
	i.handleSessionEvent(context.Background(), session.Event{Kind: session.EvNote, Data: session.NoteEvent{Note: note}})

	i.hydrateLocked(snap)
	require.Equal(t, note.Text, i.statusErr)

	i.statusErr = "" // dismissed
	i.hydrateLocked(snap)
	require.Empty(t, i.statusErr)
}

// The snapshot words a repetition stop as the live event did.
func TestSnapshotRepetitionStopIsShownOnce(t *testing.T) {
	const reason = "stopped a repetitive loop after 3 identical attempts"
	snap := session.Snapshot{Notes: []session.Note{{Level: "error", Text: reason}}}
	i := NewInteractive(InteractiveConfig{Theme: tui.Dark, Port: sessionmocks.NewMockPort(t)})
	i.handleSessionEvent(context.Background(), session.Event{Kind: session.EvAgent, Agent: core.EvRepetitionGuard{Stage: core.RepetitionGuardStopped, Count: 3}})
	require.Equal(t, reason, i.statusErr)

	i.statusErr = "" // dismissed
	i.hydrateLocked(snap)
	require.Empty(t, i.statusErr)
}

func TestSnapshotErrorIsShownOnce(t *testing.T) {
	note := session.Note{Level: "error", Text: "http 400: nope"}
	snap := session.Snapshot{Notes: []session.Note{note}}
	live := func(i *Interactive, ev session.Event) { i.handleSessionEvent(context.Background(), ev) }

	newView := func() *Interactive {
		return NewInteractive(InteractiveConfig{Theme: tui.Dark, Port: sessionmocks.NewMockPort(t)})
	}

	attaching := newView()
	attaching.hydrateLocked(snap)
	require.Equal(t, note.Text, attaching.statusErr, "a late client sees why the turn failed")

	i := newView()
	live(i, session.Event{Kind: session.EvNote, Data: session.NoteEvent{Note: note}})
	i.statusErr = "" // dismissed
	i.hydrateLocked(snap)
	require.Empty(t, i.statusErr, "a dismissed error stays away")

	// A compaction is not a turn: the dismissed error stays away.
	live(i, session.Event{Kind: session.EvInfo, Data: session.InfoEvent{Info: session.Info{ID: "s", Run: session.RunStateCompacting}}})
	i.hydrateLocked(snap)
	require.Empty(t, i.statusErr)

	// The next turn may fail the same way, with its note lost in a gap.
	live(i, session.Event{Kind: session.EvInfo, Data: session.InfoEvent{Info: session.Info{ID: "s", Run: session.RunStateRunning}}})
	i.hydrateLocked(snap)
	require.Equal(t, note.Text, i.statusErr)

	i.resetSessionNoticesLocked()
	i.hydrateLocked(snap)
	require.Equal(t, note.Text, i.statusErr, "another session starts over")
}
