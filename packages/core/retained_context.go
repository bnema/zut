package core

import (
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/bnema/zut/packages/provider"
)

// retainedContextMarker tags the host-authored message that carries agent
// state across compaction. Unlike internal context, it is ordinary transcript:
// it is persisted, replayed on resume, and only ever rebuilt by compaction.
const retainedContextMarker = "retained_context"

// Compaction checkpoints the rules registry on the summary message, which
// every compaction writes. A branch that forks after a compaction seeds its
// rules from it, because the rules calls that built the registry were
// summarized away. retainedRulesMetaKey holds the registry as JSON ("null"
// when empty); retainedRulesTailMetaKey counts the verbatim tail messages
// after the summary whose rules calls the checkpoint already includes.
const (
	retainedRulesMetaKey     = "retained_rules"
	retainedRulesTailMetaKey = "retained_rules_tail"
)

// retainedContextIntro tells the model where the block comes from, so it reads
// the sections as standing state rather than as a new user request. The block
// is a snapshot: later tool results that change the same state win.
const retainedContextIntro = "Earlier context was compacted. zut kept the following state verbatim as of that compaction. It stays in force, except where a later rules, skill, or plan tool result changes it."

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
func (a *Agent) retainedContextMessage(rules []Rule) (provider.Message, bool) {
	sections := make([]string, 0, 3)
	for _, section := range []string{
		rulesContextBlock(rules),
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

// checkpointRules records rules on a compaction summary's meta, covering the
// tail messages kept verbatim after it.
func checkpointRules(meta map[string]string, rules []Rule, tail int) {
	raw, _ := json.Marshal(rules)
	meta[retainedRulesMetaKey] = string(raw)
	meta[retainedRulesTailMetaKey] = strconv.Itoa(tail)
}

// rulesCheckpoint returns the rules registry a compaction summary recorded
// and how many following messages it already covers. ok is false when
// message carries no readable checkpoint.
func rulesCheckpoint(message provider.Message) (rules []Rule, tail int, ok bool) {
	raw, found := message.Meta[retainedRulesMetaKey]
	if !found {
		return nil, 0, false
	}
	if json.Unmarshal([]byte(raw), &rules) != nil {
		return nil, 0, false
	}
	tail, err := strconv.Atoi(message.Meta[retainedRulesTailMetaKey])
	if err != nil || tail < 0 {
		return nil, 0, false
	}
	return normalizeRules(rules), tail, true
}

// CompactTail returns how many recent messages a compaction keeps verbatim:
// four, but always leaving at least one message to summarize. Internal and
// retained context are not counted, because compaction drops them before it
// picks the tail.
func (a *Agent) CompactTail() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := 0
	for _, message := range a.messages {
		if !isInternalContextMessage(message) && !isRetainedContextMessage(message) {
			n++
		}
	}
	return compactTail(n)
}

func compactTail(n int) int {
	return max(0, min(4, n-1))
}
