package session

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/bnema/zut/packages/agent/subagents"
	"github.com/bnema/zut/packages/agent/tools"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/provider/providermocks"
	"github.com/bnema/zut/packages/tui"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// cwdFixture is a session with resident observers, a directory-changing store
// and a model that records its requests. Everything goes through ChangeCWD.
type cwdFixture struct {
	t        *testing.T
	c        *Controller
	ctx      context.Context
	accepted func(subagents.ResidentChildSpec, string, string)
	complete func(subagents.ResidentCompletion) bool
	events   <-chan Event
	requests chan provider.Request
	store    *mockSessionStoreLocal
	// script answers the next model requests; the default reply ends a turn.
	script chan func() (<-chan provider.Event, error)

	mu       sync.Mutex
	revision uint64
	running  map[string]bool
	goal     *core.SessionGoal
}

// newCWDFixture must be called inside a synctest bubble.
func newCWDFixture(t *testing.T) *cwdFixture {
	t.Helper()
	f := &cwdFixture{t: t, requests: make(chan provider.Request, 16), running: map[string]bool{},
		script: make(chan func() (<-chan provider.Event, error), 4)}

	host := newMockResidentHostLocal(t)
	host.EXPECT().SetAcceptedObserver(mock.Anything).Run(func(o func(subagents.ResidentChildSpec, string, string)) { f.accepted = o })
	host.EXPECT().SetCompletionObserver(mock.Anything).Run(func(o func(subagents.ResidentCompletion) bool) { f.complete = o })
	host.EXPECT().SetUpdateObserver(mock.Anything)
	host.EXPECT().SetWriteObserver(mock.Anything)
	host.EXPECT().Revision().RunAndReturn(func() uint64 {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.revision
	}).Maybe()
	host.EXPECT().Snapshot().RunAndReturn(func() []subagents.ResidentSnapshot {
		f.mu.Lock()
		defer f.mu.Unlock()
		var out []subagents.ResidentSnapshot
		for id, running := range f.running {
			state := subagents.ResidentIdle
			if running {
				state = subagents.ResidentRunning
			}
			out = append(out, subagents.ResidentSnapshot{ID: id, State: state})
		}
		return out
	}).Maybe()

	store := newMockSessionStoreLocal(t)
	f.store = store
	store.EXPECT().CurrentSessionPath().Return("").Maybe()
	store.EXPECT().CurrentPlan().Return(nil).Maybe()
	store.EXPECT().InitialPlanSnapshots().Return(nil).Maybe()
	store.EXPECT().CurrentGoalHistory().Return(nil).Maybe()
	store.EXPECT().FlushSession().Return().Maybe()
	store.EXPECT().CurrentGoal().RunAndReturn(func() *core.SessionGoal { return cloneGoal(f.goal) }).Maybe()
	persist := func(g *core.SessionGoal) error { f.goal = cloneGoal(g); return nil }
	store.EXPECT().PersistGoal(mock.Anything).RunAndReturn(persist).Maybe()
	store.EXPECT().PersistGoalRuntime(mock.Anything).RunAndReturn(persist).Maybe()

	client := providermocks.NewMockClient(t)
	client.EXPECT().Name().Return("test").Maybe()
	client.EXPECT().Stream(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req provider.Request) (<-chan provider.Event, error) {
		f.requests <- req
		select {
		case next := <-f.script:
			return next()
		default:
			return reply("ok"), nil
		}
	}).Maybe()
	builder := newMockAgentBuilderLocal(t)
	builder.EXPECT().BuildAgent().RunAndReturn(func() (*core.Agent, string, string, error) {
		return core.NewAgent(client, "test", "", nil), "p", "m", nil
	}).Maybe()

	ctx, cancel := context.WithCancel(context.Background())
	f.ctx = ctx
	f.c = NewController(ctx, Deps{ResidentManager: host, SessionStore: store, AgentBuilder: builder, CWD: t.TempDir(), Headless: true})
	t.Cleanup(func() { cancel(); <-f.c.Done() })
	events, err := f.c.Subscribe(ctx, 0)
	require.NoError(t, err)
	f.events = events
	return f
}

func (f *cwdFixture) setRunning(id string, running bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.running[id] = running
	f.revision++
}

func (f *cwdFixture) accept(id, turn, task string) {
	f.setRunning(id, true)
	f.accepted(subagents.ResidentChildSpec{ID: id}, turn, task)
}

