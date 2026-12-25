package agent

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/bnema/zut/packages/agent/modes"
	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/core"
	"github.com/stretchr/testify/require"
)

// failedTurnEvents is what a daemon session publishes for a failed turn: the
// turn end and the error note for clients that do not show the former.
func failedTurnEvents(err error) chan session.Event {
	events := make(chan session.Event, 4)
	events <- session.Event{Kind: session.EvInfo, Data: session.InfoEvent{Info: session.Info{Run: session.RunStateRunning}}}
	events <- session.Event{Kind: session.EvAgent, Agent: core.EvTurnEnd{Err: err}}
	events <- session.Event{Kind: session.EvNote, Data: session.NoteEvent{Note: session.Note{Level: "error", Text: err.Error()}}}
	events <- session.Event{Kind: session.EvInfo, Data: session.InfoEvent{Info: session.Info{Run: session.RunStateIdle}}}
	return events
}

func TestRPCReportsTurnErrorOnce(t *testing.T) {
	var out bytes.Buffer
	b := offlineBridge(&out, session.Info{})
	b.active = make(chan struct{})
	events := failedTurnEvents(errors.New("http 400: nope"))
	close(events)
	b.pump(nil, events, make(chan struct{}))
	var types []any
	for _, frame := range rpcFrames(t, out.String()) {
		types = append(types, frame["type"])
	}
	require.Equal(t, []any{"turn_end", "error", "done"}, types)
}

func TestPrintReportsTurnErrorOnce(t *testing.T) {
	var stdout, stderr bytes.Buffer
	r := &printClientRenderer{r: modes.NewPrintRenderer(&stderr), out: &stdout}
	w := &headlessWaiter{}
	require.NoError(t, pumpHeadless(context.Background(), failedTurnEvents(errors.New("http 400: nope")), w, r.handle, nil, nil))
	require.ErrorContains(t, r.finish(w.turnErr), "http 400: nope")
	require.Empty(t, stdout.String())
	require.Empty(t, stderr.String(), "the returned error is the only report")
}
