package modes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/agent/session/sessionmocks"
	"github.com/bnema/zut/packages/agent/session/sessiontest"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func portUserMessage(text string) provider.Message {
	return provider.Message{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: text}}}
}

// expectPortSubscribe makes Subscribe return a test-owned channel and
// records the afterSeq it was called with.
func expectPortSubscribe(port *sessiontest.Port, events chan session.Event, after *uint64) {
	port.MockStatePort.EXPECT().Subscribe(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, seq uint64) (<-chan session.Event, error) {
		if after != nil {
			*after = seq
		}
		return events, nil
	}).Once()
}

type portRun struct {
	term   *alertTestTerminal
	i      *Interactive
	cancel context.CancelFunc
	done   chan error
}

func startPortInteractive(t *testing.T, port session.Port, client SessionClient, configure ...func(*Interactive)) *portRun {
	t.Helper()
	term := &alertTestTerminal{}
	i := NewInteractive(InteractiveConfig{Terminal: term, Port: port, Client: client})
	for _, fn := range configure {
		fn(i)
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := &portRun{term: term, i: i, cancel: cancel, done: make(chan error, 1)}
	go func() { r.done <- i.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-r.done:
		case <-time.After(5 * time.Second):
			t.Error("Run did not return after cancel")
		}
	})
	return r
}

func (r *portRun) waitOutput(t *testing.T, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(stripANSIBytes(r.term.String()), want) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	r.i.mu.Lock()
	state := fmt.Sprintf("msgs=%d lastSeq=%d gen=%d view=%d", len(r.i.portMsgs), r.i.lastSeq, r.i.sessionGen, len(r.i.view.Messages))
	r.i.mu.Unlock()
	t.Fatalf("terminal never showed %q (%s)\noutput: %q", want, state, stripANSIBytes(r.term.String()))
}

func (r *portRun) waitExit(t *testing.T) error {
	t.Helper()
	select {
	case err := <-r.done:
		r.done <- err // let cleanup observe the exit too
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not exit")
		return nil
	}
}

func TestInteractivePortStreamingRender(t *testing.T) {
	port := sessiontest.NewPort(t)
	events := make(chan session.Event, 16)
	port.MockStatePort.EXPECT().Snapshot(mock.Anything).Return(session.Snapshot{Info: session.Info{ID: "s1", Run: session.RunStateIdle}, Seq: 3}, nil).Once()
	var after uint64
	expectPortSubscribe(port, events, &after)

	r := startPortInteractive(t, port, nil)
	events <- session.Event{Seq: 4, Kind: session.EvInfo, Data: session.InfoEvent{Info: session.Info{ID: "s1", Run: session.RunStateRunning}}}
	events <- session.Event{Seq: 5, Kind: session.EvAgent, Agent: core.EvUserMessage{Message: portUserMessage("quokkaprompt")}}
	events <- session.Event{Seq: 6, Kind: session.EvAgent, Agent: core.EvAssistantStart{}}
	events <- session.Event{Seq: 7, Kind: session.EvAgent, Agent: core.EvTextDelta{Delta: "zebracorn"}}
	r.waitOutput(t, "zebracorn")
	final := provider.Message{Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: "zebracorn done"}}}
	events <- session.Event{Seq: 8, Kind: session.EvAgent, Agent: core.EvAssistantMessage{Message: final}}
	events <- session.Event{Seq: 9, Kind: session.EvAgent, Agent: core.EvTurnEnd{Stop: provider.StopEnd}}
	events <- session.Event{Seq: 10, Kind: session.EvInfo, Data: session.InfoEvent{Info: session.Info{ID: "s1", Run: session.RunStateIdle}}}
	r.waitOutput(t, "zebracorn done")
	r.waitOutput(t, "quokkaprompt")
	require.Equal(t, uint64(3), after, "Subscribe must resume after the snapshot Seq")

	r.i.mu.Lock()
	defer r.i.mu.Unlock()
	require.Len(t, r.i.portMsgs, 2, "user + assistant mirrored into the transcript")
	require.False(t, r.i.busy)
}