// finish reports a turn and returns whether the host accepted its full report.
func (f *cwdFixture) finish(id, turn, task string, err error) bool {
	f.setRunning(id, false)
	return f.complete(subagents.ResidentCompletion{ChildID: id, TurnID: turn, Task: task, Summary: reportMarker + " " + turn, Err: err})
}

// change runs ChangeCWD. during, when set, runs inside the store's directory
// change, while the actor is busy with it.
func (f *cwdFixture) change(dir string, during func(), failure error) {
	f.t.Helper()
	f.store.EXPECT().ChangeCWD(mock.Anything).RunAndReturn(func(string) error {
		if during != nil {
			during()
		}
		if failure == nil {
			// The new session has no goal.
			f.goal = nil
		}
		return failure
	}).Once()
	require.ErrorIs(f.t, f.c.ChangeCWD(f.ctx, dir), failure)
}

// observed is what a client and the model saw since the previous call.
type observed struct {
	notes   []Note
	reports []string // queue chips and prompts carrying a report
	prompts []string // newest prompt of each model request
}

func (f *cwdFixture) observe() observed {
	f.t.Helper()
	synctest.Wait()
	var o observed
	for {
		select {
		case ev := <-f.events:
			switch data := ev.Data.(type) {
			case NoteEvent:
				o.notes = append(o.notes, data.Note)
			case QueueEvent:
				for _, q := range data.Queue {
					o.reports = append(o.reports, q.Input.Text)
				}
			}
		case req := <-f.requests:
			o.prompts = append(o.prompts, lastUserText(req))
			if reportCount(req) > 0 {
				o.reports = append(o.reports, lastUserText(req))
			}
		default:
			return o
		}
	}
}

// requireNothingWaits checks that no report is kept anywhere and the session
// settled.
func (f *cwdFixture) requireNothingWaits(run RunState) {
	f.t.Helper()
	snap, err := f.c.Snapshot(f.ctx)
	require.NoError(f.t, err)
	require.Empty(f.t, snap.Queue)
	require.Equal(f.t, run, snap.Info.Run)
	require.NoError(f.t, f.c.call(f.ctx, func() {
		require.Empty(f.t, f.c.turn.held)
		if ag := f.c.turn.agent; ag != nil {
			require.Zero(f.t, ag.QueuedMessageCount())
		}
	}))
}

// Neither a report waiting in the inbox nor one arriving later follows the
// session into its new directory; the user gets one note about it.
func TestChangeCWDLateReportsBecomeNotes(t *testing.T) {
	const agent, task = "0123456789abcdef", "audit the parser\nsecond line"
	note := func(level, status string) Note {
		return Note{Level: level, Text: "sub-agent 01234567 from the previous directory " + status + ": audit the parser"}
	}
	for _, tc := range []struct {
		name string
		err  error
		want Note
		// when the turn is accepted and completes relative to the change
		acceptDuring, finishDuring bool
	}{
		{name: "in the inbox", finishDuring: true, want: note("info", "completed")},
		{name: "finishes after", want: note("info", "completed")},
		{name: "failed", err: errors.New("boom"), want: note("warn", "failed")},
		{name: "interrupted", err: context.Canceled, want: note("warn", "interrupted")},
		{name: "accepted during", acceptDuring: true, want: note("info", "completed")},
		{name: "accepted and finished during", acceptDuring: true, finishDuring: true, want: note("info", "completed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newCWDFixture(t)
				if !tc.acceptDuring {
					f.accept(agent, "turn", task)
					synctest.Wait()
				}
				during := func() {
					if tc.acceptDuring {
						f.accept(agent, "turn", task)
					}
					if tc.finishDuring {
						// The change has not happened yet, and no turn that
						// could wait for this report runs during it.
						require.True(t, f.finish(agent, "turn", task, tc.err))
					}
				}
				f.change("other", during, nil)
				if !tc.finishDuring {
					before := f.observe()
					require.Empty(t, before.notes)
					// The old sub-agent still runs and is shown as such.
					f.requireNothingWaits(RunStateRunning)
					require.Equal(t, string(subagents.ResidentRunning), f.c.Info().Residents[0].State)
					require.False(t, f.finish(agent, "turn", task, tc.err), "a dropped report is not accepted")
				}
				got := f.observe()
				require.Equal(t, []Note{tc.want}, got.notes)
				require.Empty(t, got.prompts, "no turn starts")
				require.Empty(t, got.reports)
				f.requireNothingWaits(RunStateIdle)
			})
		})
	}
}

