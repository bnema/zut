package session_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/agent/session/sessionmocks"
	"github.com/bnema/zut/packages/agent/skills"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/provider/providermocks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// pinStream is one provider request held open until finish is called.
type pinStream struct {
	req provider.Request
	ch  chan provider.Event
}

func (s pinStream) finish() {
	s.ch <- provider.EventDone{Stop: provider.StopEnd, Message: provider.Message{Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: "ok"}}}}
	close(s.ch)
}

// userText is the text of the last user message sent to the provider,
// without the request-time annotation block core adds.
func (s pinStream) userText(t *testing.T) string {
	t.Helper()
	for i := len(s.req.Messages) - 1; i >= 0; i-- {
		m := s.req.Messages[i]
		if m.Role != provider.RoleUser {
			continue
		}
		var b strings.Builder
		for _, block := range m.Content {
			if tb, ok := block.(provider.TextBlock); ok && !strings.HasPrefix(tb.Text, "[message time: ") {
				b.WriteString(tb.Text)
			}
		}
		return b.String()
	}
	t.Fatal("no user message in request")
	return ""
}

type pinHarness struct {
	c       *session.Controller
	ctx     context.Context
	streams chan pinStream
}

var pinnedGo = &skills.Skill{Name: "go", Description: "Go rules", Body: "Write idiomatic Go."}

// pinStore pins "go" for the project; loads counts expected LoadSkillPins calls.
func pinStore(t *testing.T, loads int) *sessionmocks.MockSkillStore {
	store := sessionmocks.NewMockSkillStore(t)
	store.EXPECT().LoadSkillPins("/proj").Return(skills.Pins{Project: []string{"go"}}, nil).Times(loads)
	store.EXPECT().SkillSnapshot("/proj").Return([]*skills.Skill{pinnedGo}).Times(loads)
	return store
}

// newPinHarness starts a controller with a real agent whose provider streams
// are handed to the test. InitialTitle keeps title generation off the provider.
func newPinHarness(t *testing.T, deps session.Deps) *pinHarness {
	t.Helper()
	streams := make(chan pinStream, 4)
	client := providermocks.NewMockClient(t)
	failCurrentWorkExternal(client)
	client.EXPECT().Name().Return("test").Maybe()
	client.EXPECT().Stream(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req provider.Request) (<-chan provider.Event, error) {
		s := pinStream{req: req, ch: make(chan provider.Event, 1)}
		streams <- s
		return s.ch, nil
	}).Maybe()
	builder := sessionmocks.NewMockAgentBuilder(t)
	builder.EXPECT().BuildAgent().Return(core.NewAgent(client, "m", "", nil), "test", "m", nil).Once()
	if deps.SessionStore != nil {
		builder.EXPECT().BuildAgent().Return(core.NewAgent(client, "m", "", nil), "test", "m", nil).Once()
	}
	deps.AgentBuilder = builder
	deps.CWD = "/proj"
	deps.InitialTitle = "pinned"
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	c := session.NewController(ctx, deps)
	t.Cleanup(func() { cancel(); <-c.Done() })
	return &pinHarness{c: c, ctx: ctx, streams: streams}
}

func (h *pinHarness) next(t *testing.T) pinStream {
	t.Helper()
	select {
	case s := <-h.streams:
		return s
	case <-h.ctx.Done():
		t.Fatal(h.ctx.Err())
		return pinStream{}
	}
}

// waitIdle returns once the session reports idle. The snapshot's sequence
// anchors the subscription, so an idle EvInfo published after it is not missed.
func (h *pinHarness) waitIdle(t *testing.T) {
	t.Helper()
	snap, err := h.c.Snapshot(h.ctx)
	require.NoError(t, err)
	if snap.Info.Run == session.RunStateIdle {
		return
	}
	ctx, cancel := context.WithCancel(h.ctx)
	defer cancel()
	events, err := h.c.Subscribe(ctx, snap.Seq)
	require.NoError(t, err)
	for {
		select {
		case ev, ok := <-events:
			if !ok {
				t.Fatal("subscription closed before the session became idle")
			}
			if ev.Kind == session.EvInfo && ev.Data.(session.InfoEvent).Info.Run == session.RunStateIdle {
				return
			}
		case <-ctx.Done():
			t.Fatal("session did not become idle")
		}
	}
}