func TestInteractivePortHydratesMidTurn(t *testing.T) {
	port := sessiontest.NewPort(t)
	events := make(chan session.Event, 4)
	args := json.RawMessage(`{"path":"notes.txt"}`)
	snap := session.Snapshot{
		Info:     session.Info{ID: "s1", Run: session.RunStateRunning, Usage: provider.Usage{InputTokens: 7}, ContextUsed: 1234},
		Seq:      42,
		Messages: []provider.Message{portUserMessage("hydratedquestion")},
		Live: session.LiveTurn{TurnID: "t1", AssistantText: "partialanswer", Tools: []session.LiveTool{
			{ID: "c1", Name: "read", Args: args, State: "running"},
		}},
		Queue:    []session.QueuedInput{{ID: "q1", Input: session.Input{Text: "queuedfollowup"}}},
		Pending:  []session.PendingRequest{{ID: "p1", Kind: "confirm"}},
		Deferred: []session.DeferredAction{{ID: "d1", Tool: "bash"}},
		ExtChrome: session.ExtChrome{Statuses: map[string]map[string]session.ExtStatus{
			"ext": {"k": {Level: "info", Text: "extstatusline"}},
		}},
	}
	port.MockStatePort.EXPECT().Snapshot(mock.Anything).Return(snap, nil).Once()
	var after uint64
	expectPortSubscribe(port, events, &after)

	r := startPortInteractive(t, port, nil)
	r.waitOutput(t, "hydratedquestion")
	r.waitOutput(t, "partialanswer")
	r.waitOutput(t, "queuedfollowup")
	r.waitOutput(t, "extstatusline")
	require.Equal(t, uint64(42), after)
	require.Equal(t, session.ID("s1"), r.i.SessionID())
	require.Len(t, r.i.PendingRequests(), 1)
	require.Len(t, r.i.DeferredActions(), 1)

	r.i.mu.Lock()
	defer r.i.mu.Unlock()
	require.True(t, r.i.busy)
	require.Equal(t, 1234, r.i.lastCtxInput)
	require.Equal(t, []string{"c1"}, r.i.toolOrder)
	require.Equal(t, "read", r.i.toolCalls["c1"].Name)
}

func TestInteractivePortHydratesPartialToolArgs(t *testing.T) {
	port := sessiontest.NewPort(t)
	events := make(chan session.Event, 4)
	snap := session.Snapshot{
		Info: session.Info{ID: "s1", Run: session.RunStateRunning},
		Seq:  3,
		Live: session.LiveTurn{TurnID: "t1", Tools: []session.LiveTool{
			{ID: "c1", Name: "bash", ArgsPartial: `{"command":"l`, State: "composing"},
		}},
	}
	port.MockStatePort.EXPECT().Snapshot(mock.Anything).Return(snap, nil).Once()
	expectPortSubscribe(port, events, nil)

	r := startPortInteractive(t, port, nil)
	buf := func() string {
		r.i.mu.Lock()
		defer r.i.mu.Unlock()
		if tc := r.i.toolCalls["c1"]; tc != nil {
			return tc.RawJSONBuf
		}
		return ""
	}
	require.Eventually(t, func() bool { return buf() == `{"command":"l` }, 5*time.Second, 5*time.Millisecond)
	events <- session.Event{Seq: 4, Kind: session.EvAgent, Agent: core.EvToolUseArgs{ID: "c1", Delta: `s`}}
	require.Eventually(t, func() bool { return buf() == `{"command":"ls` }, 5*time.Second, 5*time.Millisecond)
	events <- session.Event{Seq: 5, Kind: session.EvAgent, Agent: core.EvToolCall{ID: "c1", Name: "bash", Args: json.RawMessage(`{"command":"ls"}`)}}
	require.Eventually(t, func() bool { return buf() == `{"command":"ls"}` }, 5*time.Second, 5*time.Millisecond)
}

func TestInteractivePortResnapshotOnMessagesReplaced(t *testing.T) {
	port := sessiontest.NewPort(t)
	events := make(chan session.Event, 4)
	port.MockStatePort.EXPECT().Snapshot(mock.Anything).Return(session.Snapshot{Info: session.Info{ID: "s1"}, Seq: 1, Messages: []provider.Message{portUserMessage("oldtranscript")}}, nil).Once()
	expectPortSubscribe(port, events, nil)
	resnapped := make(chan struct{})
	port.MockStatePort.EXPECT().Snapshot(mock.Anything).RunAndReturn(func(context.Context) (session.Snapshot, error) {
		close(resnapped)
		return session.Snapshot{Info: session.Info{ID: "s1"}, Seq: 5, Messages: []provider.Message{portUserMessage("compactedsummary")}}, nil
	}).Once()

	r := startPortInteractive(t, port, nil)
	r.waitOutput(t, "oldtranscript")
	events <- session.Event{Seq: 5, Kind: session.EvMessagesReplaced, Data: session.MessagesReplacedEvent{}}
	<-resnapped
	r.waitOutput(t, "compactedsummary")

	r.i.mu.Lock()
	defer r.i.mu.Unlock()
	require.Len(t, r.i.portMsgs, 1)
	require.Equal(t, "compactedsummary", r.i.portMsgs[0].Content[0].(provider.TextBlock).Text)
}

