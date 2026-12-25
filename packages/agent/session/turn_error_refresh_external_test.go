package session_test

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"

	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/agent/session/sessionmocks"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/provider/providermocks"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// A tool refresh deferred by the failed turn reports neither an idle state
// ahead of the turn error nor an error that replaces it.
func TestToolRefreshDoesNotHideTurnError(t *testing.T) {
	for _, tc := range []struct {
		name, failure string
		want          []string
	}{
		{"plain failure", "openai: http 400: nope", []string{"refresh tools: boom", "openai: http 400: nope"}},
		{"rescued failure", "openai: http 429: rate limit", []string{"refresh tools: boom", "rescue failed", "http 429: rate limit"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				release := make(chan struct{})
				client := providermocks.NewMockClient(t)
				client.EXPECT().Name().Return("openai").Maybe()
				client.EXPECT().Stream(mock.Anything, mock.Anything).RunAndReturn(func(context.Context, provider.Request) (<-chan provider.Event, error) {
					<-release
					return nil, errors.New(tc.failure)
				}).Once()
				ag := core.NewAgent(client, "old", "", nil)
				ag.MaxRetries = 0
				builder := sessionmocks.NewMockAgentBuilder(t)
				builder.EXPECT().BuildAgent().Return(ag, "openai", "old", nil).Once()
				refresher := sessionmocks.NewMockToolRefresher(t)
				refresher.EXPECT().RefreshTools().Return(errors.New("boom")).Once()

				ctx, cancel := context.WithCancel(context.Background())
				c := session.NewController(ctx, session.Deps{AgentBuilder: builder, ToolRefresher: refresher})
				defer func() { cancel(); <-c.Done() }()
				events, err := c.Subscribe(ctx, 0)
				require.NoError(t, err)
				require.NoError(t, c.Submit(ctx, session.Input{Text: "first", Origin: session.InputOriginScheduler}))
				synctest.Wait()
				c.RequestToolRefresh()
				synctest.Wait()
				close(release)
				synctest.Wait()

				var errorNotes []string
				running := false
				for len(events) > 0 {
					ev := <-events
					if n, ok := ev.Data.(session.NoteEvent); ok && n.Note.Level == "error" {
						errorNotes = append(errorNotes, n.Note.Text)
					}
					if info, ok := ev.Data.(session.InfoEvent); ok {
						if len(errorNotes) < len(tc.want) {
							require.False(t, running && info.Info.Run == session.RunStateIdle, "idle before the turn error")
						}
						running = running || info.Info.Run == session.RunStateRunning
					}
				}
				require.Len(t, errorNotes, len(tc.want))
				for i, want := range tc.want {
					require.Contains(t, errorNotes[i], want)
				}
			})
		})
	}
}

// Nor does it replace the reason of a repetition stop, whose guard event came
// before the refresh.
func TestToolRefreshDoesNotHideRepetitionStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		client := providermocks.NewMockClient(t)
		failCurrentWorkExternal(client)
		client.EXPECT().Name().Return("openai").Maybe()
		client.EXPECT().Stream(mock.Anything, mock.Anything).RunAndReturn(func(context.Context, provider.Request) (<-chan provider.Event, error) {
			<-release
			ch := make(chan provider.Event, 1)
			ch <- provider.EventDone{Stop: provider.StopContinue, Message: provider.Message{Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: "again"}}}}
			close(ch)
			return ch, nil
		})
		builder := sessionmocks.NewMockAgentBuilder(t)
		builder.EXPECT().BuildAgent().Return(core.NewAgent(client, "old", "", nil), "openai", "old", nil).Once()
		refresher := sessionmocks.NewMockToolRefresher(t)
		refresher.EXPECT().RefreshTools().Return(errors.New("boom")).Once()

		ctx, cancel := context.WithCancel(context.Background())
		c := session.NewController(ctx, session.Deps{AgentBuilder: builder, ToolRefresher: refresher})
		defer func() { cancel(); <-c.Done() }()
		events, err := c.Subscribe(ctx, 0)
		require.NoError(t, err)
		require.NoError(t, c.Submit(ctx, session.Input{Text: "first"}))
		synctest.Wait()
		c.RequestToolRefresh()
		synctest.Wait()
		close(release)
		synctest.Wait()

		var errorNotes []string
		for len(events) > 0 {
			if n, ok := (<-events).Data.(session.NoteEvent); ok && n.Note.Level == "error" {
				errorNotes = append(errorNotes, n.Note.Text)
			}
		}
		require.Equal(t, []string{"refresh tools: boom", session.RepetitionStopText(8)}, errorNotes)
	})
}
