package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/provider/providermocks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// workRequest is one current work request waiting for the test's answer.
type workRequest struct {
	ctx    context.Context
	in     core.CurrentWorkInput
	answer chan string
}

// workFixture is a controller whose side requests the test answers.
type workFixture struct {
	c      *Controller
	ctx    context.Context
	events <-chan Event
	work   chan workRequest
	titles chan chan string
	turns  chan provider.Request
}

func newWorkFixture(t *testing.T) *workFixture {
	t.Helper()
	c, ctx, _ := integratedController(t)
	f := &workFixture{c: c, ctx: ctx, work: make(chan workRequest, 8), titles: make(chan chan string, 2), turns: make(chan provider.Request, 8)}
	client := providermocks.NewMockClient(t)
	client.EXPECT().Name().Return("test").Maybe()
	client.EXPECT().Stream(mock.Anything, mock.Anything).RunAndReturn(func(run context.Context, req provider.Request) (<-chan provider.Event, error) {
		switch {
		case isCurrentWorkRequest(req):
			r := workRequest{ctx: run, answer: make(chan string, 1)}
			assert.NoError(t, json.Unmarshal([]byte(req.Messages[0].Content[0].(provider.TextBlock).Text), &r.in))
			f.work <- r
			// Answers even once cancelled, as a late answer would.
			text := <-r.answer
			if text == "fail" {
				return nil, errors.New("boom")
			}
			return textReply(text), nil
		case req.System != "" && req.MaxTokens == 16:
			answer := make(chan string, 1)
			f.titles <- answer
			return textReply(<-answer), nil
		}
		f.turns <- req
		return textReply("answer to " + lastUserText(req)), nil
	}).Maybe()
	ag := core.NewAgent(client, "test", "", nil)
	require.NoError(t, c.call(ctx, func() { c.turn.agent = ag }))
	events, err := c.Subscribe(ctx, 0)
	require.NoError(t, err)
	f.events = events
	return f
}

func (f *workFixture) submit(t *testing.T, in Input) {
	t.Helper()
	require.NoError(t, f.c.Submit(f.ctx, in))
}

// settle answers the latest request and waits until its result was applied.
func (f *workFixture) settle(t *testing.T, r workRequest, text string) {
	t.Helper()
	var done <-chan struct{}
	require.NoError(t, f.c.call(f.ctx, func() { done = f.c.work.done }))
	r.answer <- text
	recv(t, f.ctx, done)
}

func (f *workFixture) line() string { return f.c.Info().CurrentWork }

// noRequest requires that the latest submit started no request.
func (f *workFixture) noRequest(t *testing.T) {
	t.Helper()
	require.NoError(t, f.c.call(f.ctx, func() {
		if f.c.work.done != nil {
			select {
			case <-f.c.work.done:
			default:
				t.Error("a request is running")
			}
		}
	}))
	require.Empty(t, f.work)
}

// infoLines returns the lines of the Info events published so far, without
// repeats.
func (f *workFixture) infoLines(t *testing.T) []string {
	t.Helper()
	require.NoError(t, f.c.call(f.ctx, func() { f.c.publish(EvNote, NoteEvent{Note: Note{Text: "end"}}) }))
	var lines []string
	last := ""
	for {
		ev := recv(t, f.ctx, f.events)
		switch data := ev.Data.(type) {
		case InfoEvent:
			if data.Info.CurrentWork != last {
				last = data.Info.CurrentWork
				lines = append(lines, last)
			}
		case NoteEvent:
			if data.Note.Text == "end" {
				return lines
			}
		}
	}
}

// titled gives the session its title, so messages ask for a line.
func (f *workFixture) titled(t *testing.T) {
	t.Helper()
	require.NoError(t, f.c.call(f.ctx, func() { f.c.settings.title = "t" }))
}

