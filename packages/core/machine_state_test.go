package core

import (
	"context"
	"testing"

	"github.com/bnema/zut/packages/provider"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMachineStateIsAppendedWithoutRewritingHistory(t *testing.T) {
	a := &Agent{}
	a.RestoreMessages([]provider.Message{userRow("task")})
	var cursors []string
	var newMessages []bool
	text, next := "[System state]\none", "c1"
	a.MachineState = func(_ context.Context, cursor string, newMessage bool) (string, string) {
		cursors, newMessages = append(cursors, cursor), append(newMessages, newMessage)
		return text, next
	}
	ctx := context.Background()

	a.appendMachineState(ctx)
	// Nothing new: the transcript stays as it is.
	text = ""
	a.appendMachineState(ctx)
	require.Len(t, a.Messages(), 2)

	a.RestoreMessages(append(a.Messages(), userRow("more")))
	text, next = "[System state]\ntwo", "c2"
	a.appendMachineState(ctx)

	messages := a.Messages()
	require.Len(t, messages, 4)
	assert.Equal(t, "[System state]\none", internalContextText(messages[1]))
	assert.Equal(t, "[System state]\ntwo", internalContextText(messages[3]))
	assert.Equal(t, []string{"", "c1", "c1"}, cursors)
	assert.Equal(t, []bool{true, false, true}, newMessages)
	// The block is neither the host snapshot nor visible history.
	assert.False(t, isHostContextSnapshot(messages[1]))
	assert.True(t, IsInternalContextMessage(messages[1]))
}
