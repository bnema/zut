package session

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/bnema/zut/packages/agent/internal/orchestration"
	"github.com/bnema/zut/packages/agent/subagents"
	"github.com/bnema/zut/packages/agent/tools"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/provider/providermocks"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

const (
	evidenceWording = "worker evidence"
	summaryWording  = "collective outcome"
)

func heldReport() core.QueuedMessage {
	return core.QueuedMessage{Text: "[auto-subagents update]\n- worker: " + reportMarker, HostEvent: true, Origin: string(InputOriginResident)}
}

func reportInput() Input {
	return Input{Text: heldReport().Text, HostEvent: true, Origin: InputOriginResident}
}

// transcriptReports counts the report in the messages of ag.
func transcriptReports(ag *core.Agent) int {
	return reportCount(provider.Request{Messages: ag.Messages()})
}

// A new directory never receives the old project's reports.
func TestChangeCWDDiscardsHeldReports(t *testing.T) {
	for name, failure := range map[string]error{"changed": nil, "failed": errors.New("no such directory")} {
		t.Run(name, func(t *testing.T) {
			c, ctx := newTestController(t)
			store := newMockSessionStoreLocal(t)
			store.EXPECT().ChangeCWD("/other").Return(failure).Once()
			store.EXPECT().CurrentSessionPath().Return("").Maybe()
			store.EXPECT().CurrentGoal().Return(nil).Maybe()
			store.EXPECT().CurrentPlan().Return(nil).Maybe()
			store.EXPECT().CurrentGoalHistory().Return(nil).Maybe()
			builder := newMockAgentBuilderLocal(t)
			if failure == nil {
				builder.EXPECT().BuildAgent().Return(core.NewAgent(providermocks.NewMockClient(t), "model", "", nil), "p", "m", nil).Once()
			}
			old := core.NewAgent(providermocks.NewMockClient(t), "model", "", nil)
			require.NoError(t, c.call(ctx, func() {
				c.turn.agent = old
				c.deps.SessionStore, c.deps.AgentBuilder, c.deps.Headless = store, builder, true
				c.turn.held = []core.QueuedMessage{heldReport()}
				old.QueuePrompt(heldReport())
				c.enqueue(reportInput())
			}))
			err := c.ChangeCWD(ctx, "/other")
			var waiting int
			var chips []QueuedInput
			require.NoError(t, c.call(ctx, func() {
				waiting = len(c.turn.held) + len(c.turn.queue) + c.turn.agent.QueuedMessageCount()
				chips = c.turn.pendingInputs()
				c.deps.SessionStore = nil
			}))
			if failure != nil {
				require.ErrorIs(t, err, failure)
				require.Equal(t, 3, waiting)
				return
			}
			require.NoError(t, err)
			require.Zero(t, waiting)
			require.Empty(t, chips)
		})
	}
}