func TestCurrentWorkFollowsUserMessages(t *testing.T) {
	f := newWorkFixture(t)
	f.titled(t)
	f.submit(t, Input{Text: "add a spinner"})
	first := recv(t, f.ctx, f.work)
	require.Equal(t, core.CurrentWorkInput{Message: "add a spinner"}, first.in)
	// The turn does not wait for the line.
	recv(t, f.ctx, f.turns)
	waitIdle(t, f.c, f.ctx)
	f.settle(t, first, `"Adding a spinner"`)
	require.Equal(t, "Adding a spinner", f.line())

	f.submit(t, Input{Text: "yes, go", Origin: InputOriginTelegram})
	second := recv(t, f.ctx, f.work)
	require.Equal(t, core.CurrentWorkInput{Previous: "Adding a spinner", LastAnswer: "answer to add a spinner", Message: "yes, go"}, second.in)
	f.settle(t, second, "fail")
	require.Equal(t, "Adding a spinner", f.line())
	waitIdle(t, f.c, f.ctx)

	f.submit(t, Input{Text: "again"})
	f.settle(t, recv(t, f.ctx, f.work), "  ")
	require.Equal(t, "Adding a spinner", f.line())
	require.Equal(t, []string{"Adding a spinner"}, f.infoLines(t))
	waitIdle(t, f.c, f.ctx)
}

func TestCurrentWorkIgnoresLateAnswer(t *testing.T) {
	f := newWorkFixture(t)
	f.titled(t)
	f.submit(t, Input{Text: "one"})
	old := recv(t, f.ctx, f.work)
	var oldDone <-chan struct{}
	require.NoError(t, f.c.call(f.ctx, func() { oldDone = f.c.work.done }))
	waitIdle(t, f.c, f.ctx)
	f.submit(t, Input{Text: "two"})
	newer := recv(t, f.ctx, f.work)
	recv(t, f.ctx, old.ctx.Done())
	f.settle(t, newer, "Second")
	old.answer <- "First"
	recv(t, f.ctx, oldDone)
	require.Equal(t, "Second", f.line())
	require.Equal(t, []string{"Second"}, f.infoLines(t))
	waitIdle(t, f.c, f.ctx)
}

// Steered and queued messages each make one request when accepted, and none
// when they are delivered. Other input makes none.
func TestCurrentWorkOneRequestPerMessage(t *testing.T) {
	f := newWorkFixture(t)
	f.titled(t)
	require.NoError(t, f.c.call(f.ctx, func() { f.c.turn.busy = true }))
	for _, in := range []Input{{Text: "steer"}, {Text: "queue", Mode: SubmitModeQueue}} {
		f.submit(t, in)
		r := recv(t, f.ctx, f.work)
		require.Equal(t, in.Text, r.in.Message)
		f.settle(t, r, in.Text+" line")
	}
	for _, origin := range []InputOrigin{InputOriginScheduler, InputOriginGoal, InputOriginExtension, InputOriginResident} {
		f.submit(t, Input{Text: "auto", Origin: origin, HostEvent: origin == InputOriginResident, Mode: SubmitModeQueue})
	}
	f.submit(t, sessionInput())
	// Clients submit the prompts they generate as the user.
	f.submit(t, Input{Text: "generated", NoSkillPins: true, Mode: SubmitModeQueue})
	f.noRequest(t)
	require.NoError(t, f.c.call(f.ctx, func() {
		f.c.turn.busy = false
		f.c.drainQueued()
	}))
	waitIdle(t, f.c, f.ctx)
	f.noRequest(t)
}

// untitled drops the fixture's preset title.
func (f *workFixture) untitled(t *testing.T) {
	t.Helper()
	require.NoError(t, f.c.call(f.ctx, func() { f.c.settings.title = "" }))
}

// The first message makes the title request only, and its title is the line.
func TestCurrentWorkStartsAsTheTitle(t *testing.T) {
	f := newWorkFixture(t)
	f.untitled(t)
	f.submit(t, Input{Text: "first"})
	recv(t, f.ctx, f.titles) <- "Spinner"
	recv(t, f.ctx, f.turns)
	for {
		ev := recv(t, f.ctx, f.events)
		if data, ok := ev.Data.(InfoEvent); ok && data.Info.CurrentWork == "Spinner" {
			break
		}
	}
	f.noRequest(t)
	waitIdle(t, f.c, f.ctx)
}