// run submits in, finishes its turn and returns the text the provider saw.
func (h *pinHarness) run(t *testing.T, in session.Input) string {
	t.Helper()
	require.NoError(t, h.c.Submit(h.ctx, in))
	s := h.next(t)
	s.finish()
	h.waitIdle(t)
	return s.userText(t)
}

var pendingGo = &session.SkillPinsInfo{Pending: []session.PinnedSkill{{Name: "go", Project: true}}}

// Regression: generated prompts (/study) must not consume pins; the first
// genuine user prompt gets them exactly once.
func TestSkillPinsConsumedByFirstGenuinePrompt(t *testing.T) {
	h := newPinHarness(t, session.Deps{PreloadSkillPins: true, FreshConversation: true, SkillStore: pinStore(t, 2)})
	require.Equal(t, pendingGo, h.c.Info().SkillPins)

	require.Equal(t, "study this", h.run(t, session.Input{Text: "study this", Origin: session.InputOriginUser, NoSkillPins: true}))
	require.Equal(t, pendingGo, h.c.Info().SkillPins)

	require.NoError(t, h.c.Submit(h.ctx, session.Input{Text: "hello", Origin: session.InputOriginUser}))
	require.Nil(t, h.c.Info().SkillPins, "turn start clears the pending notice")
	s := h.next(t)
	require.Equal(t, skills.PreloadPrompt([]*skills.Skill{pinnedGo}, "hello"), s.userText(t))
	s.finish()
	h.waitIdle(t)

	require.Equal(t, "third", h.run(t, session.Input{Text: "third", Origin: session.InputOriginUser}))
	require.Nil(t, h.c.Info().SkillPins)
}

// While pins are armed, a busy human submit is queued raw (not steered), so
// recall and clearing return or drop the raw draft and pins stay armed.
func TestSkillPinsQueuedInputStaysRaw(t *testing.T) {
	h := newPinHarness(t, session.Deps{PreloadSkillPins: true, FreshConversation: true, SkillStore: pinStore(t, 6)})
	require.NoError(t, h.c.Submit(h.ctx, session.Input{Text: "generated", Origin: session.InputOriginUser, NoSkillPins: true}))
	first := h.next(t)

	draft := session.Input{Text: "draft", Mode: session.SubmitModeAuto, Origin: session.InputOriginUser}
	require.NoError(t, h.c.Submit(h.ctx, draft))
	snap, err := h.c.Snapshot(h.ctx)
	require.NoError(t, err)
	require.Len(t, snap.Queue, 1)
	require.NotEmpty(t, snap.Queue[0].ID, "queued in the controller, not steered into the agent")
	in, err := h.c.SlideBackQueued(h.ctx)
	require.NoError(t, err)
	require.Equal(t, "draft", in.Text)
	require.Equal(t, pendingGo, h.c.Info().SkillPins)

	require.NoError(t, h.c.Submit(h.ctx, draft))
	require.NoError(t, h.c.ClearQueuedUser(h.ctx))
	snap, err = h.c.Snapshot(h.ctx)
	require.NoError(t, err)
	require.Empty(t, snap.Queue)
	require.Equal(t, pendingGo, h.c.Info().SkillPins)

	// Two stacked drafts run as one turn that consumes the pins once.
	require.NoError(t, h.c.Submit(h.ctx, session.Input{Text: "a", Mode: session.SubmitModeAuto, Origin: session.InputOriginUser}))
	require.NoError(t, h.c.Submit(h.ctx, session.Input{Text: "b", Mode: session.SubmitModeAuto, Origin: session.InputOriginUser}))
	first.finish()
	second := h.next(t)
	require.Equal(t, skills.PreloadPrompt([]*skills.Skill{pinnedGo}, "a\n\nb"), second.userText(t))
	require.Nil(t, h.c.Info().SkillPins)

	// Once consumed, busy human input steers again.
	require.NoError(t, h.c.Submit(h.ctx, draft))
	snap, err = h.c.Snapshot(h.ctx)
	require.NoError(t, err)
	require.Len(t, snap.Queue, 1)
	require.Empty(t, snap.Queue[0].ID, "steered into the agent")
	second.finish()
	h.next(t).finish()
	h.waitIdle(t)
}

