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
	store.EXPECT().SkillSnapshot().Return([]*skills.Skill{pinnedGo}).Times(loads)
	return store
}

// newPinHarness starts a controller with a real agent whose provider streams
// are handed to the test. InitialTitle keeps title generation off the provider.
func newPinHarness(t *testing.T, deps session.Deps) *pinHarness {
	t.Helper()
	streams := make(chan pinStream, 4)
	client := providermocks.NewMockClient(t)
	client.EXPECT().Name().Return("test").Maybe()
	client.EXPECT().Stream(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req provider.Request) (<-chan provider.Event, error) {
		s := pinStream{req: req, ch: make(chan provider.Event, 1)}
		streams <- s
		return s.ch, nil
	}).Maybe()
	builder := sessionmocks.NewMockAgentBuilder(t)
	builder.EXPECT().BuildAgent().Return(core.NewAgent(client, "m", "", nil), "test", "m", nil).Once()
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

func (h *pinHarness) waitIdle(t *testing.T) {
	t.Helper()
	require.Eventually(t, func() bool { return h.c.Info().Run == session.RunStateIdle }, 5*time.Second, time.Millisecond)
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
	h := newPinHarness(t, session.Deps{PreloadSkillPins: true, SkillStore: pinStore(t, 2)})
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
	h := newPinHarness(t, session.Deps{PreloadSkillPins: true, SkillStore: pinStore(t, 2)})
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
			h := newPinHarness(t, session.Deps{PreloadSkillPins: true, Headless: tc.headless, SkillStore: pinStore(t, 1)})
			require.Equal(t, "report", h.run(t, tc.in))
			require.Equal(t, pendingGo, h.c.Info().SkillPins)
		})
	}
}

func TestSkillPinsInteractiveTelegramConsumes(t *testing.T) {
	h := newPinHarness(t, session.Deps{PreloadSkillPins: true, SkillStore: pinStore(t, 2)})
	got := h.run(t, session.Input{Text: "hi", Origin: session.InputOriginTelegram})
	require.Equal(t, skills.PreloadPrompt([]*skills.Skill{pinnedGo}, "hi"), got)
	require.Nil(t, h.c.Info().SkillPins)
}

func TestSkillPinsLoadFailureLeavesTextRaw(t *testing.T) {
	store := sessionmocks.NewMockSkillStore(t)
	store.EXPECT().LoadSkillPins("/proj").Return(skills.Pins{}, errors.New("bad pins")).Twice()
	h := newPinHarness(t, session.Deps{PreloadSkillPins: true, SkillStore: store})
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

// FirstPromptTransform keeps the headless preload; the new path never doubles it.
func TestSkillPinsDeferToFirstPromptTransform(t *testing.T) {
	h := newPinHarness(t, session.Deps{
		PreloadSkillPins:     true,
		SkillStore:           sessionmocks.NewMockSkillStore(t),
		FirstPromptTransform: func(text string) string { return "X:" + text },
	})
	require.Nil(t, h.c.Info().SkillPins)
	require.Equal(t, "X:hi", h.run(t, session.Input{Text: "hi", Origin: session.InputOriginUser}))
	require.Equal(t, "again", h.run(t, session.Input{Text: "again", Origin: session.InputOriginUser}))
}
