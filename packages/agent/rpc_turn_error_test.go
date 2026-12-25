package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/bnema/zut/packages/agent/daemonproto"
	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/core"
	"github.com/stretchr/testify/require"
)

// The error of an attempt that was retried with success is not the command's.
func TestRPCBridgeRetriedTurnReportsNoError(t *testing.T) {
	var out bytes.Buffer
	b := offlineBridge(&out, session.Info{})
	b.active = make(chan struct{})
	events := make(chan session.Event, 4)
	events <- session.Event{Kind: session.EvInfo, Data: session.InfoEvent{Info: session.Info{Run: session.RunStateRunning}}}
	events <- session.Event{Kind: session.EvAgent, Agent: core.EvTurnEnd{Err: errors.New("overloaded")}}
	events <- session.Event{Kind: session.EvAgent, Agent: core.EvTurnEnd{}}
	events <- session.Event{Kind: session.EvInfo, Data: session.InfoEvent{Info: session.Info{Run: session.RunStateIdle}}}
	close(events)
	b.pump(nil, events, make(chan struct{}))
	var types []any
	for _, frame := range rpcFrames(t, out.String()) {
		types = append(types, frame["type"])
	}
	require.Equal(t, []any{"turn_end", "turn_end", "done"}, types)
}

// Only a real cancellation hides the turn error; provider text that merely
// mentions one does not.
func TestRPCBridgeTurnErrorAfterDaemonCodec(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want []string
	}{
		{"canceled", fmt.Errorf("stream: %w", context.Canceled), []string{"done"}},
		{"mentions_cancel", errors.New("provider said: context canceled"), []string{"error", "done"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kind, data, err := daemonproto.EncodeAgentEvent(core.EvTurnEnd{Err: tc.err})
			require.NoError(t, err)
			decoded, err := daemonproto.DecodeAgentEvent(kind, data)
			require.NoError(t, err)
			var out bytes.Buffer
			b := offlineBridge(&out, session.Info{Run: session.RunStateIdle})
			b.active, b.sawRunning = make(chan struct{}), true
			b.turnErr = decoded.(core.EvTurnEnd).Err
			b.finishActive()
			var types []string
			for _, frame := range rpcFrames(t, out.String()) {
				types = append(types, frame["type"].(string))
			}
			require.Equal(t, tc.want, types)
		})
	}
}