func TestSkillPinsIneligibleInputKeepsPinsArmed(t *testing.T) {
	for _, tc := range []struct {
		name     string
		headless bool
		in       session.Input
	}{
		{"host event", false, session.Input{Text: "report", Origin: "extension", HostEvent: true}},
		{"user opt-out", false, session.Input{Text: "report", Origin: session.InputOriginUser, NoSkillPins: true}},
		{"scheduler", false, session.Input{Text: "report", Origin: "scheduler"}},
		{"headless telegram", true, session.Input{Text: "report", Origin: session.InputOriginTelegram}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newPinHarness(t, session.Deps{PreloadSkillPins: true, FreshConversation: true, Headless: tc.headless, SkillStore: pinStore(t, 1)})
			require.Equal(t, "report", h.run(t, tc.in))
			require.Equal(t, pendingGo, h.c.Info().SkillPins)
		})
	}
}

func TestSkillPinsInteractiveTelegramConsumes(t *testing.T) {
	h := newPinHarness(t, session.Deps{PreloadSkillPins: true, FreshConversation: true, SkillStore: pinStore(t, 2)})
	got := h.run(t, session.Input{Text: "hi", Origin: session.InputOriginTelegram})
	require.Equal(t, skills.PreloadPrompt([]*skills.Skill{pinnedGo}, "hi"), got)
	require.Nil(t, h.c.Info().SkillPins)
}

func TestSkillPinsLoadFailureLeavesTextRaw(t *testing.T) {
	store := sessionmocks.NewMockSkillStore(t)
	store.EXPECT().LoadSkillPins("/proj").Return(skills.Pins{}, errors.New("bad pins")).Twice()
	h := newPinHarness(t, session.Deps{PreloadSkillPins: true, FreshConversation: true, SkillStore: store})
	require.Equal(t, &session.SkillPinsInfo{Warnings: []string{"load pinned skills: bad pins"}}, h.c.Info().SkillPins)
	snap, err := h.c.Snapshot(h.ctx)
	require.NoError(t, err)
	events, err := h.c.Subscribe(h.ctx, snap.Seq)
	require.NoError(t, err)
	require.Equal(t, "hi", h.run(t, session.Input{Text: "hi", Origin: session.InputOriginUser}))
	require.Nil(t, h.c.Info().SkillPins)
	for {
		select {
		case ev := <-events:
			if ev.Kind == session.EvNote {
				require.Equal(t, session.Note{Level: "warn", Text: "pinned skills not loaded: bad pins"}, ev.Data.(session.NoteEvent).Note)
				return
			}
		case <-h.ctx.Done():
			t.Fatal("no warning note")
		}
	}
}

func TestSkillPinsDisabledNeverArms(t *testing.T) {
	// No expectations: any SkillStore call fails the mock.
	h := newPinHarness(t, session.Deps{SkillStore: sessionmocks.NewMockSkillStore(t)})
	require.Nil(t, h.c.Info().SkillPins)
	require.Equal(t, "hi", h.run(t, session.Input{Text: "hi", Origin: session.InputOriginUser}))
	require.Nil(t, h.c.Info().SkillPins)
}

func pinSessionStore(t *testing.T, cwd string) *sessionmocks.MockSessionStore {
	store := sessionmocks.NewMockSessionStore(t)
	store.EXPECT().CurrentSessionPath().Return("").Maybe()
	store.EXPECT().InitialPlanSnapshots().Return(nil).Maybe()
	store.EXPECT().CurrentGoal().Return(nil).Maybe()
	store.EXPECT().CurrentPlan().Return(nil).Maybe()
	store.EXPECT().CurrentGoalHistory().Return(nil).Maybe()
	store.EXPECT().FlushSession().Maybe()
	// The fresh transcript after /cd gets its own generated title.
	store.EXPECT().PersistTitle(mock.Anything).Return(nil).Maybe()
	store.EXPECT().ChangeCWD(cwd).Return(nil).Once()
	return store
}

