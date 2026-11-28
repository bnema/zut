package core

import (
	"strings"
	"time"

	"github.com/bnema/zut/packages/provider"
)

const internalContextMarker = "internal_context"

// appendDynamicContext persists a provider-visible, host-authored context item
// only when its canonical value changes. It is deliberately separate from the
// stable top-level instructions so changing time or extension state cannot
// rewrite the instruction cache prefix.
func (a *Agent) appendDynamicContext(hostContext, turnContext string) {
	parts := make([]string, 0, 3)
	if timeContext := a.providerTimeContext().developerText(); timeContext != "" {
		parts = append(parts, timeContext)
	}
	if hostContext = boundedTurnContext(hostContext); hostContext != "" {
		parts = append(parts, hostContext)
	}
	if turnContext = boundedTurnContext(turnContext); turnContext != "" {
		parts = append(parts, "[Extension context]\n"+turnContext)
	}
	text := strings.Join(parts, "\n\n")
	if text == "" {
		return
	}

	message := provider.Message{
		Role:    provider.RoleDeveloper,
		Content: []provider.Content{provider.TextBlock{Text: text}},
		Time:    time.Now(),
		Meta:    map[string]string{internalContextMarker: "true"},
	}

	a.mu.Lock()
	// A paused provider-side tool call must be resumed by the very next
	// request, with only tool results after it. Defer a changed snapshot to
	// the next model boundary instead of breaking that continuation.
	if awaitingServerToolResume(a.messages) {
		a.mu.Unlock()
		return
	}
	for i := len(a.messages) - 1; i >= 0; i-- {
		if !isInternalContextMessage(a.messages[i]) {
			continue
		}
		if internalContextText(a.messages[i]) == text {
			a.mu.Unlock()
			return
		}
		break
	}
	// The first dynamic item must precede the accepted user task. Persisting it
	// as an append would reverse that order on session reload, so report the
	// resulting transcript replacement instead. Later snapshots extend the
	// history at the next model boundary and remain ordinary appends.
	first := !hasInternalContextMessage(a.messages)
	insertAt := len(a.messages)
	if first {
		insertAt = 0
	}
	a.messages = append(a.messages, provider.Message{})
	copy(a.messages[insertAt+1:], a.messages[insertAt:])
	a.messages[insertAt] = message
	a.rev++
	onCompacted := a.OnTranscriptCompacted
	persisted := append([]provider.Message(nil), a.messages...)
	a.mu.Unlock()
	if first && onCompacted != nil {
		onCompacted(persisted)
		return
	}
	a.fireMessageAppended(message)
}

// awaitingServerToolResume reports whether the latest assistant message,
// followed only by tool results, holds a server tool call without its result.
func awaitingServerToolResume(messages []provider.Message) bool {
	for i := len(messages) - 1; i >= 0; i-- {
		switch messages[i].Role {
		case provider.RoleTool:
			continue
		case provider.RoleAssistant:
			pending := map[string]bool{}
			for _, c := range messages[i].Content {
				if b, ok := c.(provider.ServerToolBlock); ok {
					pending[b.ID] = b.Kind == provider.ServerToolKindUse
				}
			}
			for _, open := range pending {
				if open {
					return true
				}
			}
		}
		return false
	}
	return false
}

func hasInternalContextMessage(messages []provider.Message) bool {
	for _, message := range messages {
		if isInternalContextMessage(message) {
			return true
		}
	}
	return false
}

func isInternalContextMessage(message provider.Message) bool {
	return message.Role == provider.RoleDeveloper && message.Meta[internalContextMarker] == "true"
}

// IsInternalContextMessage reports whether message is host-authored context
// injected by the agent loop, such as a time snapshot or an extension
// reminder, rather than finalized conversation history. Hosts that persist a
// replacement transcript must exclude these messages: their value belongs to
// the live request and replaying a stale copy would contradict it.
func IsInternalContextMessage(message provider.Message) bool {
	return isInternalContextMessage(message)
}

func latestInternalContext(messages []provider.Message) (*provider.Message, []provider.Message) {
	filtered := make([]provider.Message, 0, len(messages))
	var latest *provider.Message
	for _, message := range messages {
		if isInternalContextMessage(message) {
			copy := message
			latest = &copy
			continue
		}
		filtered = append(filtered, message)
	}
	return latest, filtered
}

func internalContextText(message provider.Message) string {
	if len(message.Content) != 1 {
		return ""
	}
	text, _ := message.Content[0].(provider.TextBlock)
	return text.Text
}
