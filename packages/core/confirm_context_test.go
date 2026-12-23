package core

import (
	"context"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestConfirmAllowAfterCallEndedGrantsNothing(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	confirmer := newMockConfirmer(t)
	confirmer.EXPECT().Confirm("write", mock.Anything).RunAndReturn(func(string, string) ConfirmDecision {
		cancel()
		return ConfirmDecision{Allow: true, RememberAll: true, RememberTool: true}
	}).Once()
	confirmer.EXPECT().Confirm("write", mock.Anything).Return(ConfirmDecision{}).Once()
	gate := NewConfirmGate(confirmer)
	call := ToolCallConfirmation{Name: "write"}

	allowed, reason, _ := gate.CheckToolCallContext(ctx, call)
	require.False(t, allowed)
	require.Equal(t, ConfirmationWithdrawnReason(context.Canceled), reason)
	// No grant was stored: the next call asks again.
	allowed, _, _ = gate.CheckToolCall(call)
	require.False(t, allowed)
}