// /cd prepares the new directory's pins again in interactive sessions only.
func TestSkillPinsChangeCWDRearms(t *testing.T) {
	t.Run("interactive", func(t *testing.T) {
		pins := sessionmocks.NewMockSkillStore(t)
		pins.EXPECT().LoadSkillPins("/proj").Return(skills.Pins{Project: []string{"go"}}, nil).Twice()
		pins.EXPECT().LoadSkillPins("/proj/sub").Return(skills.Pins{Global: []string{"go"}}, nil).Twice()
		pins.EXPECT().SkillSnapshot("/proj").Return([]*skills.Skill{pinnedGo}).Twice()
		pins.EXPECT().SkillSnapshot("/proj/sub").Return([]*skills.Skill{pinnedGo}).Twice()
		h := newPinHarness(t, session.Deps{PreloadSkillPins: true, FreshConversation: true, SkillStore: pins, SessionStore: pinSessionStore(t, "/proj/sub")})
		h.run(t, session.Input{Text: "first", Origin: session.InputOriginUser})
		require.Nil(t, h.c.Info().SkillPins)

		snap, err := h.c.Snapshot(h.ctx)
		require.NoError(t, err)
		events, err := h.c.Subscribe(h.ctx, snap.Seq)
		require.NoError(t, err)
		require.NoError(t, h.c.ChangeCWD(h.ctx, "sub"))
		// /cd clears the title; set one so title generation stays off the provider.
		require.NoError(t, h.c.SetTitle(h.ctx, "pinned"))
		want := &session.SkillPinsInfo{Pending: []session.PinnedSkill{{Name: "go", Global: true}}}
		require.Equal(t, want, h.c.Info().SkillPins)
		requireInfoPins(t, h.ctx, events, want)

		require.Equal(t, skills.PreloadPrompt([]*skills.Skill{pinnedGo}, "next"), h.run(t, session.Input{Text: "next", Origin: session.InputOriginUser}))
	})
	t.Run("headless", func(t *testing.T) {
		h := newPinHarness(t, session.Deps{PreloadSkillPins: true, FreshConversation: true, Headless: true, SkillStore: pinStore(t, 2), SessionStore: pinSessionStore(t, "/proj/sub")})
		h.run(t, session.Input{Text: "first", Origin: session.InputOriginUser})
		require.NoError(t, h.c.ChangeCWD(h.ctx, "sub"))
		require.Nil(t, h.c.Info().SkillPins)
		require.Equal(t, "next", h.run(t, session.Input{Text: "next", Origin: session.InputOriginUser}))
	})
}

// requireInfoPins waits for an EvInfo carrying want.
func requireInfoPins(t *testing.T, ctx context.Context, events <-chan session.Event, want *session.SkillPinsInfo) {
	t.Helper()
	for {
		select {
		case ev, ok := <-events:
			if !ok {
				t.Fatal("subscription closed before an EvInfo with the expected pins")
			}
			if ev.Kind == session.EvInfo && assert.ObjectsAreEqual(want, ev.Data.(session.InfoEvent).Info.SkillPins) {
				return
			}
		case <-ctx.Done():
			t.Fatal("no EvInfo with the expected pins")
		}
	}
}

// p/g toggles work while a turn runs and refresh the pending view.
func TestSkillPinsToggleWhileBusyRefreshesInfo(t *testing.T) {
	pins := sessionmocks.NewMockSkillStore(t)
	pins.EXPECT().LoadSkillPins("/proj").Return(skills.Pins{Project: []string{"go"}}, nil).Once()
	pins.EXPECT().ToggleSkillPin("/proj", "go", true).Return(nil).Once()
	pins.EXPECT().LoadSkillPins("/proj").Return(skills.Pins{Project: []string{"go"}, Global: []string{"go"}}, nil).Twice()
	pins.EXPECT().SkillSnapshot("/proj").Return([]*skills.Skill{pinnedGo}).Times(3)
	pins.EXPECT().ToggleSkillPin("/proj", "bad", false).Return(errors.New("save failed")).Once()
	h := newPinHarness(t, session.Deps{PreloadSkillPins: true, FreshConversation: true, SkillStore: pins})
	require.NoError(t, h.c.Submit(h.ctx, session.Input{Text: "generated", Origin: session.InputOriginUser, NoSkillPins: true}))
	running := h.next(t)

	snap, err := h.c.Snapshot(h.ctx)
	require.NoError(t, err)
	events, err := h.c.Subscribe(h.ctx, snap.Seq)
	require.NoError(t, err)
	require.NoError(t, h.c.ToggleSkillPin(h.ctx, "go", true))
	want := &session.SkillPinsInfo{Pending: []session.PinnedSkill{{Name: "go", Project: true, Global: true}}}
	require.Equal(t, want, h.c.Info().SkillPins)
	requireInfoPins(t, h.ctx, events, want)
	require.EqualError(t, h.c.ToggleSkillPin(h.ctx, "bad", false), "save failed")
	require.Equal(t, want, h.c.Info().SkillPins)

	running.finish()
	h.waitIdle(t)
	require.Equal(t, skills.PreloadPrompt([]*skills.Skill{pinnedGo}, "hi"), h.run(t, session.Input{Text: "hi", Origin: session.InputOriginUser}))
	// Disarmed: toggling only edits preferences, with no reload.
	pins.EXPECT().ToggleSkillPin("/proj", "go", false).Return(nil).Once()
	require.NoError(t, h.c.ToggleSkillPin(h.ctx, "go", false))
	require.Nil(t, h.c.Info().SkillPins)
}