// optOut makes the agent's client refuse side requests.
func (f *workFixture) optOut(t *testing.T) {
	t.Helper()
	supporter := providermocks.NewMockSidePredictionSupporter(t)
	supporter.EXPECT().SupportsSidePrediction().Return(false)
	require.NoError(t, f.c.call(f.ctx, func() {
		f.c.turn.agent.Client = struct {
			provider.Client
			provider.SidePredictionSupporter
		}{f.c.turn.agent.Client, supporter}
	}))
}

// A message that gets no line hides the earlier one only until it is taken
// back, and a request still running for an older message stays ignored.
func TestWithdrawnMessageWithoutSideRequestsRestoresTheLine(t *testing.T) {
	f := newWorkFixture(t)
	f.running(t)
	f.submit(t, Input{Text: "pending", Mode: SubmitModeQueue})
	pending := recv(t, f.ctx, f.work)
	var done <-chan struct{}
	require.NoError(t, f.c.call(f.ctx, func() { done = f.c.work.done }))
	f.optOut(t)
	f.submit(t, Input{Text: "silent", Mode: SubmitModeQueue})
	require.Empty(t, f.work)
	require.Empty(t, f.line())
	pending.answer <- "Late"
	recv(t, f.ctx, done)
	require.Empty(t, f.line())
	f.takeBack(t, "silent")
	require.Equal(t, "Running line", f.line())
}

// A client that opts out of side requests gets no line: an older one is
// cleared, while the first title and a plan step still show.
func TestCurrentWorkRespectsSideRequestOptOut(t *testing.T) {
	f := newWorkFixture(t)
	f.untitled(t)
	f.optOut(t)
	f.submit(t, Input{Text: "first"})
	recv(t, f.ctx, f.titles) <- "Spinner"
	for f.line() != "Spinner" {
		recv(t, f.ctx, f.events)
	}
	waitIdle(t, f.c, f.ctx)
	f.submit(t, Input{Text: "second"})
	f.noRequest(t)
	require.Empty(t, f.line())
	waitIdle(t, f.c, f.ctx)

	store := newMockSessionStoreLocal(t)
	store.EXPECT().CurrentPlan().Return([]core.PlanStep{{Step: "a step", Status: core.PlanInProgress}}).Maybe()
	store.EXPECT().CurrentGoal().Return(nil).Maybe()
	store.EXPECT().CurrentSessionPath().Return("").Maybe()
	require.NoError(t, f.c.call(f.ctx, func() {
		f.c.deps.SessionStore = store
		f.c.refreshCurrentWork()
		require.Equal(t, "a step", f.c.Info().CurrentWork)
		f.c.deps.SessionStore = nil
	}))
}

// Each way of taking back a waiting message drops the line written for it, and
// only for it: the earlier one comes back.
func TestWithdrawnMessageTakesItsLineBack(t *testing.T) {
	withdraw := map[string]func(t *testing.T, f *workFixture){
		"slide back": func(t *testing.T, f *workFixture) {
			_, err := f.c.SlideBackQueued(f.ctx)
			require.NoError(t, err)
		},
		"cancel": func(t *testing.T, f *workFixture) {
			snap, err := f.c.Snapshot(f.ctx)
			require.NoError(t, err)
			require.NoError(t, f.c.CancelQueued(f.ctx, snap.Queue[len(snap.Queue)-1].ID))
		},
		"clear": func(t *testing.T, f *workFixture) { require.NoError(t, f.c.ClearQueuedUser(f.ctx)) },
	}
	for name, remove := range withdraw {
		// CancelQueued only reaches the controller queue.
		modes := []SubmitMode{SubmitModeQueue, SubmitModeSteer}
		if name == "cancel" {
			modes = modes[:1]
		}
		for _, mode := range modes {
			for _, answered := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s %s answered=%v", name, mode, answered), func(t *testing.T) {
					f := newWorkFixture(t)
					f.running(t)
					f.submit(t, Input{Text: "taken back", Mode: mode})
					r := recv(t, f.ctx, f.work)
					var done <-chan struct{}
					require.NoError(t, f.c.call(f.ctx, func() { done = f.c.work.done }))
					if answered {
						f.settle(t, r, "Taken back line")
						require.Equal(t, "Taken back line", f.line())
					}
					remove(t, f)
					require.Equal(t, "Running line", f.line())
					if !answered {
						recv(t, f.ctx, r.ctx.Done())
						r.answer <- "Late"
						recv(t, f.ctx, done)
						require.Equal(t, "Running line", f.line())
					}
					if answered {
						require.Equal(t, []string{"Running line", "Taken back line", "Running line"}, f.infoLines(t), "every change is published")
					}
					require.NoError(t, f.c.call(f.ctx, func() {
						require.Equal(t, []workLine{{message: 1, text: "Running line"}}, f.c.work.lines)
						require.Empty(t, f.c.work.steered)
					}))
				})
			}
		}
	}
}