// A session that keeps publishing while each snapshot is on its way must not
// send the view into an endless series of snapshots.
func TestInteractivePortResnapshotCatchesUpWithBusySession(t *testing.T) {
	port := sessiontest.NewPort(t)
	events := make(chan session.Event, 64)
	port.MockStatePort.EXPECT().Snapshot(mock.Anything).Return(session.Snapshot{Info: session.Info{ID: "s1"}, Seq: 1}, nil).Once()
	expectPortSubscribe(port, events, nil)
	loop := make(chan func())
	seq := uint64(2)
	note := func(text string) {
		seq++
		events <- session.Event{Seq: seq, Kind: session.EvNote, Data: session.NoteEvent{Note: session.Note{Level: "info", Text: text}}}
	}
	requested, applied := make(chan struct{}), make(chan struct{})
	port.MockStatePort.EXPECT().Snapshot(mock.Anything).RunAndReturn(func(context.Context) (session.Snapshot, error) {
		at := seq
		note("firstwave")
		close(requested)
		<-applied // so this snapshot is outdated
		return session.Snapshot{Info: session.Info{ID: "s1"}, Seq: at}, nil
	}).Once()
	port.MockStatePort.EXPECT().Snapshot(mock.Anything).RunAndReturn(func(context.Context) (session.Snapshot, error) {
		at := seq
		note("secondwave")
		// Run the loop often enough that it would read an event left to it.
		for range 30 {
			ran := make(chan struct{})
			loop <- func() { close(ran) }
			<-ran
		}
		return session.Snapshot{Info: session.Info{ID: "s1"}, Seq: at, Messages: []provider.Message{portUserMessage("freshtranscript")}}, nil
	}).Once()

	r := startPortInteractive(t, port, nil, func(i *Interactive) { i.loopCalls = loop })
	events <- session.Event{Seq: 2, Kind: session.EvMessagesReplaced, Data: session.MessagesReplacedEvent{}}
	<-requested
	r.waitOutput(t, "firstwave")
	close(applied)
	r.waitOutput(t, "freshtranscript")
	r.waitOutput(t, "secondwave")
}

// startHeldResnapshot attaches a session and brings it to a pending refresh
// that holds the event stream, with every event up to Seq 3 applied.
func startHeldResnapshot(t *testing.T, second session.Snapshot) *Interactive {
	t.Helper()
	i, ctx := newPortAlertInteractive(t, &alertTestTerminal{})
	port := i.port.(*sessiontest.Port)
	port.MockStatePort.EXPECT().Snapshot(mock.Anything).Return(session.Snapshot{Info: session.Info{ID: "alert"}, Seq: 2}, nil).Once()
	port.MockStatePort.EXPECT().Snapshot(mock.Anything).Return(second, nil).Once()
	i.handleSessionEvent(ctx, session.Event{Seq: 2, Kind: session.EvMessagesReplaced, Data: session.MessagesReplacedEvent{}})
	// A refresh is pending already, so this one must not start another.
	i.handleSessionEvent(ctx, session.Event{Seq: 3, Kind: session.EvMessagesReplaced, Data: session.MessagesReplacedEvent{}})
	i.applySessionResult(ctx, <-i.sessionResults)
	require.Equal(t, i.events, i.heldEvents)
	return i
}

func TestInteractivePortHeldEventsKeepOneShotEffects(t *testing.T) {
	i := startHeldResnapshot(t, session.Snapshot{Info: session.Info{ID: "alert", Run: session.RunStateIdle}, Seq: 6})
	i.applySessionResult(t.Context(), <-i.sessionResults)
	require.Nil(t, i.heldEvents)
	// The snapshot covers these events, which were left unread.
	insert := session.Event{Seq: 4, Kind: session.EvExtInsert, Data: session.ExtInsertEvent{Text: "inserted"}}
	covered := []session.Event{
		insert,
		{Seq: 5, Kind: session.EvAgent, Agent: core.EvUserMessage{Message: portUserMessage("covered")}},
		{Seq: 6, Kind: session.EvAgent, Agent: core.EvTurnEnd{Stop: provider.StopEnd}},
		insert, // replayed
	}
	for _, ev := range covered {
		require.False(t, i.handleSessionEvent(t.Context(), ev))
	}
	require.Equal(t, "inserted", i.ed.Value())
	require.Empty(t, i.portMsgs)
	require.NotNil(t, i.pendingAlert)
}