// A user abort or a declined rescue never starts a turn from a report.
func TestStoppedCompactionHoldsReports(t *testing.T) {
	for _, tc := range []struct {
		name            string
		rescue, decline bool
		reportIsTrigger bool
		userQueued      bool
	}{
		{name: "abort"},
		{name: "abort report trigger", reportIsTrigger: true},
		{name: "abort with user input", userQueued: true},
		{name: "abort rescue", rescue: true},
		{name: "abort rescue report trigger", rescue: true, reportIsTrigger: true},
		{name: "decline rescue", rescue: true, decline: true},
		{name: "decline rescue report trigger", rescue: true, decline: true, reportIsTrigger: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, ctx := newTestController(t)
			client := providermocks.NewMockClient(t)
			failCurrentWork(client)
			client.EXPECT().Name().Return("openai").Maybe()
			started := make(chan struct{})
			turns := make(chan provider.Request, 4)
			calls := 0
			client.EXPECT().Stream(mock.Anything, mock.Anything).RunAndReturn(func(run context.Context, req provider.Request) (<-chan provider.Event, error) {
				calls++
				if calls > 1 {
					turns <- req
					return textReply("ok"), nil
				}
				if tc.rescue {
					return nil, errors.New("http 503 service unavailable")
				}
				close(started)
				<-run.Done()
				return nil, run.Err()
			})
			ag := core.NewAgent(client, "model", "", nil)
			ag.MaxRetries = 0
			for range 6 {
				ag.AppendUserContext("original", nil)
			}
			events, err := c.Subscribe(ctx, 0)
			require.NoError(t, err)
			require.NoError(t, c.call(ctx, func() {
				c.attach = AttachStateAttached
				c.settings.title = "t"
				c.turn.agent = ag
				c.deps.AgentBuilder = newMockAgentBuilderLocal(t)
				if tc.reportIsTrigger {
					trigger := reportInput()
					require.NoError(t, c.beginCompact(&trigger))
				} else {
					require.NoError(t, c.beginCompact(nil))
					c.enqueue(reportInput())
				}
				if tc.userQueued {
					c.enqueue(Input{Text: "mine", Origin: InputOriginUser, Mode: SubmitModeQueue})
				}
			}))
			if tc.rescue {
				pending := nextKinds(t, ctx, events, EvPending).Data.(PendingEvent).Pending
				if tc.decline {
					require.NoError(t, c.AnswerQuestion(ctx, pending.ID, nil))
				} else {
					require.NoError(t, c.Abort(ctx))
				}
			} else {
				recv(t, ctx, (<-chan struct{})(started))
				require.NoError(t, c.Abort(ctx))
			}
			waitIdle(t, c, ctx)
			if tc.userQueued {
				require.Equal(t, 1, reportCount(recv(t, ctx, turns)))
				require.Empty(t, turns)
				return
			}
			require.Empty(t, turns, "no turn starts from a report alone")
			require.NoError(t, c.call(ctx, func() {
				require.False(t, c.compact.skipOnce, "the next prompt must still auto-compact")
			}))
			require.NoError(t, c.Submit(ctx, Input{Text: "next"}))
			req := recv(t, ctx, turns)
			require.Equal(t, 1, reportCount(req))
			waitIdle(t, c, ctx)
		})
	}
}

// The same for the rescue of a failed turn.
func TestStoppedTurnRescueHoldsReports(t *testing.T) {
	for _, decline := range []bool{false, true} {
		t.Run(map[bool]string{false: "abort", true: "decline"}[decline], func(t *testing.T) {
			c, ctx, goal, _ := rescueController(t)
			goal.EXPECT().goalOnAbort().Return().Maybe()
			goal.EXPECT().goalAfterTurn(mock.Anything).Return().Maybe()
			calls := 0
			_, requests := scriptedAgent(t, c, ctx, nil, func(int) <-chan provider.Event {
				calls++
				if calls > 1 {
					return textReply("ok")
				}
				ch := make(chan provider.Event, 1)
				ch <- provider.EventDone{Stop: provider.StopError, Err: errors.New("http 401")}
				close(ch)
				return ch
			})
			events, err := c.Subscribe(ctx, 0)
			require.NoError(t, err)
			require.NoError(t, c.call(ctx, func() {
				c.confirmSeam = c
				c.attach = AttachStateAttached
				c.deps.AgentBuilder = newMockAgentBuilderLocal(t)
			}))
			require.NoError(t, c.Submit(ctx, Input{Text: "go"}))
			recv(t, ctx, requests)
			pending := nextKinds(t, ctx, events, EvPending).Data.(PendingEvent).Pending
			deliverReportNow(t, c, ctx)
			if decline {
				require.NoError(t, c.AnswerQuestion(ctx, pending.ID, nil))
			} else {
				require.NoError(t, c.Abort(ctx))
			}
			waitIdle(t, c, ctx)
			require.Empty(t, requests, "no turn starts from a report alone")
			require.NoError(t, c.Submit(ctx, Input{Text: "next"}))
			require.Equal(t, 1, reportCount(recv(t, ctx, requests)))
			waitIdle(t, c, ctx)
		})
	}
}