// A queued follow-up that never ran is not a success either.
func TestChangeCWDDroppedFollowUpWarns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newCWDFixture(t)
		f.accept("child", "turn", "task")
		f.change("other", nil, nil)
		f.setRunning("child", false)
		require.False(t, f.complete(subagents.ResidentCompletion{ChildID: "child", TurnID: "turn", Task: "task", NotStarted: true}))
		require.Equal(t, []Note{{Level: "warn", Text: "sub-agent child from the previous directory dropped: task"}}, f.observe().notes)
	})
}

func TestChangeCWDNoteIsBoundedAndSanitized(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newCWDFixture(t)
		task := "\x1b[31mred\ttask\r " + strings.Repeat("界", 200) + "\nsecond line"
		f.accept("child", "turn", task)
		f.change("other", nil, nil)
		f.finish("child", "turn", task, nil)
		got := f.observe()
		require.Len(t, got.notes, 1)
		preview, ok := strings.CutPrefix(got.notes[0].Text, "sub-agent child from the previous directory completed: ")
		require.True(t, ok, got.notes[0].Text)
		require.LessOrEqual(t, len([]rune(preview)), 120)
		// Clients strip whole escape sequences, so none may be cut apart here.
		require.True(t, strings.HasPrefix(tui.SanitizePlainText(preview), "red task 界"), preview)
		require.NotContains(t, preview, "second")
		require.NotContains(t, preview, reportMarker)
	})
}

// A turn accepted in the new conversation reports there, even for a sub-agent
// started before the change, and no old turn shows up in its report.
func TestChangeCWDNewTurnsReportNormally(t *testing.T) {
	for name, resumed := range map[string]string{"resumed sub-agent": "old", "new sub-agent": "new"} {
		for _, oldFirst := range []bool{true, false} {
			t.Run(name+map[bool]string{true: " old ends first", false: " old still running"}[oldFirst], func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					f := newCWDFixture(t)
					f.accept("old", "before", "old work")
					f.accept("other-old", "before", "other old work")
					synctest.Wait()
					f.change("other", nil, nil)
					if oldFirst {
						f.finish("old", "before", "old work", nil)
					}
					f.accept(resumed, "after", "new work")
					synctest.Wait()
					f.finish(resumed, "after", "new work", nil)
					got := f.observe()
					require.Len(t, got.prompts, 1)
					require.Contains(t, got.prompts[0], reportMarker+" after")
					require.NotContains(t, got.prompts[0], reportMarker+" before")
					require.NotContains(t, got.prompts[0], "Still running")
					require.NotContains(t, got.prompts[0], "other-old")
					require.Contains(t, got.prompts[0], summaryWording)
					require.NotContains(t, got.prompts[0], evidenceWording)
				})
			})
		}
	}
}

func TestFailedChangeCWDKeepsReports(t *testing.T) {
	for _, during := range []bool{false, true} {
		t.Run(map[bool]string{false: "finishes after", true: "in the inbox"}[during], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newCWDFixture(t)
				f.accept("child", "turn", "task")
				synctest.Wait()
				var report func()
				if during {
					report = func() { f.finish("child", "turn", "task", nil) }
				}
				f.change("missing", report, errors.New("no such directory"))
				if !during {
					f.finish("child", "turn", "task", nil)
				}
				got := f.observe()
				require.Empty(t, got.notes)
				require.Len(t, got.prompts, 1)
				require.Contains(t, got.prompts[0], reportMarker+" turn")
				f.requireNothingWaits(RunStateIdle)
			})
		})
	}
}

// Every change starts a new conversation, also one back to the first directory.
func TestChangeCWDTwice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newCWDFixture(t)
		first := f.c.Info().CWD
		f.accept("one", "t1", "first")
		synctest.Wait()
		f.change("other", nil, nil)
		f.accept("two", "t2", "second")
		synctest.Wait()
		f.change(first, nil, nil)
		f.finish("one", "t1", "first", nil)
		f.finish("two", "t2", "second", nil)
		got := f.observe()
		require.Len(t, got.notes, 2)
		require.True(t, slices.ContainsFunc(got.notes, func(n Note) bool { return strings.HasSuffix(n.Text, ": first") }))
		require.True(t, slices.ContainsFunc(got.notes, func(n Note) bool { return strings.HasSuffix(n.Text, ": second") }))
		require.Empty(t, got.prompts)
		require.Empty(t, got.reports)
		f.requireNothingWaits(RunStateIdle)
		f.accept("three", "t3", "third")
		f.finish("three", "t3", "third", nil)
		got = f.observe()
		require.Empty(t, got.notes)
		require.Len(t, got.prompts, 1)
		require.Contains(t, got.prompts[0], reportMarker+" t3")
	})
}