// Core reports a turn end after each step and retry, so only the last one
// before the session went idle counts.
func TestInteractivePortCoveredTurnAlertsOnce(t *testing.T) {
	end := func(stop provider.StopReason) core.EvTurnEnd { return core.EvTurnEnd{Stop: stop} }
	for name, tc := range map[string]struct {
		run   session.RunState
		turns []core.AgentEvent
		alert bool
	}{
		"steps":     {session.RunStateIdle, []core.AgentEvent{end(provider.StopToolUse), core.EvTurnStart{}, end(provider.StopEnd)}, true},
		"cancelled": {session.RunStateIdle, []core.AgentEvent{end(provider.StopToolUse), core.EvTurnStart{}, end(provider.StopAborted)}, false},
		"busy":      {session.RunStateRunning, []core.AgentEvent{end(provider.StopEnd)}, false},
	} {
		t.Run(name, func(t *testing.T) {
			last := uint64(3 + len(tc.turns))
			i := startHeldResnapshot(t, session.Snapshot{Info: session.Info{ID: "alert", Run: tc.run}, Seq: last})
			i.applySessionResult(t.Context(), <-i.sessionResults)
			for n, ev := range tc.turns {
				require.Nil(t, i.pendingAlert, "alert before every covered event was read")
				i.handleSessionEvent(t.Context(), session.Event{Seq: uint64(4 + n), Kind: session.EvAgent, Agent: ev})
			}
			require.Equal(t, tc.alert, i.pendingAlert != nil)
			if tc.run == session.RunStateRunning {
				i.handleSessionEvent(t.Context(), session.Event{Seq: last + 1, Kind: session.EvInfo, Data: session.InfoEvent{Info: session.Info{ID: "alert", Run: session.RunStateIdle}}})
				require.NotNil(t, i.pendingAlert)
			}
		})
	}
}

// A turn that ended before the refresh was applied still alerts.
func TestInteractivePortRefreshKeepsTurnEnd(t *testing.T) {
	i, ctx := newPortAlertInteractive(t, &alertTestTerminal{})
	idle := session.Info{ID: "alert", Run: session.RunStateIdle}
	i.port.(*sessiontest.Port).MockStatePort.EXPECT().Snapshot(mock.Anything).Return(session.Snapshot{Info: idle, Seq: 4}, nil).Once()
	i.handleSessionEvent(ctx, session.Event{Seq: 2, Kind: session.EvInfo, Data: session.InfoEvent{Info: session.Info{ID: "alert", Run: session.RunStateRunning}}})
	i.handleSessionEvent(ctx, session.Event{Seq: 3, Kind: session.EvMessagesReplaced, Data: session.MessagesReplacedEvent{}})
	i.handleSessionEvent(ctx, session.Event{Seq: 4, Kind: session.EvAgent, Agent: core.EvTurnEnd{Stop: provider.StopEnd}})
	i.applySessionResult(ctx, <-i.sessionResults)
	require.NotNil(t, i.pendingAlert)
}

func TestInteractivePortResnapshotRetriesForSkippedRequest(t *testing.T) {
	i, ctx := newPortAlertInteractive(t, &alertTestTerminal{})
	port := i.port.(*sessiontest.Port)
	port.MockStatePort.EXPECT().Snapshot(mock.Anything).Return(session.Snapshot{}, errors.New("lost")).Twice()
	for seq := uint64(2); seq <= 3; seq++ {
		i.handleSessionEvent(ctx, session.Event{Seq: seq, Kind: session.EvMessagesReplaced, Data: session.MessagesReplacedEvent{}})
	}
	i.applySessionResult(ctx, <-i.sessionResults)
	require.Empty(t, i.statusErr)
	i.applySessionResult(ctx, <-i.sessionResults)
	require.Contains(t, i.statusErr, "lost") // no further request to serve
	require.Zero(t, i.resnapshotGen)
}

