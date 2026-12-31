package core

import (
	"context"
	"time"

	"github.com/bnema/zut/packages/provider"
)

// machineStateCursorMeta holds the cursor of a machine state block. Its
// presence is what tells such a block apart.
const machineStateCursorMeta = "machine_state_cursor"

// appendMachineState adds the block MachineState asks for at the end of the
// transcript. Earlier blocks stay as they were, so the prompt cache holds. The
// cursor lives in the transcript: dropping the blocks starts over.
func (a *Agent) appendMachineState(ctx context.Context) {
	if a.MachineState == nil || a.serverToolResumePending() {
		return
	}
	a.mu.Lock()
	cursor, newMessage := latestMachineState(a.messages)
	a.mu.Unlock()
	text, next := a.MachineState(ctx, cursor, newMessage)
	if text = boundedTurnContext(text); text == "" || ctx.Err() != nil {
		return
	}
	message := provider.Message{
		Role:    provider.RoleDeveloper,
		Content: []provider.Content{provider.TextBlock{Text: text}},
		Time:    time.Now(),
		Meta:    map[string]string{internalContextMarker: "true", machineStateCursorMeta: next},
	}
	a.mu.Lock()
	a.messages = append(a.messages, message)
	a.rev++
	a.mu.Unlock()
	a.fireMessageAppended(message)
}

// latestMachineState returns the cursor of the last block and whether a user
// message arrived after it.
func latestMachineState(messages []provider.Message) (string, bool) {
	newMessage := false
	for i := len(messages) - 1; i >= 0; i-- {
		if isMachineStateMessage(messages[i]) {
			return messages[i].Meta[machineStateCursorMeta], newMessage
		}
		newMessage = newMessage || messages[i].Role == provider.RoleUser
	}
	return "", true
}

func isMachineStateMessage(message provider.Message) bool {
	_, state := message.Meta[machineStateCursorMeta]
	return state && isInternalContextMessage(message)
}
