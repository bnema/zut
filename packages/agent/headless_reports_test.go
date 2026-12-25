package agent

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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

// A report held after a failed turn is not runnable work: a headless run that
// already saw it queued still ends, with and without --orchestrate.
func TestHeadlessRunEndsWithHeldResidentReport(t *testing.T) {
	for name, orchestrate := range map[string]bool{"plain": false, "orchestrate": true} {
		t.Run(name, func(t *testing.T) { testHeadlessRunEndsWithHeldResidentReport(t, orchestrate) })
	}
}

func testHeadlessRunEndsWithHeldResidentReport(t *testing.T, orchestrate bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	m := sessionmocks.NewMockResidentHost(t)
	var accepted func(subagents.ResidentChildSpec, string, string)
	var completed func(subagents.ResidentCompletion) bool
	m.EXPECT().SetAcceptedObserver(mock.Anything).Run(func(f func(subagents.ResidentChildSpec, string, string)) { accepted = f })
	m.EXPECT().SetCompletionObserver(mock.Anything).Run(func(f func(subagents.ResidentCompletion) bool) { completed = f })
	m.EXPECT().SetUpdateObserver(mock.Anything)
	m.EXPECT().SetWriteObserver(mock.Anything)
	var finished atomic.Bool
	// The state change must come with a new revision, or Info keeps the cached
	// running child and the run never ends.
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
	builder := sessionmocks.NewMockAgentBuilder(t)
	builder.EXPECT().BuildAgent().Return(core.NewAgent(client, "test", "", nil), "test", "test", nil)

	c := session.NewController(ctx, session.Deps{ResidentManager: m, AgentBuilder: builder, Headless: true, HeadlessOrchestrate: orchestrate})
	t.Cleanup(func() { cancel(); <-c.Done() })
	events, err := c.Subscribe(ctx, 0)
	require.NoError(t, err)
	watch, err := c.Subscribe(ctx, 0)
	require.NoError(t, err)

	client.EXPECT().Stream(mock.Anything, mock.Anything).RunAndReturn(func(context.Context, provider.Request) (<-chan provider.Event, error) {
		accepted(subagents.ResidentChildSpec{ID: "child"}, "turn", "task")
		finished.Store(true)
		assert.True(t, completed(subagents.ResidentCompletion{ChildID: "child", TurnID: "turn", Summary: "done"}))
		// Fail only once the report is waiting on the running turn.
		for queued := false; !queued; {
			select {
			case ev := <-watch:
				if q, ok := ev.Data.(session.QueueEvent); ok {
					for _, item := range q.Queue {
						queued = queued || strings.HasPrefix(item.Input.Text, "[auto-subagents update]")
					}
				}
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return nil, errors.New("boom")
	}).Once()

	require.NoError(t, c.Submit(ctx, session.Input{Text: "go"}))
	w := &headlessWaiter{orchestrate: orchestrate}
	require.NoError(t, pumpHeadless(ctx, events, w, func(core.AgentEvent) {}, nil, nil))
}