func TestInteractivePortResnapshotAcceptsRestartedSequence(t *testing.T) {
	i := startHeldResnapshot(t, session.Snapshot{Info: session.Info{ID: "alert"}, Seq: 0, Messages: []provider.Message{portUserMessage("restarted")}})
	i.applySessionResult(t.Context(), <-i.sessionResults)
	require.Nil(t, i.heldEvents)
	require.Len(t, i.portMsgs, 1)
	i.handleSessionEvent(t.Context(), session.Event{Seq: 1, Kind: session.EvTitle, Data: session.TitleEvent{Title: "live"}})
	require.Equal(t, "live", i.sessionTitle)
}

func TestOpenPortStreamRetriesOnlyExpiredSnapshots(t *testing.T) {
	refused := errors.New("refused")
	for name, tc := range map[string]struct {
		subscribe []error
		want      error
	}{
		"expired once":   {subscribe: []error{session.ErrSeqTooOld, nil}},
		"always expired": {subscribe: []error{session.ErrSeqTooOld, session.ErrSeqTooOld, session.ErrSeqTooOld}, want: session.ErrSeqTooOld},
		"refused":        {subscribe: []error{refused}, want: refused},
	} {
		t.Run(name, func(t *testing.T) {
			port := sessionmocks.NewMockStatePort(t)
			for n, err := range tc.subscribe {
				seq := uint64(n + 1)
				port.EXPECT().Snapshot(mock.Anything).Return(session.Snapshot{Seq: seq}, nil).Once()
				port.EXPECT().Subscribe(mock.Anything, seq).Return(nil, err).Once()
			}
			snap, _, cancel, err := openPortStream(t.Context(), t.Context(), port)
			require.ErrorIs(t, err, tc.want)
			if err == nil {
				cancel()
				require.Equal(t, uint64(len(tc.subscribe)), snap.Seq)
			}
		})
	}
}

// The deadline of the calls bounds the subscribe, but not the stream.
func TestOpenPortStreamDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		port := sessionmocks.NewMockStatePort(t)
		port.EXPECT().Snapshot(mock.Anything).Return(session.Snapshot{}, nil).Twice()
		var stream context.Context
		port.EXPECT().Subscribe(mock.Anything, uint64(0)).RunAndReturn(func(ctx context.Context, _ uint64) (<-chan session.Event, error) {
			stream = ctx
			return nil, nil
		}).Once()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		_, _, stop, err := openPortStream(ctx, t.Context(), port)
		require.NoError(t, err)
		<-ctx.Done()
		synctest.Wait()
		require.NoError(t, stream.Err())
		stop()

		port.EXPECT().Subscribe(mock.Anything, uint64(0)).RunAndReturn(func(ctx context.Context, _ uint64) (<-chan session.Event, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}).Once()
		ctx, cancel = context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		_, _, _, err = openPortStream(ctx, t.Context(), port)
		require.ErrorIs(t, err, context.DeadlineExceeded)
	})
}

func TestInteractivePortDetachedByOtherExits(t *testing.T) {
	port := sessiontest.NewPort(t)
	events := make(chan session.Event, 2)
	port.MockStatePort.EXPECT().Snapshot(mock.Anything).Return(session.Snapshot{Info: session.Info{ID: "s1"}}, nil).Once()
	expectPortSubscribe(port, events, nil)

	r := startPortInteractive(t, port, nil)
	events <- session.Event{Kind: session.EvAttach, Data: session.AttachEvent{State: session.AttachStateDetached, Reason: "detached_by_other"}}
	require.NoError(t, r.waitExit(t), "detached_by_other is a clean exit (status 0)")
	require.Equal(t, detachedByOtherNotice, r.i.ExitNotice())
	out := r.term.String()
	cleanupEnd := strings.LastIndex(out, "\x1b[?25h") // SeqShowCursor ends terminal restore
	notice := strings.LastIndex(out, detachedByOtherNotice)
	require.Greater(t, notice, cleanupEnd, "notice must be printed after the terminal is restored")
}