const newGoal = "ship the new thing"

// goalSetup changes the directory with a sub-agent still running and returns
// the fixture of the new conversation.
func goalSetup(t *testing.T) *cwdFixture {
	f := newCWDFixture(t)
	f.accept("child", "turn", "task")
	synctest.Wait()
	f.change("other", nil, nil)
	return f
}

func (f *cwdFixture) setGoal(op string) {
	f.t.Helper()
	require.NoError(f.t, f.c.SetGoal(f.ctx, GoalCommand{Op: op, Objective: newGoal}))
}

func goalPrompts(prompts []string) int {
	n := 0
	for _, p := range prompts {
		if strings.HasPrefix(p, newGoal) {
			n++
		}
	}
	return n
}

func (f *cwdFixture) submit() {
	f.t.Helper()
	require.NoError(f.t, f.c.Submit(f.ctx, Input{Text: "hello"}))
	synctest.Wait()
}

func (f *cwdFixture) shell(during func(ctx context.Context)) ShellResult {
	f.t.Helper()
	runner := newMockShellRunnerLocal(f.t)
	runner.EXPECT().RunShell(mock.Anything, "true", mock.Anything).RunAndReturn(func(ctx context.Context, _ string, _ func(string)) (core.ToolResult, error) {
		during(ctx)
		return core.ToolResult{}, ctx.Err()
	}).Once()
	require.NoError(f.t, f.c.call(f.ctx, func() { f.c.deps.ShellRunner = runner }))
	result, err := f.c.RunShell(f.ctx, "true")
	require.NoError(f.t, err)
	synctest.Wait()
	return result
}

// compact runs a manual compaction and calls during while it summarizes.
func (f *cwdFixture) compact(during func()) {
	f.t.Helper()
	require.NoError(f.t, f.c.call(f.ctx, func() {
		ag := f.c.turnSeam.currentAgent()
		for range 6 {
			ag.AppendUserContext("original", nil)
		}
		// A preset title keeps title generation off the model.
		f.c.settings.title = "t"
	}))
	release := make(chan struct{})
	f.script <- func() (<-chan provider.Event, error) {
		<-release
		return reply("summary"), nil
	}
	require.NoError(f.t, f.c.Compact(f.ctx))
	synctest.Wait()
	during()
	synctest.Wait()
	close(release)
	synctest.Wait()
}

func (f *cwdFixture) declineCompactionRescue(during func()) {
	f.t.Helper()
	require.NoError(f.t, f.c.call(f.ctx, func() {
		ag := f.c.turnSeam.currentAgent()
		ag.MaxRetries = 0
		for range 6 {
			ag.AppendUserContext("original", nil)
		}
		f.c.settings.title = "t"
		f.c.attach = AttachStateAttached
	}))
	f.script <- func() (<-chan provider.Event, error) { return nil, errors.New("http 503 service unavailable") }
	require.NoError(f.t, f.c.Compact(f.ctx))
	synctest.Wait()
	during()
	synctest.Wait()
	snap, err := f.c.Snapshot(f.ctx)
	require.NoError(f.t, err)
	require.Len(f.t, snap.Pending, 1)
	require.NoError(f.t, f.c.AnswerQuestion(f.ctx, snap.Pending[0].ID, nil))
	synctest.Wait()
}

// An explicit resume waits for the old sub-agent again, held report or not.
func TestChangeCWDGoalResumeAfterCancelledCompaction(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := goalSetup(t)
		f.setGoal("set")
		f.compact(func() {
			f.accept("new", "t2", "new work")
			synctest.Wait()
			require.True(t, f.finish("new", "t2", "new work", nil))
			synctest.Wait()
			require.NoError(t, f.c.Abort(f.ctx))
		})
		f.observe()
		f.setGoal("resume")
		require.Empty(t, f.observe().prompts, "the goal still waits")
		require.False(t, f.finish("child", "turn", "task", nil))
		got := f.observe()
		require.NotEmpty(t, got.prompts)
		require.Equal(t, core.GoalStalled, f.goal.Status)
	})
}