func TestWithdrawingAnOlderMessageKeepsTheNewerLine(t *testing.T) {
	f := newWorkFixture(t)
	f.titled(t)
	require.NoError(t, f.c.call(f.ctx, func() { f.c.turn.busy = true }))
	for _, text := range []string{"older", "newer"} {
		f.submit(t, Input{Text: text, Mode: SubmitModeQueue})
		f.settle(t, recv(t, f.ctx, f.work), text+" line")
	}
	snap, err := f.c.Snapshot(f.ctx)
	require.NoError(t, err)
	require.NoError(t, f.c.CancelQueued(f.ctx, snap.Queue[0].ID))
	require.Equal(t, "newer line", f.line())
}

// The title of a queued first message is its line until it is taken back.
func TestWithdrawnMessageKeepsUnrelatedTitleLine(t *testing.T) {
	f := newWorkFixture(t)
	f.untitled(t)
	f.submit(t, Input{Text: "first"})
	recv(t, f.ctx, f.titles) <- "Spinner"
	for f.line() != "Spinner" {
		recv(t, f.ctx, f.events)
	}
	waitIdle(t, f.c, f.ctx)
	require.NoError(t, f.c.call(f.ctx, func() { f.c.turn.busy = true }))
	f.submit(t, Input{Text: "second", Mode: SubmitModeQueue})
	f.settle(t, recv(t, f.ctx, f.work), "Second line")
	require.NoError(t, f.c.ClearQueuedUser(f.ctx))
	require.Equal(t, "Spinner", f.line())
}

// ask submits in and answers its request with line.
func (f *workFixture) ask(t *testing.T, in Input, line string) {
	t.Helper()
	f.submit(t, in)
	f.settle(t, recv(t, f.ctx, f.work), line)
}

// running gives the session a line for a message and keeps it busy.
func (f *workFixture) running(t *testing.T) {
	t.Helper()
	f.titled(t)
	f.ask(t, Input{Text: "running"}, "Running line")
	waitIdle(t, f.c, f.ctx)
	require.NoError(t, f.c.call(f.ctx, func() { f.c.turn.busy = true }))
}

// takeBack cancels the queued message with the given text.
func (f *workFixture) takeBack(t *testing.T, text string) {
	t.Helper()
	snap, err := f.c.Snapshot(f.ctx)
	require.NoError(t, err)
	i := slices.IndexFunc(snap.Queue, func(q QueuedInput) bool { return q.Input.Text == text })
	require.GreaterOrEqual(t, i, 0)
	require.NoError(t, f.c.CancelQueued(f.ctx, snap.Queue[i].ID))
}

func TestWithdrawnMessagesInAnyOrder(t *testing.T) {
	for name, tc := range map[string]struct {
		remove []string
		want   []string
	}{
		"newest first": {[]string{"c", "b", "a"}, []string{"b line", "a line", "Running line"}},
		"oldest first": {[]string{"a", "b", "c"}, []string{"c line", "c line", "Running line"}},
		"middle first": {[]string{"b", "c", "a"}, []string{"c line", "a line", "Running line"}},
		"together":     {nil, []string{"Running line"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newWorkFixture(t)
			f.running(t)
			for _, text := range []string{"a", "b", "c"} {
				f.ask(t, Input{Text: text, Mode: SubmitModeQueue}, text+" line")
			}
			if tc.remove == nil {
				require.NoError(t, f.c.ClearQueuedUser(f.ctx))
				require.Equal(t, tc.want[0], f.line())
			}
			for i, text := range tc.remove {
				f.takeBack(t, text)
				require.Equal(t, tc.want[i], f.line(), "after %s", text)
			}
			require.NoError(t, f.c.call(f.ctx, func() { require.Len(t, f.c.work.lines, 1) }))
		})
	}
}