// The rescue retry carries a report-started turn's report once.
func TestRescueRetryCarriesReportOnce(t *testing.T) {
	for _, injected := range []bool{true, false} {
		t.Run(map[bool]string{true: "injected", false: "not injected"}[injected], func(t *testing.T) {
			c, ctx, goal, confirm := rescueController(t)
			goal.EXPECT().goalAfterTurn(mock.Anything).Return().Maybe()
			confirm.EXPECT().awaitPending(mock.Anything, mock.Anything).Return([]tools.QuestionAnswer{{Custom: "openai/new"}}, nil).Once()
			client := providermocks.NewMockClient(t)
			client.EXPECT().Name().Return("openai").Maybe()
			retried := make(chan provider.Request, 2)
			client.EXPECT().Stream(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req provider.Request) (<-chan provider.Event, error) {
				retried <- req
				return textReply("ok"), nil
			})
			next := core.NewAgent(client, "new", "", nil)
			builder := newMockAgentBuilderLocal(t)
			builder.EXPECT().BuildAgentForRescue("openai", "new").Return(next, "openai", "new", nil).Once()
			require.NoError(t, c.call(ctx, func() { c.deps.AgentBuilder = builder }))
			if injected {
				old := rateLimitedAgent(t)
				require.NoError(t, c.call(ctx, func() {
					c.turn.agent = old
					c.enqueue(reportInput())
					c.drainQueued()
				}))
			} else {
				old := core.NewAgent(providermocks.NewMockClient(t), "old", "", nil)
				require.NoError(t, c.call(ctx, func() {
					in := reportInput()
					c.turn.agent, c.turn.busy, c.turn.input = old, true, &in
					old.QueuePrompt(heldReport())
					c.finishTurn(context.Background(), errors.New("http 401"))
				}))
			}
			require.Equal(t, 1, reportCount(recv(t, ctx, retried)))
			waitIdle(t, c, ctx)
			require.Empty(t, retried)
			require.Equal(t, 1, transcriptReports(next))
		})
	}
}

// A report joining a turn started by something else reads as worker
// evidence; one that starts its own turn asks for a summary.
func TestReportWordingFollowsDestination(t *testing.T) {
	for _, tc := range []struct {
		name    string
		trigger *Input
		abort   bool
		want    string
	}{
		{name: "joins resumed turn", trigger: &Input{Text: "keep working", Origin: InputOriginUser}, want: evidenceWording},
		{name: "starts its own turn after compact", want: summaryWording},
		{name: "held then loaded with a prompt", abort: true, want: evidenceWording},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, ctx, _ := integratedController(t)
			started, release, prompts := make(chan struct{}), make(chan struct{}), make(chan string, 4)
			ag := compactingClient(t, started, release, prompts)
			require.NoError(t, c.call(ctx, func() {
				c.turn.agent = ag
				require.NoError(t, c.beginCompact(tc.trigger))
			}))
			recv(t, ctx, (<-chan struct{})(started))
			deliverReportNow(t, c, ctx)
			chips := pendingReports(t, c, ctx)
			require.Len(t, chips, 1)
			require.Contains(t, chips[0].Input.Text, "[auto-subagents update]")
			if tc.abort {
				require.NoError(t, c.Abort(ctx))
				waitIdle(t, c, ctx)
				require.NoError(t, c.Submit(ctx, Input{Text: "next"}))
			} else {
				close(release)
			}
			got := recv(t, ctx, (<-chan string)(prompts))
			require.Contains(t, got, reportMarker)
			require.Contains(t, got, tc.want)
			waitIdle(t, c, ctx)
		})
	}
}