// A deferred action sent back to the agent is a generated prompt.
func TestSkillPinsDeferredApprovalDoesNotConsume(t *testing.T) {
	deferred := sessionmocks.NewMockDeferredStore(t)
	deferred.EXPECT().List().Return([]session.DeferredAction{{ID: "retry", Tool: "bash", Summary: "ls"}}).Once()
	deferred.EXPECT().Remove("retry").Return(nil).Once()
	h := newPinHarness(t, session.Deps{PreloadSkillPins: true, FreshConversation: true, SkillStore: pinStore(t, 1), DeferredStore: deferred})
	require.NoError(t, h.c.ResolveDeferred(h.ctx, "retry", "send_to_agent"))
	s := h.next(t)
	s.finish()
	h.waitIdle(t)
	require.NotContains(t, s.userText(t), "Pinned skills")
	require.Contains(t, s.userText(t), "approves it: bash")
	require.Equal(t, pendingGo, h.c.Info().SkillPins)
}

// Armed with nothing to preload (no pins configured), busy human input still
// steers: the hold only applies when pinned skills are pending.
func TestSkillPinsNothingPendingKeepsSteering(t *testing.T) {
	pins := sessionmocks.NewMockSkillStore(t)
	pins.EXPECT().LoadSkillPins("/proj").Return(skills.Pins{}, nil).Twice()
	h := newPinHarness(t, session.Deps{PreloadSkillPins: true, FreshConversation: true, SkillStore: pins})
	require.Nil(t, h.c.Info().SkillPins)
	// A generated prompt keeps the (empty) preload armed during the turn.
	require.NoError(t, h.c.Submit(h.ctx, session.Input{Text: "first", Origin: session.InputOriginUser, NoSkillPins: true}))
	first := h.next(t)
	require.NoError(t, h.c.Submit(h.ctx, session.Input{Text: "draft", Mode: session.SubmitModeAuto, Origin: session.InputOriginUser}))
	snap, err := h.c.Snapshot(h.ctx)
	require.NoError(t, err)
	require.Len(t, snap.Queue, 1)
	require.Empty(t, snap.Queue[0].ID, "steered into the agent")
	first.finish()
	h.next(t).finish()
	h.waitIdle(t)
}

func TestSkillPinsAddedAfterArmingHoldBusySteer(t *testing.T) {
	pins := sessionmocks.NewMockSkillStore(t)
	pins.EXPECT().LoadSkillPins("/proj").Return(skills.Pins{}, nil).Once()
	pins.EXPECT().LoadSkillPins("/proj").Return(skills.Pins{Project: []string{"go"}}, nil).Twice()
	pins.EXPECT().SkillSnapshot("/proj").Return([]*skills.Skill{pinnedGo}).Twice()
	h := newPinHarness(t, session.Deps{PreloadSkillPins: true, FreshConversation: true, SkillStore: pins})
	require.NoError(t, h.c.Submit(h.ctx, session.Input{Text: "generated", NoSkillPins: true}))
	first := h.next(t)
	require.NoError(t, h.c.Submit(h.ctx, session.Input{Text: "draft"}))
	snap, err := h.c.Snapshot(h.ctx)
	require.NoError(t, err)
	require.Len(t, snap.Queue, 1)
	require.NotEmpty(t, snap.Queue[0].ID)
	first.finish()
	second := h.next(t)
	require.Equal(t, skills.PreloadPrompt([]*skills.Skill{pinnedGo}, "draft"), second.userText(t))
	second.finish()
	h.waitIdle(t)
}

func TestSkillPinsWhitespaceKeepsPinsArmed(t *testing.T) {
	h := newPinHarness(t, session.Deps{PreloadSkillPins: true, FreshConversation: true, SkillStore: pinStore(t, 2)})
	require.Equal(t, " \t", h.run(t, session.Input{Text: " \t"}))
	require.Equal(t, pendingGo, h.c.Info().SkillPins)
	const raw = "hello\n---\n\nUser request:\nworld"
	require.Equal(t, skills.PreloadPrompt([]*skills.Skill{pinnedGo}, raw), h.run(t, session.Input{Text: raw}))
	snap, err := h.c.Snapshot(h.ctx)
	require.NoError(t, err)
	require.Len(t, snap.Messages, 4)
	require.NotContains(t, snap.Messages[0].Meta, session.SkillPinsRawMetaKey)
	require.Equal(t, raw, snap.Messages[2].Meta[session.SkillPinsRawMetaKey])
}

