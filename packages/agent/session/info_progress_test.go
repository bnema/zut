package session

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/bnema/zut/packages/provider"
	"github.com/stretchr/testify/require"
)

func TestInfoInProgress(t *testing.T) {
	now := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	recent := now.Add(-time.Second)
	for name, tc := range map[string]struct {
		run   RunState
		ended time.Time
		want  bool
	}{
		"running":                 {run: RunStateRunning, want: true},
		"compacting":              {run: RunStateCompacting, want: true},
		"closing":                 {run: RunStateClosing, ended: recent},
		"closed":                  {run: RunStateClosed, ended: recent},
		"idle never run":          {run: RunStateIdle},
		"idle just under 10 min":  {run: RunStateIdle, ended: now.Add(-10*time.Minute + time.Nanosecond), want: true},
		"idle exactly 10 min ago": {run: RunStateIdle, ended: now.Add(-10 * time.Minute)},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, tc.want, Info{Run: tc.run, LastTurnEndedAt: tc.ended}.InProgress(now))
		})
	}
}

func TestLastTurnEndedAtIsSetHoweverTheTurnEnds(t *testing.T) {
	for _, outcome := range []string{"success", "error", "abort"} {
		t.Run(outcome, func(t *testing.T) {
			c, ctx, confirm := integratedController(t)
			now := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
			if outcome == "abort" {
				confirm.EXPECT().denyAllPending("turn cancelled").Return().Once()
				require.NoError(t, c.call(ctx, func() { c.goalSeam.(*mockgoalSeam).EXPECT().goalOnAbort().Return().Once() }))
			}
			release := make(chan struct{})
			_, requests := scriptedAgent(t, c, ctx, nil, func(int) <-chan provider.Event {
				<-release
				if outcome == "error" {
					ch := make(chan provider.Event, 1)
					ch <- provider.EventDone{Stop: provider.StopError, Err: errors.New("boom")}
					close(ch)
					return ch
				}
				return textReply("done")
			})
			require.NoError(t, c.call(ctx, func() { c.deps.Clock = func() time.Time { return now } }))
			require.Zero(t, c.Info().LastTurnEndedAt)
			require.NoError(t, c.Submit(ctx, Input{Text: "go"}))
			recv(t, ctx, requests)
			require.Zero(t, c.Info().LastTurnEndedAt)
			if outcome == "abort" {
				require.NoError(t, c.Abort(context.Background()))
			}
			close(release)
			waitIdle(t, c, ctx)
			require.Equal(t, now, c.Info().LastTurnEndedAt)
		})
	}
}
