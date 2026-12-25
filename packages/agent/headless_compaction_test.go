package agent

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bnema/zut/packages/agent/modes"
	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/agent/session/sessionmocks"
	"github.com/bnema/zut/packages/agent/subagents"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/provider/providermocks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// A report that triggers auto-compaction must reach the model before a
// headless run ends; with the rescue declined the run ends with an error.
func TestHeadlessRunWithCompactingResidentReport(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		orchestrate, declined bool
	}{
		{name: "plain"},
		{name: "orchestrate", orchestrate: true},
		{name: "plain declined", declined: true},
		{name: "orchestrate declined", orchestrate: true, declined: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			m := sessionmocks.NewMockResidentHost(t)
			var accepted func(subagents.ResidentChildSpec, string, string)
			var completed func(subagents.ResidentCompletion) bool
			m.EXPECT().SetAcceptedObserver(mock.Anything).Run(func(f func(subagents.ResidentChildSpec, string, string)) { accepted = f })
			m.EXPECT().SetCompletionObserver(mock.Anything).Run(func(f func(subagents.ResidentCompletion) bool) { completed = f })
			m.EXPECT().SetUpdateObserver(mock.Anything)
			m.EXPECT().SetWriteObserver(mock.Anything)
			var finished atomic.Bool
			m.EXPECT().Revision().RunAndReturn(func() uint64 {
				if finished.Load() {
					return 1
				}
				return 0
			}).Maybe()
			m.EXPECT().Snapshot().RunAndReturn(func() []subagents.ResidentSnapshot {
				state := subagents.ResidentRunning
				if finished.Load() {
					state = subagents.ResidentIdle
				}
				return []subagents.ResidentSnapshot{{ID: "child", State: state}}
			}).Maybe()

			client := providermocks.NewMockClient(t)
			client.EXPECT().Name().Return("test").Maybe()
			var calls atomic.Int32
			reply := func(text string) <-chan provider.Event {
				ch := make(chan provider.Event, 3)
				ch <- provider.EventTextDelta{Delta: text}
				ch <- provider.EventUsage{Usage: provider.Usage{InputTokens: 90}}
				ch <- provider.EventDone{Stop: provider.StopEnd, Message: provider.Message{Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: text}}}}
				close(ch)
				return ch
			}
			client.EXPECT().Stream(mock.Anything, mock.Anything).RunAndReturn(func(context.Context, provider.Request) (<-chan provider.Event, error) {
				switch calls.Add(1) {
				case 1:
					accepted(subagents.ResidentChildSpec{ID: "child"}, "turn", "task")
				case 2: // The compaction summary.
					if tc.declined {
						return nil, errors.New("http 429: rate limit")
					}
				}
				return reply("ok"), nil
			})
			ag := core.NewAgent(client, "test", "", nil)
			ag.ContextWindow, ag.MaxRetries = 100, 0
			for range 6 {
				ag.AppendUserContext("original", nil)
			}
			builder := sessionmocks.NewMockAgentBuilder(t)
			builder.EXPECT().BuildAgent().Return(ag, "test", "test", nil)

			c := session.NewController(ctx, session.Deps{ResidentManager: m, AgentBuilder: builder, Headless: true, HeadlessOrchestrate: tc.orchestrate})
			t.Cleanup(func() { cancel(); <-c.Done() })
			c.SetAttach(ctx, session.AttachStateAttached, "")
			events, err := c.Subscribe(ctx, 0)
			require.NoError(t, err)
			watch, err := c.Subscribe(ctx, 0)
			require.NoError(t, err)

			require.NoError(t, c.Submit(ctx, session.Input{Text: "go"}))
			// The child reports once the parent turn has ended.
			go func() {
				for {
					select {
					case ev := <-watch:
						if i, ok := ev.Data.(session.InfoEvent); ok && i.Info.Activity.Kind == session.ActivityKindWaitingResidents {
							finished.Store(true)
							assert.True(t, completed(subagents.ResidentCompletion{ChildID: "child", TurnID: "turn", Summary: "done"}))
							return
						}
					case <-ctx.Done():
						return
					}
				}
			}()
			reported := false
			w := &headlessWaiter{orchestrate: tc.orchestrate}
			require.NoError(t, pumpHeadless(ctx, events, w, func(ev core.AgentEvent) {
				if e, ok := ev.(core.EvUserMessage); ok {
					reported = reported || strings.HasPrefix(modes.MessageText(e.Message), "[auto-subagents update]")
				}
			}, func(p session.PendingRequest) {
				assert.NoError(t, c.AnswerQuestion(ctx, p.ID, nil))
			}, nil))
			if tc.declined {
				require.Error(t, w.turnErr, "an unread report is not success")
				require.False(t, reported)
				require.EqualValues(t, 2, calls.Load())
				return
			}
			require.NoError(t, w.turnErr)
			require.True(t, reported, "run ended before the model saw the report")
			require.EqualValues(t, 3, calls.Load())
		})
	}
}