// SkillList is read-only: it lists visible skills (no built-ins) with the
// cwd's pins, also while a turn runs, and reports pin load errors as warnings.
func TestSkillListWhileBusy(t *testing.T) {
	builtin := &skills.Skill{Name: "internal", Builtin: true}
	nested := &skills.Skill{Name: "lint", Aliases: []string{"team/lint"}, Description: "Lint.", Body: "Run it.", Path: "/proj/.zut/skills/team/lint/SKILL.md", Source: "project", DisableModelInvocation: true}
	store := pinStore(t, 1)
	store.EXPECT().SkillSnapshot("/proj").Return([]*skills.Skill{pinnedGo, builtin, nested}).Twice()
	store.EXPECT().LoadSkillPins("/proj").Return(skills.Pins{Global: []string{"lint"}}, nil).Once()
	store.EXPECT().LoadSkillPins("/proj").Return(skills.Pins{}, errors.New("bad pins")).Once()
	h := newPinHarness(t, session.Deps{PreloadSkillPins: true, FreshConversation: true, SkillStore: store})
	require.NoError(t, h.c.Submit(h.ctx, session.Input{Text: "generated", Origin: session.InputOriginUser, NoSkillPins: true}))
	running := h.next(t)

	list, err := h.c.SkillList(h.ctx)
	require.NoError(t, err)
	require.Equal(t, session.SkillList{
		CWD: "/proj",
		Skills: []session.SkillEntry{
			{Name: "go", Description: "Go rules", Body: "Write idiomatic Go."},
			{Name: "lint", Aliases: []string{"team/lint"}, Description: "Lint.", Body: "Run it.", Path: "/proj/.zut/skills/team/lint/SKILL.md", Source: "project", DisableModelInvocation: true},
		},
		Pins: skills.Pins{Global: []string{"lint"}},
	}, list)

	list, err = h.c.SkillList(h.ctx)
	require.NoError(t, err)
	require.Len(t, list.Skills, 2)
	require.Equal(t, []string{"load pinned skills: bad pins"}, list.Warnings)
	require.Empty(t, list.Pins)
	running.finish()
	h.waitIdle(t)
}

func TestSkillListKeepsCapturedWorkspaceAcrossChangeCWD(t *testing.T) {
	store := sessionmocks.NewMockSkillStore(t)
	started, release := make(chan struct{}), make(chan struct{})
	store.EXPECT().SkillSnapshot("/proj").RunAndReturn(func(string) []*skills.Skill {
		close(started)
		<-release
		return []*skills.Skill{pinnedGo}
	}).Once()
	store.EXPECT().LoadSkillPins("/proj").Return(skills.Pins{Project: []string{"go"}}, nil).Once()
	h := newPinHarness(t, session.Deps{SkillStore: store, SessionStore: pinSessionStore(t, "/proj/sub")})
	_, err := h.c.Snapshot(h.ctx)
	require.NoError(t, err)
	type result struct {
		list session.SkillList
		err  error
	}
	done := make(chan result, 1)
	go func() { list, err := h.c.SkillList(h.ctx); done <- result{list, err} }()
	select {
	case <-started:
	case <-h.ctx.Done():
		t.Fatal(h.ctx.Err())
	}
	err = h.c.ChangeCWD(h.ctx, "sub")
	close(release)
	require.NoError(t, err)
	select {
	case got := <-done:
		require.NoError(t, got.err)
		require.Equal(t, "/proj", got.list.CWD)
		require.Equal(t, []string{"go"}, got.list.Pins.Project)
		require.Len(t, got.list.Skills, 1)
		require.Equal(t, "go", got.list.Skills[0].Name)
	case <-h.ctx.Done():
		t.Fatal(h.ctx.Err())
	}
}

func TestSkillListWithoutStore(t *testing.T) {
	h := newPinHarness(t, session.Deps{})
	_, err := h.c.SkillList(h.ctx)
	require.EqualError(t, err, "skill store unavailable")
	// The harness expects one agent build; one turn satisfies it.
	require.NoError(t, h.c.Submit(h.ctx, session.Input{Text: "x", Origin: session.InputOriginUser}))
	h.next(t).finish()
	h.waitIdle(t)
}