// The new conversation's goal waits for the old sub-agent. Its end starts no
// report turn, so the goal must start once the session is free, exactly once.
func TestChangeCWDOldSubagentEndContinuesGoal(t *testing.T) {
	finish := func(f *cwdFixture) {
		require.False(f.t, f.finish("child", "turn", "task", nil))
		synctest.Wait()
	}
	for _, tc := range []struct {
		name string
		run  func(f *cwdFixture)
	}{
		{name: "idle", run: func(f *cwdFixture) {
			f.setGoal("set")
			finish(f)
		}},
		{name: "during a shell command", run: func(f *cwdFixture) {
			f.setGoal("set")
			f.shell(func(context.Context) { finish(f) })
		}},
		{name: "during a manual compaction", run: func(f *cwdFixture) {
			f.setGoal("set")
			f.compact(func() { finish(f) })
		}},
		{name: "goal set after a failed turn", run: func(f *cwdFixture) {
			f.script <- func() (<-chan provider.Event, error) { return nil, errors.New("boom") }
			f.submit()
			f.setGoal("set")
			finish(f)
		}},
		{name: "after a cancelled shell command", run: func(f *cwdFixture) {
			f.setGoal("set")
			require.True(f.t, f.shell(func(ctx context.Context) {
				require.NoError(f.t, f.c.Abort(f.ctx))
				<-ctx.Done()
			}).Cancelled)
			finish(f)
		}},
		{name: "after a cancelled compaction", run: func(f *cwdFixture) {
			f.setGoal("set")
			f.compact(func() { require.NoError(f.t, f.c.Abort(f.ctx)) })
			finish(f)
		}},
		{name: "after a truncated turn", run: func(f *cwdFixture) {
			f.setGoal("set")
			f.script <- func() (<-chan provider.Event, error) {
				return replyStream(provider.StopLength, provider.TextBlock{Text: "cut"}), nil
			}
			f.submit()
			finish(f)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := goalSetup(t)
				tc.run(f)
				got := f.observe()
				// Two replies without tools stall the goal; a double start
				// would add a third prompt.
				require.Equal(t, 2, goalPrompts(got.prompts), got.prompts)
				require.Equal(t, core.GoalStalled, f.goal.Status)
				require.Empty(t, got.reports)
			})
		})
	}
}

func TestChangeCWDOldSubagentEndLeavesStoppedGoal(t *testing.T) {
	for _, tc := range []struct {
		name string
		stop func(f *cwdFixture)
	}{
		{name: "paused", stop: func(f *cwdFixture) { f.setGoal("pause") }},
		{name: "completed", stop: func(f *cwdFixture) { f.setGoal("complete") }},
		{name: "cleared", stop: func(f *cwdFixture) { f.setGoal("clear") }},
		{name: "interrupted", stop: func(f *cwdFixture) { require.NoError(f.t, f.c.Abort(f.ctx)) }},
		{name: "failed turn", stop: func(f *cwdFixture) {
			f.script <- func() (<-chan provider.Event, error) { return nil, errors.New("boom") }
			f.submit()
		}},
		{name: "aborted turn", stop: func(f *cwdFixture) {
			release := make(chan struct{})
			f.script <- func() (<-chan provider.Event, error) {
				<-release
				return nil, context.Canceled
			}
			f.submit()
			require.NoError(f.t, f.c.Abort(f.ctx))
			close(release)
		}},
		{name: "shell command cancelled after the sub-agent ended", stop: func(f *cwdFixture) {
			require.True(f.t, f.shell(func(ctx context.Context) {
				require.False(f.t, f.finish("child", "turn", "task", nil))
				synctest.Wait()
				require.NoError(f.t, f.c.Abort(f.ctx))
				<-ctx.Done()
			}).Cancelled)
		}},
		{name: "compaction cancelled after the sub-agent ended", stop: func(f *cwdFixture) {
			f.compact(func() {
				require.False(f.t, f.finish("child", "turn", "task", nil))
				synctest.Wait()
				require.NoError(f.t, f.c.Abort(f.ctx))
			})
		}},
		{name: "compaction rescue declined after the sub-agent ended", stop: func(f *cwdFixture) {
			f.declineCompactionRescue(func() {
				require.False(f.t, f.finish("child", "turn", "task", nil))
			})
		}},
		// The new sub-agent's report is held. The goal, still waiting for the
		// old one, would take it to the model with no user input.
		{name: "compaction cancelled with a held report", stop: func(f *cwdFixture) {
			f.compact(func() {
				f.accept("new", "t2", "new work")
				synctest.Wait()
				require.True(f.t, f.finish("new", "t2", "new work", nil))
				synctest.Wait()
				require.NoError(f.t, f.c.Abort(f.ctx))
			})
		}},
		{name: "compaction rescue declined with a held report", stop: func(f *cwdFixture) {
			f.declineCompactionRescue(func() {
				f.accept("new", "t2", "new work")
				synctest.Wait()
				require.True(f.t, f.finish("new", "t2", "new work", nil))
			})
		}},
		{name: "new directory", stop: func(f *cwdFixture) { f.change("again", nil, nil) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := goalSetup(t)
				f.setGoal("set")
				tc.stop(f)
				before := f.observe()
				require.Zero(t, goalPrompts(before.prompts), before.prompts)
				if f.running["child"] {
					require.False(t, f.finish("child", "turn", "task", nil))
				}
				after := f.observe()
				require.Empty(t, after.prompts, "nothing starts without user input")
			})
		})
	}
}