// Delivered messages leave only the newest of their lines to return to.
func TestCurrentWorkForgetsDeliveredMessages(t *testing.T) {
	f := newWorkFixture(t)
	f.running(t)
	for _, text := range []string{"a", "b", "c"} {
		f.ask(t, Input{Text: text, Mode: SubmitModeSteer}, text+" line")
		require.NoError(t, f.c.call(f.ctx, func() { f.c.turn.agent.DrainQueuedMessages() }))
	}
	f.ask(t, Input{Text: "d", Mode: SubmitModeQueue}, "d line")
	require.NoError(t, f.c.call(f.ctx, func() {
		require.Equal(t, []workLine{{message: 4, text: "c line"}, {message: 5, text: "d line"}}, f.c.work.lines)
		require.Empty(t, f.c.work.steered)
	}))
}

// A line the plan moved past does not come back.
func TestWithdrawnMessageLeavesOutdatedLinesGone(t *testing.T) {
	f := newWorkFixture(t)
	f.running(t)
	require.NoError(t, f.c.call(f.ctx, func() {
		f.c.applyAgentEvent(core.EvPlanUpdate{Update: core.PlanUpdate{Plan: []core.PlanStep{{Step: "s", Status: core.PlanCompleted}}}})
	}))
	require.Empty(t, f.line())
	f.ask(t, Input{Text: "taken back", Mode: SubmitModeQueue}, "Taken back line")
	require.NoError(t, f.c.ClearQueuedUser(f.ctx))
	require.Empty(t, f.line())
}

// A turn that ends badly discards waiting messages, and their lines with them.
// The line of the running message stays, as without any waiting message.
func TestDiscardedMessagesTakeTheirLinesBack(t *testing.T) {
	for name, tc := range map[string]struct {
		err    error
		cancel bool
		want   string
	}{
		"cancelled":  {cancel: true, want: "Running line"},
		"failed":     {err: errors.New("boom"), want: "Running line"},
		"repetition": {err: core.ErrRepetitiveLoop, want: "steered line"},
	} {
		for _, answered := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s answered=%v", name, answered), func(t *testing.T) {
				f := newWorkFixture(t)
				f.running(t)
				f.ask(t, Input{Text: "queued", Mode: SubmitModeQueue}, "queued line")
				f.submit(t, Input{Text: "steered", Mode: SubmitModeSteer})
				r := recv(t, f.ctx, f.work)
				var done <-chan struct{}
				require.NoError(t, f.c.call(f.ctx, func() { done = f.c.work.done }))
				if answered {
					f.settle(t, r, "steered line")
				}
				require.NoError(t, f.c.call(f.ctx, func() {
					ctx, cancel := context.WithCancel(f.ctx)
					defer cancel()
					if tc.cancel {
						cancel()
					}
					f.c.finishTurn(ctx, tc.err)
				}))
				// Messages queued again keep their lines and their request.
				kept := tc.err == core.ErrRepetitiveLoop
				if !answered {
					if !kept {
						recv(t, f.ctx, r.ctx.Done())
					}
					r.answer <- "steered line"
					recv(t, f.ctx, done)
				}
				require.Equal(t, tc.want, f.line())
				require.NoError(t, f.c.call(f.ctx, func() {
					require.Empty(t, f.c.work.steered)
					if !kept {
						require.Equal(t, []workLine{{message: 1, text: "Running line"}}, f.c.work.lines)
					}
				}))
				waitIdle(t, f.c, f.ctx)
			})
		}
	}
}

