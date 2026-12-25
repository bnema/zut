package session_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/agent/session/sessionmocks"
	"github.com/bnema/zut/packages/agent/skills"
	"github.com/bnema/zut/packages/agent/tools"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/provider/providermocks"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// rescueReply is a finished reply; a non-nil err makes it offer a rescue.
func rescueReply(used int, err error) <-chan provider.Event {
	ch := make(chan provider.Event, 2)
	ch <- provider.EventUsage{Usage: provider.Usage{InputTokens: used}}
	done := provider.EventDone{Stop: provider.StopEnd, Message: provider.Message{Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: "ok"}}}}
	if err != nil {
		done = provider.EventDone{Stop: provider.StopError, Err: err}
	}
	ch <- done
	close(ch)
	return ch
}

// A retry held by a stopped compaction outlives its transcript when the user
// changes directory: it must then send its prompt again.
func TestHeldRescueRetrySurvivesChangeCWD(t *testing.T) {
	for name, tc := range map[string]struct {
		mode session.SubmitMode
		pins bool
	}{
		"steering":              {},
		"queued":                {mode: session.SubmitModeQueue},
		"steering, pins armed":  {pins: true},
		"queued with new, pins": {mode: session.SubmitModeQueue, pins: true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				unauthorized := errors.New("http 401")
				var requests []provider.Request
				client := providermocks.NewMockClient(t)
				failCurrentWorkExternal(client)
				client.EXPECT().Name().Return("test").Maybe()
				client.EXPECT().Stream(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req provider.Request) (<-chan provider.Event, error) {
					requests = append(requests, req)
					switch len(requests) {
					case 2: // The turn fails on a nearly full context.
						return rescueReply(90, unauthorized), nil
					case 3: // So does the compaction ahead of its retry.
						return rescueReply(0, unauthorized), nil
					}
					return rescueReply(1, nil), nil
				})
				agent := func() *core.Agent {
					ag := core.NewAgent(client, "m", "", nil)
					ag.ContextWindow = 100
					return ag
				}
				builder := sessionmocks.NewMockAgentBuilder(t)
				builder.EXPECT().BuildAgent().RunAndReturn(func() (*core.Agent, string, string, error) { return agent(), "test", "m", nil }).Twice()
				builder.EXPECT().BuildAgentForRescue("test", "new").Return(agent(), "test", "new", nil).Once()
				store := pinSessionStore(t, "/other")
				store.EXPECT().PersistModel("test", "new").Once()
				deps := session.Deps{AgentBuilder: builder, SessionStore: store, CWD: "/proj", InitialTitle: "t"}
				if tc.pins {
					pins := sessionmocks.NewMockSkillStore(t)
					pins.EXPECT().LoadSkillPins("/other").Return(skills.Pins{Global: []string{"go"}}, nil).Maybe()
					pins.EXPECT().SkillSnapshot("/other").Return([]*skills.Skill{pinnedGo}).Maybe()
					deps.PreloadSkillPins, deps.SkillStore = true, pins
				}
				ctx, cancel := context.WithCancel(context.Background())
				c := session.NewController(ctx, deps)
				defer func() { cancel(); <-c.Done() }()
				c.SetAttach(ctx, session.AttachStateAttached, "")
				submit := func(text string, mode session.SubmitMode) {
					t.Helper()
					require.NoError(t, c.Submit(ctx, session.Input{Text: text, Mode: mode, Origin: session.InputOriginUser}))
					synctest.Wait()
				}
				submit("before", "")
				submit("failing", "")
				snap, err := c.Snapshot(ctx)
				require.NoError(t, err)
				require.Len(t, snap.Pending, 1)
				require.NoError(t, c.AnswerQuestion(ctx, snap.Pending[0].ID, []tools.QuestionAnswer{{Custom: "test/new"}}))
				synctest.Wait()
				require.Equal(t, session.RunStateCompacting, c.Info().Run)
				require.NoError(t, c.Abort(ctx))
				synctest.Wait()
				snap, err = c.Snapshot(ctx)
				require.NoError(t, err)
				require.Len(t, snap.Queue, 1, "the retry is held")
				require.Len(t, requests, 3)

				require.NoError(t, c.ChangeCWD(ctx, "/other"))
				require.NoError(t, c.SetTitle(ctx, "t"))
				submit("next", tc.mode)

				for _, req := range requests[3:] {
					require.NotEmpty(t, req.Messages)
				}
				snap, err = c.Snapshot(ctx)
				require.NoError(t, err)
				require.Empty(t, snap.Queue)
				var sent strings.Builder
				for _, m := range snap.Messages {
					for _, block := range m.Content {
						if b, ok := block.(provider.TextBlock); ok && m.Role == provider.RoleUser {
							sent.WriteString(b.Text + "\n")
						}
					}
				}
				require.Equal(t, 1, strings.Count(sent.String(), "failing"))
				require.Equal(t, 1, strings.Count(sent.String(), "next"))
			})
		})
	}
}

// The rescue model does not get the prompt again, so it takes over the skills
// that prompt invoked, also without a session file.
func TestRescueKeepsRetainedSkills(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := providermocks.NewMockClient(t)
		failCurrentWorkExternal(client)
		client.EXPECT().Name().Return("test").Maybe()
		client.EXPECT().Stream(mock.Anything, mock.Anything).Return(rescueReply(1, errors.New("http 401")), nil).Once()
		client.EXPECT().Stream(mock.Anything, mock.Anything).Return(rescueReply(1, nil), nil).Once()
		next := core.NewAgent(client, "new", "", nil)
		builder := sessionmocks.NewMockAgentBuilder(t)
		builder.EXPECT().BuildAgent().Return(core.NewAgent(client, "m", "", nil), "test", "m", nil).Once()
		builder.EXPECT().BuildAgentForRescue("test", "new").Return(next, "test", "new", nil).Once()
		ctx, cancel := context.WithCancel(context.Background())
		c := session.NewController(ctx, session.Deps{AgentBuilder: builder, InitialTitle: "t"})
		defer func() { cancel(); <-c.Done() }()
		c.SetAttach(ctx, session.AttachStateAttached, "")
		prompt := skills.InvocationPrompt(&skills.Skill{Name: "tdd", Body: "red first"}, "add a test")
		require.NoError(t, c.Submit(ctx, session.Input{Text: prompt, Origin: session.InputOriginUser}))
		synctest.Wait()
		snap, err := c.Snapshot(ctx)
		require.NoError(t, err)
		require.Len(t, snap.Pending, 1)
		require.NoError(t, c.AnswerQuestion(ctx, snap.Pending[0].ID, []tools.QuestionAnswer{{Custom: "test/new"}}))
		synctest.Wait()
		require.Equal(t, []string{"tdd"}, retainedNames(next))
	})
}
