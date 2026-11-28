package session_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/agent/session/sessionmocks"
	"github.com/stretchr/testify/require"
)

func TestSettingsCWDAndTitlePersistence(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	base := t.TempDir()
	target := filepath.Join(base, "child")
	store := sessionmocks.NewMockSessionStore(t)
	store.EXPECT().CurrentSessionPath().Return("").Maybe()
	store.EXPECT().InitialPlanSnapshots().Return(nil).Maybe()
	store.EXPECT().CurrentGoal().Return(nil).Maybe()
	store.EXPECT().CurrentPlan().Return(nil).Maybe()
	store.EXPECT().CurrentGoalHistory().Return(nil).Maybe()
	change := store.EXPECT().ChangeCWD(target).Return(nil).Once()
	store.EXPECT().PersistTitle("Useful title").Return(nil).Once()
	refresh := sessionmocks.NewMockToolRefresher(t)
	refresh.EXPECT().RefreshTools().Return(nil).Once()
	builder := sessionmocks.NewMockAgentBuilder(t)
	initial := builder.EXPECT().BuildAgent().Return(opsAgent(t, "old"), "old-provider", "old", nil).Once()
	switched := builder.EXPECT().BuildAgent().Return(opsAgent(t, "new"), "new-provider", "new", nil).Once()
	change.NotBefore(initial)
	switched.NotBefore(change)
	c := session.NewController(ctx, session.Deps{CWD: base, SessionStore: store, ToolRefresher: refresh, AgentBuilder: builder})
	defer func() { cancel(); <-c.Done() }()
	before, err := c.Snapshot(ctx)
	require.NoError(t, err)
	require.Equal(t, "old", before.Info.Model)
	events, err := c.Subscribe(ctx, before.Seq)
	require.NoError(t, err)
	require.NoError(t, c.ChangeCWD(ctx, "child"))
	// The fresh transcript clears the title and checklist, then replaces messages.
	for _, want := range []session.EventKind{session.EvTitle, session.EvPlan, session.EvMessagesReplaced} {
		select {
		case ev := <-events:
			require.Equal(t, want, ev.Kind)
		case <-ctx.Done():
			t.Fatal("missing /cd event:", want, ctx.Err())
		}
	}
	require.Equal(t, "new-provider", c.Info().Provider)
	require.Equal(t, "new", c.Info().Model)
	require.Equal(t, target, c.Info().CWD)
	require.NoError(t, c.SetTitle(ctx, "Useful title"))
	require.Equal(t, "Useful title", c.Info().Title)
	snap, err := c.Snapshot(ctx)
	require.NoError(t, err)
	require.Equal(t, "Useful title", snap.Info.Title)
}
