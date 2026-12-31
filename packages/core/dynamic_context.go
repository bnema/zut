package core

import (
	"context"
	"strings"
	"time"

	"github.com/bnema/zut/packages/provider"
)

const internalContextMarker = "internal_context"

// sharedContextKeyMeta holds the key of a shared block. Its presence, even
// with an empty key, is what tells a shared block from other internal context.
const sharedContextKeyMeta = "shared_context_key"

// sharedNotesCursorMeta holds the cursor of a notes block. Its presence, even
// with an empty cursor, is what tells a notes block apart.
const sharedNotesCursorMeta = "shared_notes_cursor"

// noSharedContextText replaces a shared block that no longer has anything to
// show, so the model does not keep acting on it. It must stay true as long as
// the key is empty, when sessions of other projects may come and go.
const noSharedContextText = "[Parallel work]\nNo other session is working on this project."

// appendDynamicContext persists a provider-visible, host-authored context item
// only when its canonical value changes. It is deliberately separate from the
// stable top-level instructions so changing time or extension state cannot
// rewrite the instruction cache prefix.
func (a *Agent) appendDynamicContext(hostContext, turnContext string) {
	// A native server tool call paused with pause_turn must be resumed by the
	// very next request, with only tool results after it; a new reminder in
	// between would abandon it. Host and time context are recomputed at every
	// boundary, but one-shot extension context is kept until it can be sent.
	deferNow := a.serverToolResumePending()
	a.mu.Lock()
	if deferNow {
		a.deferredTurnContext = joinTurnContext(a.deferredTurnContext, turnContext)
		a.mu.Unlock()
		return
	}
	turnContext = joinTurnContext(a.deferredTurnContext, turnContext)
	a.deferredTurnContext = ""
	a.mu.Unlock()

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
	for i := len(a.messages) - 1; i >= 0; i-- {
		if !isHostContextSnapshot(a.messages[i]) {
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
	first := !hasHostContextSnapshot(a.messages)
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

// appendSharedContext adds the SharedContext block at the end of the
// transcript when its key changes. It keeps its own change check, so neither it
// nor the other internal context resends the other.
func (a *Agent) appendSharedContext(ctx context.Context) {
	// The block is computed again at every boundary, so nothing is kept.
	if a.SharedContext == nil || a.serverToolResumePending() {
		return
	}
	text, key := a.SharedContext(ctx)
	// A cancelled lookup may come back empty, which says nothing about others.
	if ctx.Err() != nil {
		return
	}
	text = boundedTurnContext(text)

	a.mu.Lock()
	latest, found := latestSharedContextKey(a.messages)
	switch {
	case text == "":
		if !found || latest == "" {
			a.mu.Unlock()
			return
		}
		text, key = noSharedContextText, ""
	case found && key == latest:
		a.mu.Unlock()
		return
	}
	message := provider.Message{
		Role:    provider.RoleDeveloper,
		Content: []provider.Content{provider.TextBlock{Text: text}},
		Time:    time.Now(),
		Meta:    map[string]string{internalContextMarker: "true", sharedContextKeyMeta: key},
	}
	a.messages = append(a.messages, message)
	a.rev++
	a.mu.Unlock()
	a.fireMessageAppended(message)
}

// appendSharedNotes adds what SharedNotes has not been given yet at the end of
// the transcript. Each block holds different notes, so none replaces another.
// The cursor lives in the transcript: dropping the blocks starts over.
func (a *Agent) appendSharedNotes(ctx context.Context) {
	if a.SharedNotes == nil || a.serverToolResumePending() {
		return
	}
	a.mu.Lock()
	cursor := latestSharedNotesCursor(a.messages)
	a.mu.Unlock()
	text, next := a.SharedNotes(ctx, cursor)
	// Nothing is appended on cancellation, so the cursor does not move.
	if ctx.Err() != nil {
		return
	}
	if text = boundedTurnContext(text); text == "" {
		return
	}
	message := provider.Message{
		Role:    provider.RoleDeveloper,
		Content: []provider.Content{provider.TextBlock{Text: text}},
		Time:    time.Now(),
		Meta:    map[string]string{internalContextMarker: "true", sharedNotesCursorMeta: next},
	}
	a.mu.Lock()
	a.messages = append(a.messages, message)
	a.rev++
	a.mu.Unlock()
	a.fireMessageAppended(message)
}

// serverToolResumePending reports whether the next request must resume a native
// server tool call, so no context may be appended before it.
func (a *Agent) serverToolResumePending() bool {
	a.mu.Lock()
	pending := awaitingServerToolResume(a.messages)
	a.mu.Unlock()
	// Only a request that carries the native advisor resumes the call;
	// without it the adapter drops the pending call, so nothing to protect.
	return pending && a.requestServerAdvisor() != nil
}

func latestSharedContextKey(messages []provider.Message) (string, bool) {
	for i := len(messages) - 1; i >= 0; i-- {
		if key, ok := messages[i].Meta[sharedContextKeyMeta]; ok && isInternalContextMessage(messages[i]) {
			return key, true
		}
	}
	return "", false
}

func latestSharedNotesCursor(messages []provider.Message) string {
	for i := len(messages) - 1; i >= 0; i-- {
		if isSharedNotesMessage(messages[i]) {
			return messages[i].Meta[sharedNotesCursorMeta]
		}
	}
	return ""
}

func joinTurnContext(a, b string) string {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	switch {
	case a == "":
		return b
	case b == "" || a == b:
		return a
	}
	return a + "\n\n" + b
}

// AwaitingServerTool reports whether the next request must resume a pending
// server tool call, so nothing may be appended before it.
func (a *Agent) AwaitingServerTool() bool { return a.serverToolResumePending() }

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

func hasHostContextSnapshot(messages []provider.Message) bool {
	for _, message := range messages {
		if isHostContextSnapshot(message) {
			return true
		}
	}
	return false
}

func isInternalContextMessage(message provider.Message) bool {
	return message.Role == provider.RoleDeveloper && message.Meta[internalContextMarker] == "true"
}

// isSharedContextMessage reports whether message is a block about other
// sessions: a parallel work block or a notes block.
func isSharedContextMessage(message provider.Message) bool {
	_, work := message.Meta[sharedContextKeyMeta]
	return work && isInternalContextMessage(message) || isSharedNotesMessage(message)
}

func isSharedNotesMessage(message provider.Message) bool {
	_, notes := message.Meta[sharedNotesCursorMeta]
	return notes && isInternalContextMessage(message)
}

// IsSharedNotesMessage reports whether message is a notes block. A host that
// shortens a transcript keeps the latest one, which holds the cursor.
func IsSharedNotesMessage(message provider.Message) bool {
	return isSharedNotesMessage(message)
}

// isHostContextSnapshot reports whether message is the time, host and extension
// snapshot, as opposed to a block about other sessions or about the machine.
func isHostContextSnapshot(message provider.Message) bool {
	return isInternalContextMessage(message) && !isSharedContextMessage(message) && !isMachineStateMessage(message)
}

// IsInternalContextMessage reports whether message is host-authored context
// injected by the agent loop, such as a time snapshot, a shared block or an
// extension reminder, rather than finalized conversation history. Hosts that persist a
// replacement transcript must exclude these messages: their value belongs to
// the live request and replaying a stale copy would contradict it.
func IsInternalContextMessage(message provider.Message) bool {
	return isInternalContextMessage(message)
}

// latestInternalContext removes internal context from messages and returns the
// latest host snapshot. Blocks about other sessions and about the machine are
// not kept: the next boundary computes current ones and gives the notes again.
func latestInternalContext(messages []provider.Message) (*provider.Message, []provider.Message) {
	filtered := make([]provider.Message, 0, len(messages))
	var latest *provider.Message
	for _, message := range messages {
		if isInternalContextMessage(message) {
			if isHostContextSnapshot(message) {
				copy := message
				latest = &copy
			}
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