// A model in the new conversation can wait on a follow-up steered into a turn
// the old one started. The host drops that report, so the tool returns it.
func TestChangeCWDWaitedSteerReturnsResultInline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		steered := make(chan struct{})
		var journal *subagents.ResidentJournal
		runtime := newMockResidentRuntime(t)
		runtime.EXPECT().Run(mock.Anything, "audit").RunAndReturn(func(ctx context.Context, _ string) error {
			select {
			case <-steered:
			case <-ctx.Done():
				return ctx.Err()
			}
			return journal.RecordAgentEvent(core.EvAssistantMessage{Message: provider.Message{Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: reportMarker}}}})
		}).Once()
		runtime.EXPECT().Steer("also check this").RunAndReturn(func(string) bool { close(steered); return true }).Once()
		runtime.EXPECT().PendingSteers().Return(0).Maybe()
		runtime.EXPECT().DrainSteers().Return([]string{"never read"}).Once()
		manager := subagents.NewResidentManager(t.TempDir(), func(_ subagents.ResidentChildSpec, j *subagents.ResidentJournal) (subagents.ResidentRuntime, error) {
			journal = j
			return runtime, nil
		})
		defer func() { require.NoError(t, manager.Close(context.Background())) }()

		store := newMockSessionStoreLocal(t)
		store.EXPECT().InitialPlanSnapshots().Return(nil).Maybe()
		store.EXPECT().CurrentSessionPath().Return("").Maybe()
		store.EXPECT().CurrentPlan().Return(nil).Maybe()
		store.EXPECT().CurrentGoal().Return(nil).Maybe()
		store.EXPECT().CurrentGoalHistory().Return(nil).Maybe()
		store.EXPECT().ChangeCWD(mock.Anything).Return(nil).Once()
		builder := newMockAgentBuilderLocal(t)
		builder.EXPECT().BuildAgent().Return(core.NewAgent(providermocks.NewMockClient(t), "test", "", nil), "p", "m", nil).Maybe()
		ctx, cancel := context.WithCancel(context.Background())
		c := NewController(ctx, Deps{ResidentManager: manager, SessionStore: store, AgentBuilder: builder, CWD: t.TempDir(), Headless: true})
		defer func() { cancel(); <-c.Done() }()

		spec := subagents.ResidentChildSpec{ParentSessionID: "parent", ID: "child", InitialTurnID: "initial", SessionID: "session", Provider: "openai", Model: "test"}
		_, err := manager.Spawn(ctx, spec, "audit")
		require.NoError(t, err)
		synctest.Wait()
		require.NoError(t, c.ChangeCWD(ctx, "other"))

		tool := &tools.SubagentResumeTool{ResidentManager: manager, Enabled: func() bool { return true }, SessionScope: func() []string { return []string{"parent"} }}
		result, err := tool.Execute(ctx, []byte(`{"agent_id":"child","prompt":"also check this","wait":5}`), nil)
		require.NoError(t, err)
		require.False(t, result.IsError, result.Content)
		text, ok := result.Content[0].(provider.TextBlock)
		require.True(t, ok)
		require.Contains(t, text.Text, reportMarker)
		require.Contains(t, text.Text, "never read")
		require.NotContains(t, text.Text, "host_update")
		synctest.Wait()
		snap, err := c.Snapshot(ctx)
		require.NoError(t, err)
		require.Empty(t, snap.Queue)
		require.Equal(t, RunStateIdle, snap.Info.Run)
	})
}
