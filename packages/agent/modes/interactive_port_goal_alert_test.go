package modes

import (
	"context"
	"testing"

	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/agent/session/sessiontest"
	"github.com/bnema/zut/packages/core"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestPortGoalTransitionAlerts(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		for _, status := range []core.GoalStatus{core.GoalBlocked, core.GoalPaused} {
			for _, infoFirst := range []bool{true, false} {
				term := &alertTestTerminal{}
				i := newQueuePortInteractive(t, sessiontest.NewPort(t), session.Snapshot{Info: session.Info{ID: "s1", Goal: &session.GoalSummary{Status: string(core.GoalActive)}}}, InteractiveConfig{Terminal: term, TerminalAlertsEnabled: &enabled})
				goal := session.Event{Kind: session.EvGoal, Data: session.GoalEvent{Status: string(status)}}
				info := session.Event{Kind: session.EvInfo, Data: session.InfoEvent{Info: session.Info{ID: "s1", Goal: &session.GoalSummary{Status: string(status)}}}}
				events := []session.Event{goal, info, goal}
				if infoFirst {
					events = []session.Event{info, goal, info}
				}
				for _, ev := range events {
					i.handleSessionEvent(context.Background(), ev)
				}
				want := ""
				if enabled {
					want = "\a"
				}
				require.Equal(t, want, term.String(), "status=%s infoFirst=%v enabled=%v", status, infoFirst, enabled)
				require.Equal(t, status, i.goalStatus)
			}
		}
	}
}

func TestPortGoalCommandForms(t *testing.T) {
	for _, tt := range []struct {
		command string
		want    session.GoalCommand
	}{
		{"/goal pause", session.GoalCommand{Op: "pause"}},
		{"/goal resume", session.GoalCommand{Op: "resume"}},
		{"/goal clear", session.GoalCommand{Op: "clear"}},
		{"/goal ship it", session.GoalCommand{Op: "set", Objective: "ship it"}},
	} {
		t.Run(tt.command, func(t *testing.T) {
			port := sessiontest.NewPort(t)
			called := make(chan struct{})
			port.MockGoalPort.EXPECT().SetGoal(mock.Anything, tt.want).RunAndReturn(func(context.Context, session.GoalCommand) error { close(called); return nil }).Once()
			i := newQueuePortInteractive(t, port, session.Snapshot{}, InteractiveConfig{})
			i.runSlash(context.Background(), tt.command)
			waitSignal(t, called, "SetGoal")
		})
	}
}

// Bare /goal and /goal status read client state; no SetGoal call (the mock
// has no expectation for it).
func TestPortGoalStatusIsLocal(t *testing.T) {
	port := sessiontest.NewPort(t)
	i := newQueuePortInteractive(t, port, session.Snapshot{Info: session.Info{ID: "s1", Goal: &session.GoalSummary{Objective: "ship it", Status: "active"}}}, InteractiveConfig{})
	i.runSlash(context.Background(), "/goal")
	require.Equal(t, "goal active: ship it", i.statusOK)

	budget := uint64(100)
	i.handleSessionEvent(context.Background(), session.Event{Seq: 2, Kind: session.EvGoal, Data: session.GoalEvent{
		Goal:   &core.SessionGoal{Objective: "ship it", Status: core.GoalPaused, Owner: core.GoalOwnerManager, TokensUsed: 40, TokenBudget: &budget, Reason: "waiting"},
		Status: string(core.GoalPaused),
	}})
	i.runSlash(context.Background(), "/goal status")
	require.Equal(t, "goal paused (manager): ship it (40 / 100 tokens) (waiting)", i.statusOK)

	i.handleSessionEvent(context.Background(), session.Event{Seq: 3, Kind: session.EvGoal, Data: session.GoalEvent{}})
	i.runSlash(context.Background(), "/goal")
	require.Equal(t, "no autonomous goal", i.statusOK)
	port.MockGoalPort.AssertNotCalled(t, "SetGoal", mock.Anything, mock.Anything)
}

// /goal history renders the snapshot history, then the fresher history a
// GoalEvent carries; an event without history (older daemon) keeps it.
func TestPortGoalHistoryFollowsGoalEvents(t *testing.T) {
	port := sessiontest.NewPort(t)
	i := newQueuePortInteractive(t, port, session.Snapshot{Info: session.Info{ID: "s1"}, GoalHistory: []core.SessionGoal{{Objective: "first", Status: core.GoalDone}}}, InteractiveConfig{})
	i.runSlash(context.Background(), "/goal history")
	require.Equal(t, "goal history: done (user): first", i.statusOK)

	history := []core.SessionGoal{{Objective: "first", Status: core.GoalDone}, {Objective: "second", Status: core.GoalSuperseded, Owner: core.GoalOwnerManager, Reason: "replaced"}}
	i.handleSessionEvent(context.Background(), session.Event{Seq: 2, Kind: session.EvGoal, Data: session.GoalEvent{Goal: &core.SessionGoal{Objective: "third", Status: core.GoalActive}, Status: "active", History: history}})
	want := "goal history: done (user): first → superseded (manager): second (replaced)"
	i.runSlash(context.Background(), "/goal history")
	require.Equal(t, want, i.statusOK)

	i.handleSessionEvent(context.Background(), session.Event{Seq: 3, Kind: session.EvGoal, Data: session.GoalEvent{Status: ""}})
	i.runSlash(context.Background(), "/goal history")
	require.Equal(t, want, i.statusOK)
	port.MockGoalPort.AssertNotCalled(t, "SetGoal", mock.Anything, mock.Anything)
}