// Aborting the auto-compaction of a rescue retry must not hold a report the
// transcript already has.
func TestAbortedRetryCompactionDoesNotHoldDeliveredReport(t *testing.T) {
	c, ctx, goal, confirm := rescueController(t)
	goal.EXPECT().goalAfterTurn(mock.Anything).Return().Maybe()
	confirm.EXPECT().awaitPending(mock.Anything, mock.Anything).Return([]tools.QuestionAnswer{{Custom: "openai/new"}}, nil).Once()
	client := providermocks.NewMockClient(t)
	failCurrentWork(client)
	client.EXPECT().Name().Return("openai").Maybe()
	summarizing := make(chan struct{})
	turns := make(chan provider.Request, 2)
	calls := 0
	client.EXPECT().Stream(mock.Anything, mock.Anything).RunAndReturn(func(run context.Context, req provider.Request) (<-chan provider.Event, error) {
		calls++
		if calls == 1 {
			close(summarizing)
			<-run.Done()
			return nil, run.Err()
		}
		turns <- req
		return textReply("ok"), nil
	})
	next := core.NewAgent(client, "new", "", nil)
	builder := newMockAgentBuilderLocal(t)
	builder.EXPECT().BuildAgentForRescue("openai", "new").RunAndReturn(func(string, string) (*core.Agent, string, string, error) {
		// The retry finds the context full and compacts first.
		require.NoError(t, c.call(ctx, func() {
			c.turn.projection.ContextUsed, c.turn.projection.ContextMax = 90, 100
		}))
		return next, "openai", "new", nil
	}).Once()
	old := rateLimitedAgent(t)
	for range 6 {
		old.AppendUserContext("original", nil)
	}
	require.NoError(t, c.call(ctx, func() {
		c.turn.agent, c.deps.AgentBuilder = old, builder
		c.enqueue(reportInput())
		c.drainQueued()
	}))
	recv(t, ctx, (<-chan struct{})(summarizing))
	require.NoError(t, c.Abort(ctx))
	waitIdle(t, c, ctx)
	require.NoError(t, c.call(ctx, func() { c.turn.projection.ContextUsed = 0 }))
	require.NoError(t, c.Submit(ctx, Input{Text: "next"}))
	require.Equal(t, 1, reportCount(recv(t, ctx, turns)))
	waitIdle(t, c, ctx)
}

// Reports queued together share the turn they start, each asking for a summary.
func TestReportsSharingTheirOwnTurnAskForSummary(t *testing.T) {
	c, ctx, _ := integratedController(t)
	_, requests := scriptedAgent(t, c, ctx, nil, func(int) <-chan provider.Event { return textReply("done") })
	require.NoError(t, c.call(ctx, func() {
		done := []orchestration.Action{{Kind: orchestration.ActionRunManager, Completions: []subagents.Completion{{AgentID: "worker", Summary: reportMarker}}}}
		c.res.deliver(done)
		c.res.deliver(done)
		c.drainQueued()
	}))
	var reports []string
	for _, m := range recv(t, ctx, requests).Messages {
		if b, ok := m.Content[len(m.Content)-1].(provider.TextBlock); ok && strings.Contains(b.Text, reportMarker) {
			reports = append(reports, b.Text)
		}
	}
	require.Len(t, reports, 2)
	for _, text := range reports {
		require.Contains(t, text, summaryWording)
		require.NotContains(t, text, evidenceWording)
	}
	waitIdle(t, c, ctx)
}

// A model switch that takes a waiting report off the old agent removes its chip.
func TestModelSwitchClearsWaitingReportChip(t *testing.T) {
	c, ctx, _ := integratedController(t)
	ag, _ := scriptedAgent(t, c, ctx, nil, func(int) <-chan provider.Event { return textReply("done") })
	require.NoError(t, c.call(ctx, func() { c.turn.busy = true }))
	deliverReportNow(t, c, ctx)
	require.Len(t, pendingReports(t, c, ctx), 1)
	builder := newMockAgentBuilderLocal(t)
	builder.EXPECT().BuildAgentFor("p", "m").Return(core.NewAgent(ag.Client, "m", "", nil), "p", "m", nil).Once()
	require.NoError(t, c.call(ctx, func() { c.turn.busy = false; c.deps.AgentBuilder = builder }))
	snap, err := c.Snapshot(ctx)
	require.NoError(t, err)
	events, err := c.Subscribe(ctx, snap.Seq)
	require.NoError(t, err)
	require.NoError(t, c.SetModel(ctx, "p", "m"))
	// SetModel publishes Info last, so a queue event precedes it.
	cleared := false
	for done := false; !done; {
		ev := recv(t, ctx, events)
		if q, ok := ev.Data.(QueueEvent); ok {
			cleared = len(q.Queue) == 0
		}
		done = ev.Kind == EvInfo
	}
	require.True(t, cleared, "clients still show the chip")
}