// A title arriving after a newer line is still there to return to.
func TestWithdrawnMessageRestoresALateTitle(t *testing.T) {
	f := newWorkFixture(t)
	f.untitled(t)
	f.submit(t, Input{Text: "first"})
	title := recv(t, f.ctx, f.titles)
	waitIdle(t, f.c, f.ctx)
	require.NoError(t, f.c.call(f.ctx, func() { f.c.turn.busy = true }))
	f.ask(t, Input{Text: "second", Mode: SubmitModeQueue}, "Second line")
	title <- "Spinner"
	for {
		if _, ok := recv(t, f.ctx, f.events).Data.(TitleEvent); ok {
			break
		}
	}
	require.NoError(t, f.c.call(f.ctx, func() {}))
	require.Equal(t, "Second line", f.line())
	require.NoError(t, f.c.ClearQueuedUser(f.ctx))
	require.Equal(t, "Spinner", f.line())
}

// A titled session whose agent cannot be built tries once per message.
func TestCurrentWorkBuildsAFailingAgentOnce(t *testing.T) {
	c, ctx, _ := integratedController(t)
	builder := newMockAgentBuilderLocal(t)
	builder.EXPECT().BuildAgent().Return(nil, "", "", errors.New("no credentials")).Once()
	require.NoError(t, c.call(ctx, func() { c.deps.AgentBuilder = builder }))
	require.EqualError(t, c.Submit(ctx, Input{Text: "go"}), "no credentials")
}

// A first message that has to wait makes its title request when it runs. Its
// title does not replace the line of a message accepted meanwhile.
func TestCurrentWorkQueuedFirstMessage(t *testing.T) {
	for name, newer := range map[string]bool{"alone": false, "newer message": true} {
		t.Run(name, func(t *testing.T) {
			f := newWorkFixture(t)
			f.untitled(t)
			require.NoError(t, f.c.call(f.ctx, func() { f.c.turn.busy = true }))
			f.submit(t, Input{Text: "first", Mode: SubmitModeQueue})
			f.noRequest(t)
			want := "Spinner"
			if newer {
				want = "Newer line"
				f.submit(t, Input{Text: "second"})
				f.settle(t, recv(t, f.ctx, f.work), want)
			}
			require.NoError(t, f.c.call(f.ctx, func() {
				f.c.turn.busy = false
				f.c.drainQueued()
			}))
			recv(t, f.ctx, f.titles) <- "Spinner"
			for {
				if _, ok := recv(t, f.ctx, f.events).Data.(TitleEvent); ok {
					break
				}
			}
			waitIdle(t, f.c, f.ctx)
			require.Equal(t, want, f.line())
			f.noRequest(t)
		})
	}
}

func TestCurrentWorkTitleNeverReplacesNewerLine(t *testing.T) {
	f := newWorkFixture(t)
	f.untitled(t)
	f.submit(t, Input{Text: "first"})
	title := recv(t, f.ctx, f.titles)
	recv(t, f.ctx, f.turns)
	waitIdle(t, f.c, f.ctx)
	f.submit(t, Input{Text: "second"})
	f.settle(t, recv(t, f.ctx, f.work), "Newer line")
	title <- "Spinner"
	for {
		if _, ok := recv(t, f.ctx, f.events).Data.(TitleEvent); ok {
			break
		}
	}
	require.NoError(t, f.c.call(f.ctx, func() {}))
	require.Equal(t, "Newer line", f.line())
	waitIdle(t, f.c, f.ctx)
}

func TestCurrentWorkHeadlessMakesNoRequest(t *testing.T) {
	f := newWorkFixture(t)
	f.titled(t)
	require.NoError(t, f.c.call(f.ctx, func() { f.c.deps.Headless = true }))
	f.submit(t, Input{Text: "go"})
	waitIdle(t, f.c, f.ctx)
	f.noRequest(t)
}

