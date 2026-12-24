package session_test

import (
	"context"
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

// retainHarness starts a controller over an agent the test can inspect.
func retainHarness(t *testing.T, deps session.Deps) (*pinHarness, *core.Agent) {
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
	agent := core.NewAgent(client, "m", "", nil)
	builder := sessionmocks.NewMockAgentBuilder(t)
	builder.EXPECT().BuildAgent().Return(agent, "test", "m", nil).Once()
	deps.AgentBuilder = builder
	deps.CWD = "/proj"
	deps.InitialTitle = "retain"
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	c := session.NewController(ctx, deps)
	t.Cleanup(func() { cancel(); <-c.Done() })
	return &pinHarness{c: c, ctx: ctx, streams: streams}, agent
}

func retainedNames(agent *core.Agent) []string {
	var names []string
	for _, s := range agent.RetainedSkills() {
		names = append(names, s.Name)
	}
	return names
}

func TestPinnedSkillsAreRetained(t *testing.T) {
	h, agent := retainHarness(t, session.Deps{PreloadSkillPins: true, FreshConversation: true, SkillStore: pinStore(t, 2)})
	h.run(t, session.Input{Text: "hello", Origin: session.InputOriginUser})
	got := agent.RetainedSkills()
	require.Len(t, got, 1)
	require.Equal(t, "go", got[0].Name)
	require.False(t, got[0].Used.IsZero())
}

func TestSkillCommandInvocationIsRetained(t *testing.T) {
	h, agent := retainHarness(t, session.Deps{FreshConversation: true})
	prompt := skills.InvocationPrompt(&skills.Skill{Name: "tdd", Body: "red first"}, "add a test")
	h.run(t, session.Input{Text: prompt, Origin: session.InputOriginUser})
	require.Equal(t, []string{"tdd"}, retainedNames(agent))
}

func TestSkillCommandWithArmedPinsRetainsBoth(t *testing.T) {
	h, agent := retainHarness(t, session.Deps{PreloadSkillPins: true, FreshConversation: true, SkillStore: pinStore(t, 2)})
	prompt := skills.InvocationPrompt(&skills.Skill{Name: "tdd", Body: "red first"}, "add a test")
	h.run(t, session.Input{Text: prompt, Origin: session.InputOriginUser})
	require.ElementsMatch(t, []string{"tdd", "go"}, retainedNames(agent))
}

func TestSteeredSkillCommandIsRetained(t *testing.T) {
	h, agent := retainHarness(t, session.Deps{FreshConversation: true})
	require.NoError(t, h.c.Submit(h.ctx, session.Input{Text: "start", Origin: session.InputOriginUser}))
	first := h.next(t)
	prompt := skills.InvocationPrompt(&skills.Skill{Name: "tdd", Body: "red first"}, "")
	require.NoError(t, h.c.Submit(h.ctx, session.Input{Text: prompt, Mode: session.SubmitModeAuto, Origin: session.InputOriginUser}))
	require.Empty(t, retainedNames(agent), "a pending draft is not retained")
	first.finish()
	h.next(t).finish()
	h.waitIdle(t)
	require.Equal(t, []string{"tdd"}, retainedNames(agent))
}

func TestRecalledSkillCommandIsNotRetained(t *testing.T) {
	h, agent := retainHarness(t, session.Deps{FreshConversation: true})
	require.NoError(t, h.c.Submit(h.ctx, session.Input{Text: "start", Origin: session.InputOriginUser}))
	first := h.next(t)
	prompt := skills.InvocationPrompt(&skills.Skill{Name: "tdd", Body: "red first"}, "")
	require.NoError(t, h.c.Submit(h.ctx, session.Input{Text: prompt, Mode: session.SubmitModeAuto, Origin: session.InputOriginUser}))
	_, err := h.c.SlideBackQueued(h.ctx)
	require.NoError(t, err)
	first.finish()
	h.waitIdle(t)
	require.Empty(t, retainedNames(agent))
}

func TestQueuedBatchRetainsEverySkillCommand(t *testing.T) {
	h, agent := retainHarness(t, session.Deps{FreshConversation: true})
	var saves [][]core.RetainedSkill
	agent.OnSkillsRetained = func(s []core.RetainedSkill) { saves = append(saves, s) }
	require.NoError(t, h.c.Submit(h.ctx, session.Input{Text: "start", Origin: session.InputOriginUser}))
	first := h.next(t)
	generated := skills.InvocationPrompt(&skills.Skill{Name: "generated", Body: "body"}, "")
	require.NoError(t, h.c.Submit(h.ctx, session.Input{Text: generated, Mode: session.SubmitModeQueue, Origin: session.InputOriginUser, NoSkillPins: true}))
	for _, name := range []string{"one", "two", "one"} {
		prompt := skills.InvocationPrompt(&skills.Skill{Name: name, Body: "body"}, "")
		require.NoError(t, h.c.Submit(h.ctx, session.Input{Text: prompt, Mode: session.SubmitModeQueue, Origin: session.InputOriginUser}))
	}
	first.finish()
	h.next(t).finish()
	h.waitIdle(t)
	require.ElementsMatch(t, []string{"one", "two"}, retainedNames(agent))
	require.Len(t, saves, 2, "one save per distinct invocation")
}

func TestGeneratedPromptDoesNotRetainSkill(t *testing.T) {
	h, agent := retainHarness(t, session.Deps{FreshConversation: true})
	prompt := skills.InvocationPrompt(&skills.Skill{Name: "tdd", Body: "red first"}, "")
	h.run(t, session.Input{Text: prompt, Origin: session.InputOriginUser, NoSkillPins: true})
	require.Empty(t, retainedNames(agent))
}
