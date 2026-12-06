package core

import (
	"strings"
	"time"

	"github.com/bnema/zut/packages/provider"
)

// retainedContextMarker tags the host-authored message that carries agent
// state across compaction. Unlike internal context, it is ordinary transcript:
// it is persisted, replayed on resume, and only ever rebuilt by compaction.
const retainedContextMarker = "retained_context"

// retainedContextIntro tells the model where the block comes from, so it reads
// the sections as standing state rather than as a new user request.
const retainedContextIntro = "Earlier context was compacted. zut kept the following state verbatim; it is still in force."

// isRetainedContextMessage reports whether message is a retained-context block.
func isRetainedContextMessage(message provider.Message) bool {
	return message.Role == provider.RoleDeveloper && message.Meta[retainedContextMarker] == "true"
}

// IsRetainedContextMessage reports whether message is the state block that
// compaction rebuilds from agent state. Hosts may hide it from transcript views.
func IsRetainedContextMessage(message provider.Message) bool {
	return isRetainedContextMessage(message)
}

// dropRetainedContext removes earlier retained-context blocks. Compaction
// rebuilds the block from current state, so a stale copy must never be
// summarized or carried forward.
func dropRetainedContext(messages []provider.Message) []provider.Message {
	out := messages[:0:0]
	for _, message := range messages {
		if !isRetainedContextMessage(message) {
			out = append(out, message)
		}
	}
	return out
}

// retainedContextMessage renders the current agent state into one message.
// It returns false when there is nothing to retain, so a session without
// rules, skills, or a plan gains no extra message.
func (a *Agent) retainedContextMessage() (provider.Message, bool) {
	sections := make([]string, 0, 3)
	for _, section := range []string{
		rulesContextBlock(a.CurrentRules()),
		skillsContextBlock(a.RetainedSkills(), a.SkillSheets),
		planContextBlock(a.CurrentPlan()),
	} {
		if section != "" {
			sections = append(sections, section)
		}
	}
	if len(sections) == 0 {
		return provider.Message{}, false
	}
	text := retainedContextIntro + "\n\n" + strings.Join(sections, "\n\n")
	return provider.Message{
		Role:    provider.RoleDeveloper,
		Content: []provider.Content{provider.TextBlock{Text: text}},
		Time:    time.Now(),
		Meta:    map[string]string{retainedContextMarker: "true"},
	}, true
}

// CompactTail returns how many recent messages a compaction keeps verbatim for
// a transcript of n messages: four, but always leaving at least one message to
// summarize.
func CompactTail(n int) int {
	return max(0, min(4, n-1))
}
