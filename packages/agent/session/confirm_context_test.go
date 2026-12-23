package session

import (
	"context"
	"testing"

	"github.com/bnema/zut/packages/core"
	"github.com/stretchr/testify/require"
)

// An answer and the end of the call can both be ready: the call is refused and
// nothing is remembered, whichever the waiter sees first.
func TestConfirmAnswerAfterCallEndedGrantsNothing(t *testing.T) {
	for range 20 {
		life, stop := context.WithCancel(context.Background())
		c := NewController(life, Deps{})
		require.NoError(t, c.call(life, func() { c.attach = AttachStateAttached }))
		events, err := c.Subscribe(life, 0)
		require.NoError(t, err)
		gate := core.NewConfirmGate(controllerConfirmer{c})
		ctx, cancel := context.WithCancel(life)
		call := core.ToolCallConfirmation{Name: "write"}
		allowed := make(chan bool, 1)
		go func() {
			ok, _, _ := gate.CheckToolCallContext(ctx, call)
			allowed <- ok
		}()
		id := (<-events).Data.(PendingEvent).Pending.ID
		require.NoError(t, c.call(life, func() {
			cancel()
			c.finishPending(id, pendingResult{decision: core.ConfirmDecision{Allow: true, RememberTool: true, RememberAll: true}})
		}))
		require.False(t, <-allowed)
		// No grant: the next call prompts again.
		next, end := context.WithCancel(life)
		go func() {
			ok, _, _ := gate.CheckToolCallContext(next, call)
			allowed <- ok
		}()
		for (<-events).Kind != EvPending {
		}
		end()
		require.False(t, <-allowed)
		stop()
	}
}