func TestCurrentWorkFollowsThePlan(t *testing.T) {
	f := newWorkFixture(t)
	f.titled(t)
	var plan []core.PlanStep
	store := newMockSessionStoreLocal(t)
	store.EXPECT().CurrentPlan().RunAndReturn(func() []core.PlanStep { return plan }).Maybe()
	store.EXPECT().CurrentGoal().Return(&core.SessionGoal{Objective: "ship it", Status: core.GoalActive}).Maybe()
	store.EXPECT().CurrentSessionPath().Return("").Maybe()
	store.EXPECT().FlushSession().Return().Maybe()
	require.NoError(t, f.c.call(f.ctx, func() { f.c.deps.SessionStore = store }))
	update := func(steps ...core.PlanStep) {
		t.Helper()
		require.NoError(t, f.c.call(f.ctx, func() {
			plan = steps
			f.c.applyAgentEvent(core.EvPlanUpdate{Update: core.PlanUpdate{Plan: steps}})
		}))
	}
	step := func(text string, status core.PlanStepStatus) core.PlanStep {
		return core.PlanStep{Step: text, Status: status}
	}
	ask := func(text, answer string) {
		t.Helper()
		f.submit(t, Input{Text: text})
		r := recv(t, f.ctx, f.work)
		require.Equal(t, "ship it", r.in.Goal)
		f.settle(t, r, answer)
		waitIdle(t, f.c, f.ctx)
	}

	ask("go", "Model line")
	// A plan change that works on no step keeps the line.
	update(step("a", core.PlanPending))
	require.Equal(t, "Model line", f.line())
	update(step("a", core.PlanInProgress))
	require.Equal(t, "a", f.line())
	f.submit(t, Input{Text: "while planned"})
	f.noRequest(t)
	waitIdle(t, f.c, f.ctx)
	// The line written before the step never comes back.
	update(step("a", core.PlanCompleted))
	require.Empty(t, f.line())

	// Clearing the plan without working on it keeps the line.
	ask("more", "Second line")
	update()
	require.Equal(t, "Second line", f.line())
	// A step completed without having been in progress was worked on too.
	update(step("c", core.PlanCompleted))
	require.Empty(t, f.line())

	// A request still running when a step starts is outdated.
	f.submit(t, Input{Text: "and then"})
	pending := recv(t, f.ctx, f.work)
	waitIdle(t, f.c, f.ctx)
	var done <-chan struct{}
	require.NoError(t, f.c.call(f.ctx, func() { done = f.c.work.done }))
	update(step("c", core.PlanCompleted), step("d", core.PlanInProgress))
	recv(t, f.ctx, pending.ctx.Done())
	pending.answer <- "Late"
	recv(t, f.ctx, done)
	require.Equal(t, "d", f.line())
	update(step("c", core.PlanCompleted), step("d", core.PlanCompleted))
	require.Empty(t, f.line())
	require.Equal(t, []string{"Model line", "a", "", "Second line", "", "d", ""}, f.infoLines(t))
}

func TestChangeCWDDropsCurrentWork(t *testing.T) {
	f := newWorkFixture(t)
	f.titled(t)
	f.submit(t, Input{Text: "one"})
	f.settle(t, recv(t, f.ctx, f.work), "Old line")
	waitIdle(t, f.c, f.ctx)
	f.submit(t, Input{Text: "two"})
	pending := recv(t, f.ctx, f.work)
	var done <-chan struct{}
	require.NoError(t, f.c.call(f.ctx, func() { done = f.c.work.done }))
	waitIdle(t, f.c, f.ctx)

	store := newMockSessionStoreLocal(t)
	store.EXPECT().ChangeCWD("/other").Return(nil).Once()
	store.EXPECT().CurrentSessionPath().Return("").Maybe()
	store.EXPECT().CurrentGoal().Return(nil).Maybe()
	store.EXPECT().CurrentPlan().Return(nil).Maybe()
	store.EXPECT().CurrentGoalHistory().Return(nil).Maybe()
	builder := newMockAgentBuilderLocal(t)
	builder.EXPECT().BuildAgent().Return(core.NewAgent(providermocks.NewMockClient(t), "m", "", nil), "p", "m", nil).Once()
	require.NoError(t, f.c.call(f.ctx, func() {
		f.c.deps.SessionStore, f.c.deps.AgentBuilder = store, builder
	}))
	require.NoError(t, f.c.ChangeCWD(f.ctx, "/other"))
	require.Empty(t, f.line())
	recv(t, f.ctx, pending.ctx.Done())
	pending.answer <- "Late"
	recv(t, f.ctx, done)
	require.Empty(t, f.line())
	require.NoError(t, f.c.call(f.ctx, func() { f.c.deps.SessionStore = nil }))
}
