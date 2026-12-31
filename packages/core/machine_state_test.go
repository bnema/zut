package core

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/provider/providermocks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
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

	// The first block is shown even between two messages.
	a.appendMachineState(ctx, false)
	// Nothing new: the transcript stays as it is.
	text = ""
	a.appendMachineState(ctx, false)
	require.Len(t, a.Messages(), 2)

	a.RestoreMessages(append(a.Messages(), userRow("more")))
	text, next = "[System state]\ntwo", "c2"
	a.appendMachineState(ctx, true)

	messages := a.Messages()
	require.Len(t, messages, 4)
	assert.Equal(t, "[System state]\none", internalContextText(messages[1]))
	assert.Equal(t, "[System state]\ntwo", internalContextText(messages[3]))
	assert.Equal(t, []string{"", "c1", "c1"}, cursors)
	assert.Equal(t, []bool{true, false, true}, newMessages)
	// The block is neither the host snapshot nor visible history.
	assert.False(t, isHostContextSnapshot(messages[1]))
	assert.True(t, IsInternalContextMessage(messages[1]))
	assert.NotContains(t, SerializeAdvisorMessages(messages, ""), "[System state]")
	assert.Contains(t, a.cachedCompactionText(1), "[System state]")
}

// Only the start of a turn and queued messages count as new, not the user rows
// zut writes itself, such as the image mirror after a tool result.
func TestMachineStateIgnoresSyntheticUserRows(t *testing.T) {
	client := providermocks.NewMockClient(t)
	client.EXPECT().Name().Return("openai").Maybe()
	var a *Agent
	requests := 0
	client.EXPECT().Stream(mock.Anything, mock.Anything).RunAndReturn(func(context.Context, provider.Request) (<-chan provider.Event, error) {
		requests++
		message := provider.Message{Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: "done"}}}
		stop := provider.StopEnd
		if requests < 4 {
			id := string(rune('a' + requests))
			message.Content = []provider.Content{provider.ToolCallBlock{ID: id, Name: "echo", Arguments: json.RawMessage(`{"n":"` + id + `"}`)}}
			stop = provider.StopToolUse
		}
		if requests == 3 {
			a.QueuePrompt(QueuedMessage{Text: "steer"})
		}
		events := make(chan provider.Event, 1)
		events <- provider.EventDone{Stop: stop, Message: message}
		close(events)
		return events, nil
	})
	tool := newMockTool(t)
	tool.EXPECT().Name().Return("echo").Maybe()
	tool.EXPECT().Description().Return("echo").Maybe()
	tool.EXPECT().Schema().Return(json.RawMessage(`{"type":"object"}`)).Maybe()
	tool.EXPECT().Execute(mock.Anything, mock.Anything, mock.Anything).Return(ToolResult{Content: []provider.Content{provider.TextBlock{Text: "ok"}}}, nil)
	a = NewAgent(client, "test", "system", Registry{"echo": tool})
	var newMessages []bool
	a.MachineState = func(_ context.Context, _ string, newMessage bool) (string, string) {
		newMessages = append(newMessages, newMessage)
		return "[System state]", "c"
	}

	require.NoError(t, a.Prompt(context.Background(), "task", nil, nil))

	// The queued message arrives before the fourth request.
	assert.Equal(t, []bool{true, false, false, true}, newMessages)

	// A retry of the same transcript brings nothing new.
	require.NoError(t, a.Continue(context.Background(), nil))
	assert.Equal(t, []bool{true, false, false, true, false}, newMessages)
}