func TestInteractivePortSuccessorReattach(t *testing.T) {
	port := sessiontest.NewPort(t)
	events := make(chan session.Event, 2)
	port.MockStatePort.EXPECT().Snapshot(mock.Anything).Return(session.Snapshot{Info: session.Info{ID: "s1"}, Messages: []provider.Message{portUserMessage("beforeclear")}}, nil).Once()
	expectPortSubscribe(port, events, nil)

	successor := sessiontest.NewPort(t)
	successorEvents := make(chan session.Event, 2)
	successor.MockStatePort.EXPECT().Snapshot(mock.Anything).Return(session.Snapshot{Info: session.Info{ID: "s2"}, Seq: 9, Messages: []provider.Message{portUserMessage("freshsession")}}, nil).Once()
	var after uint64
	expectPortSubscribe(successor, successorEvents, &after)

	client := newMockSessionClient(t)
	client.EXPECT().Attach(mock.Anything, session.ID("s2")).Return(successor, nil).Once()

	r := startPortInteractive(t, port, client)
	r.waitOutput(t, "beforeclear")
	events <- session.Event{Kind: session.EvClosed, Data: session.ClosedEvent{Reason: "cleared", Successor: "s2"}}
	close(events)
	r.waitOutput(t, "freshsession")
	require.Equal(t, session.ID("s2"), r.i.SessionID())
	require.Equal(t, successor, r.i.SessionPort())
	require.Equal(t, uint64(9), after)

	// The old stream closing must not end Run: the successor stream owns it.
	successorEvents <- session.Event{Seq: 10, Kind: session.EvNote, Data: session.NoteEvent{Note: session.Note{Level: "info", Text: "stillattached"}}}
	r.waitOutput(t, "stillattached")
	select {
	case err := <-r.done:
		t.Fatalf("Run exited after successor reattach: %v", err)
	default:
	}
}

func TestInteractivePortDropsEventsCoveredBySnapshot(t *testing.T) {
	port := sessiontest.NewPort(t)
	events := make(chan session.Event, 8)
	port.MockStatePort.EXPECT().Snapshot(mock.Anything).Return(session.Snapshot{Info: session.Info{ID: "s1"}, Seq: 1}, nil).Once()
	expectPortSubscribe(port, events, nil)
	covered := portUserMessage("coveredmessage")
	resnapped := make(chan struct{})
	port.MockStatePort.EXPECT().Snapshot(mock.Anything).RunAndReturn(func(context.Context) (session.Snapshot, error) {
		close(resnapped)
		return session.Snapshot{Info: session.Info{ID: "s1"}, Seq: 3, Messages: []provider.Message{covered}}, nil
	}).Once()

	r := startPortInteractive(t, port, nil)
	events <- session.Event{Seq: 2, Kind: session.EvMessagesReplaced, Data: session.MessagesReplacedEvent{}}
	<-resnapped
	r.waitOutput(t, "coveredmessage")
	// Seq 3 is already part of the snapshot; Seq 4 is new.
	events <- session.Event{Seq: 3, Kind: session.EvAgent, Agent: core.EvUserMessage{Message: covered}}
	events <- session.Event{Seq: 4, Kind: session.EvAgent, Agent: core.EvUserMessage{Message: portUserMessage("newmessage")}}
	r.waitOutput(t, "newmessage")

	r.i.mu.Lock()
	defer r.i.mu.Unlock()
	require.Len(t, r.i.portMsgs, 2, "replayed Seq 3 must not duplicate the snapshot message")
	require.Equal(t, uint64(4), r.i.lastSeq)
}

func TestInteractivePortBlockingSnapshotKeepsLoopResponsive(t *testing.T) {
	port := sessiontest.NewPort(t)
	events := make(chan session.Event, 8)
	port.MockStatePort.EXPECT().Snapshot(mock.Anything).Return(session.Snapshot{Info: session.Info{ID: "s1"}, Seq: 1}, nil).Once()
	expectPortSubscribe(port, events, nil)
	release := make(chan struct{})
	port.MockStatePort.EXPECT().Snapshot(mock.Anything).RunAndReturn(func(ctx context.Context) (session.Snapshot, error) {
		select {
		case <-release:
		case <-ctx.Done():
		}
		<-ctx.Done() // the bounded call times out
		return session.Snapshot{}, ctx.Err()
	}).Once()

	r := startPortInteractive(t, port, nil, func(i *Interactive) { i.sessionTimeout = 300 * time.Millisecond })
	events <- session.Event{Seq: 2, Kind: session.EvMessagesReplaced, Data: session.MessagesReplacedEvent{}}
	// While Snapshot blocks, the loop must still apply events and render.
	events <- session.Event{Seq: 3, Kind: session.EvNote, Data: session.NoteEvent{Note: session.Note{Level: "info", Text: "loopstillalive"}}}
	r.waitOutput(t, "loopstillalive")
	close(release)
	r.waitOutput(t, "session snapshot: context deadline exceeded")
	select {
	case err := <-r.done:
		t.Fatalf("Run exited on snapshot timeout: %v", err)
	default:
	}
}
