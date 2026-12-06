package core

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/bnema/zut/packages/provider"
)

// retainedContextMarker tags the host-authored message that carries agent
// state across compaction. Unlike internal context, it is ordinary transcript:
// it is persisted, replayed on resume, and only ever rebuilt by compaction.
const retainedContextMarker = "retained_context"

// Compaction checkpoints agent state on the summary message, which every
// compaction writes. A branch that forks after a compaction seeds its state
// from it, because the calls that built that state were summarized away.
// retainedRulesMetaKey holds the rules registry as JSON ("null" when empty);
// retainedRulesCoveredMetaKey lists, as JSON, the IDs of rules calls in the
// kept tail that the registry already includes, so replay skips them.
// retainedSkillsMetaKey holds the retained skills as JSON.
const (
	retainedRulesMetaKey        = "retained_rules"
	retainedRulesCoveredMetaKey = "retained_rules_covered"
	retainedSkillsMetaKey       = "retained_skills"
)

// reservedStateMetaKeys are written only by core. Hosts strip them from
// caller-supplied metadata so a message cannot forge a checkpoint or retain a
// skill.
var reservedStateMetaKeys = []string{retainedContextMarker, retainedRulesMetaKey, retainedRulesCoveredMetaKey, retainedSkillsMetaKey, InvokedSkillsMetaKey}

// StripReservedStateMeta returns meta without the keys core reserves for
// retained state, copying it only when a key is present.
func StripReservedStateMeta(meta map[string]string) map[string]string {
	var out map[string]string
	for _, key := range reservedStateMetaKeys {
		if _, ok := meta[key]; !ok {
			continue
		}
		if out == nil {
			out = make(map[string]string, len(meta))
			for k, v := range meta {
				out[k] = v
			}
		}
		delete(out, key)
	}
	if out == nil {
		return meta
	}
	return out
}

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

// checkpointState records rules and skills on a compaction summary's meta.
// The IDs of rules calls in tail are marked as covered by the registry.
func checkpointState(meta map[string]string, rules []Rule, skills []RetainedSkill, tail []provider.Message) {
	covered := []string{}
	for _, message := range tail {
		for _, content := range message.Content {
			if call, ok := content.(provider.ToolCallBlock); ok && call.Name == rulesToolName && call.ID != "" {
				covered = append(covered, call.ID)
			}
		}
	}
	rawRules, _ := json.Marshal(rules)
	rawCovered, _ := json.Marshal(covered)
	rawSkills, _ := json.Marshal(skills)
	meta[retainedRulesMetaKey] = string(rawRules)
	meta[retainedRulesCoveredMetaKey] = string(rawCovered)
	meta[retainedSkillsMetaKey] = string(rawSkills)
}

// isCompactionSummary reports whether message is the synthetic summary a
// compaction wrote. Only it can carry a state checkpoint.
func isCompactionSummary(message provider.Message) bool {
	return message.Role == provider.RoleUser && message.Meta["compaction"] == "true"
}

// rulesCheckpoint returns the rules registry a compaction summary recorded
// and the IDs of later rules calls it already includes. ok is false when
// message carries no readable checkpoint.
func rulesCheckpoint(message provider.Message) (rules []Rule, covered map[string]bool, ok bool) {
	if !isCompactionSummary(message) {
		return nil, nil, false
	}
	raw, found := message.Meta[retainedRulesMetaKey]
	if !found || json.Unmarshal([]byte(raw), &rules) != nil {
		return nil, nil, false
	}
	var ids []string
	if json.Unmarshal([]byte(message.Meta[retainedRulesCoveredMetaKey]), &ids) != nil {
		return nil, nil, false
	}
	covered = make(map[string]bool, len(ids))
	for _, id := range ids {
		covered[id] = true
	}
	return normalizeRules(rules), covered, true
}

// skillsCheckpoint returns the retained skills a compaction summary recorded.
func skillsCheckpoint(message provider.Message) ([]RetainedSkill, bool) {
	if !isCompactionSummary(message) {
		return nil, false
	}
	raw, found := message.Meta[retainedSkillsMetaKey]
	if !found {
		return nil, false
	}
	var skills []RetainedSkill
	if json.Unmarshal([]byte(raw), &skills) != nil {
		return nil, false
	}
	valid := skills[:0]
	for _, s := range skills {
		if validRetainedSkill(s) {
			valid = append(valid, s)
		}
	}
	return boundRetainedSkills(valid), true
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
