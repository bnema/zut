package core

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bnema/zut/packages/provider"
)

// Rule limits keep the retained-context block small: it is re-read on every
// request after a compaction.
const (
	RulesMaxCount = 40
	RuleMaxRunes  = 300
)

// rulesToolName is the wire name of the rules tool. Core cannot import
// packages/agent/tools, so it is repeated here for transcript replay.
const rulesToolName = "rules"

// Rule is one durable user instruction recorded by the rules tool.
type Rule struct {
	Text  string    `json:"text"`
	Added time.Time `json:"added"`
}

// SessionRules is the rules registry persisted in session metadata. It is
// optional so older sessions remain compatible.
type SessionRules struct {
	Rules   []Rule    `json:"rules,omitempty"`
	Updated time.Time `json:"updated"`
}

// RulesOperation is one parsed rules tool call. Core validates it against the
// current registry and commits it only after the host persisted the result.
type RulesOperation struct {
	Action string `json:"action"`          // add, remove, list
	Text   string `json:"text,omitempty"`  // add
	Index  int    `json:"index,omitempty"` // remove (1-based)
}

// RulesUpdate is the registry that a validated operation produces.
type RulesUpdate struct {
	Rules []Rule `json:"rules"`
	// Changed is false for list and for an add that matched an existing rule.
	Changed bool `json:"changed"`
}

// SetRules seeds the registry, for example from session metadata on resume.
// Invalid entries are dropped so a hand-edited file cannot install state the
// tool would reject.
func (a *Agent) SetRules(rules []Rule) {
	if a == nil {
		return
	}
	seeded := normalizeRules(rules)
	a.mu.Lock()
	defer a.mu.Unlock()
	a.rules = seeded
}

// CurrentRules returns a copy of the registry.
func (a *Agent) CurrentRules() []Rule {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return cloneRules(a.rules)
}

func (a *Agent) previewRulesOperation(op RulesOperation) (RulesUpdate, error) {
	a.mu.Lock()
	current := cloneRules(a.rules)
	a.mu.Unlock()
	return applyRulesOperation(current, op, time.Now().UTC())
}

func (a *Agent) commitRulesUpdate(update RulesUpdate) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.rules = cloneRules(update.Rules)
}

// applyRulesOperation validates op against rules and returns the result. Live
// execution and transcript replay share it.
func applyRulesOperation(rules []Rule, op RulesOperation, now time.Time) (RulesUpdate, error) {
	next := cloneRules(rules)
	switch op.Action {
	case "list":
		return RulesUpdate{Rules: next}, nil
	case "add":
		text := strings.TrimSpace(op.Text)
		if text == "" {
			return RulesUpdate{}, fmt.Errorf("rules: text is required for add")
		}
		if strings.ContainsAny(text, "\r\n") {
			return RulesUpdate{}, fmt.Errorf("rules: text must be one line")
		}
		if n := utf8.RuneCountInString(text); n > RuleMaxRunes {
			return RulesUpdate{}, fmt.Errorf("rules: text is %d characters, limit is %d", n, RuleMaxRunes)
		}
		for _, rule := range next {
			if strings.EqualFold(rule.Text, text) {
				return RulesUpdate{Rules: next}, nil
			}
		}
		if len(next) >= RulesMaxCount {
			return RulesUpdate{}, fmt.Errorf("rules: registry is full (%d rules); remove one first", RulesMaxCount)
		}
		next = append(next, Rule{Text: text, Added: now})
		return RulesUpdate{Rules: next, Changed: true}, nil
	case "remove":
		if op.Index < 1 || op.Index > len(next) {
			return RulesUpdate{}, fmt.Errorf("rules: index %d out of range (%d rules)", op.Index, len(next))
		}
		next = append(next[:op.Index-1], next[op.Index:]...)
		if len(next) == 0 {
			next = nil
		}
		return RulesUpdate{Rules: next, Changed: true}, nil
	case "":
		return RulesUpdate{}, fmt.Errorf("rules: action is required")
	default:
		return RulesUpdate{}, fmt.Errorf("rules: unknown action %q", op.Action)
	}
}

// rulesResultText renders the model-visible result of a validated operation.
func rulesResultText(op RulesOperation, update RulesUpdate) string {
	var b strings.Builder
	switch {
	case op.Action == "add" && !update.Changed:
		b.WriteString("Rule already recorded.")
	case op.Action == "add":
		b.WriteString("Rule recorded.")
	case op.Action == "remove":
		b.WriteString("Rule removed.")
	}
	if len(update.Rules) == 0 {
		if b.Len() > 0 {
			b.WriteString(" ")
		}
		b.WriteString("No rules recorded.")
		return b.String()
	}
	if b.Len() > 0 {
		b.WriteString("\n")
	}
	b.WriteString(rulesListing(update.Rules))
	return b.String()
}

func rulesListing(rules []Rule) string {
	lines := make([]string, len(rules))
	for idx, rule := range rules {
		lines[idx] = fmt.Sprintf("%d. %s", idx+1, rule.Text)
	}
	return strings.Join(lines, "\n")
}

// rulesContextHeader opens the rules section of the retained-context message.
const rulesContextHeader = "## Active rules"

// rulesContextBlock renders the registry carried across compaction.
func rulesContextBlock(rules []Rule) string {
	if len(rules) == 0 {
		return ""
	}
	return rulesContextHeader + "\nStanding user instructions; follow them until the user revokes them.\n" + rulesListing(rules)
}

func cloneRules(rules []Rule) []Rule {
	if len(rules) == 0 {
		return nil
	}
	return append([]Rule(nil), rules...)
}

// normalizeRules drops empty, multi-line, over-long, and duplicate rules and
// enforces the count limit.
func normalizeRules(rules []Rule) []Rule {
	var out []Rule
	for _, rule := range rules {
		rule.Text = strings.TrimSpace(rule.Text)
		if rule.Text == "" || strings.ContainsAny(rule.Text, "\r\n") || utf8.RuneCountInString(rule.Text) > RuleMaxRunes {
			continue
		}
		duplicate := false
		for _, kept := range out {
			if strings.EqualFold(kept.Text, rule.Text) {
				duplicate = true
				break
			}
		}
		if duplicate {
			continue
		}
		if len(out) == RulesMaxCount {
			break
		}
		out = append(out, rule)
	}
	return out
}

// RuleList returns the persisted rules, or nil.
func (m *SessionMeta) RuleList() []Rule {
	if m == nil || m.Rules == nil {
		return nil
	}
	return m.Rules.Rules
}

// UpdateRules persists the rules registry as a meta transition and rolls back
// the in-memory value when the write fails. Empty rules clear the field.
func (s *Session) UpdateRules(rules []Rule) error {
	if s == nil {
		return nil
	}
	previous := cloneSessionRules(s.Meta.Rules)
	if len(rules) == 0 {
		s.Meta.Rules = nil
	} else {
		s.Meta.Rules = &SessionRules{Rules: cloneRules(rules), Updated: time.Now().UTC()}
	}
	if err := s.writeLine(sessionLine{Type: "meta", Meta: &s.Meta}); err != nil {
		s.Meta.Rules = previous
		return fmt.Errorf("update rules: %w", err)
	}
	return nil
}

func cloneSessionRules(rules *SessionRules) *SessionRules {
	if rules == nil {
		return nil
	}
	clone := *rules
	clone.Rules = cloneRules(rules.Rules)
	return &clone
}

// rulesAtBranch reconstructs the registry at a fork point, following the same
// rule as planAtBranch: a fork at the end keeps the parent's persisted rules;
// a shorter fork replays successful rules calls inside the prefix only.
//
// messages is the effective transcript unless historical is set, in which case
// it is an older segment and the parent's latest rules never apply. Replay
// starts from the last compaction checkpoint in the prefix, which records the
// registry built by calls that compaction summarized away and by calls in the
// tail it kept. Those tail calls are skipped by ID, which stays correct when a
// branch copies only part of the tail.
func rulesAtBranch(parent SessionMeta, messages []provider.Message, limit int, historical bool) *SessionRules {
	if limit > len(messages) {
		limit = len(messages)
	}
	if limit == len(messages) && !historical {
		return cloneSessionRules(parent.Rules)
	}
	segment := messages[:limit]
	applied := planToolResults(segment)
	var rules []Rule
	var covered map[string]bool
	for idx := len(segment) - 1; idx >= 0; idx-- {
		if seeded, ids, ok := rulesCheckpoint(segment[idx]); ok {
			rules, covered = seeded, ids
			segment = segment[idx+1:]
			break
		}
	}
	for _, message := range segment {
		for _, content := range message.Content {
			call, ok := content.(provider.ToolCallBlock)
			if !ok || call.Name != rulesToolName || !applied[call.ID] || covered[call.ID] {
				continue
			}
			var raw struct {
				Action string `json:"action"`
				Text   string `json:"text"`
				Index  int    `json:"index"`
			}
			if json.Unmarshal(call.Arguments, &raw) != nil {
				continue
			}
			update, err := applyRulesOperation(rules, RulesOperation(raw), message.Time.UTC())
			if err != nil {
				continue
			}
			rules = update.Rules
		}
	}
	if len(rules) == 0 {
		return nil
	}
	return &SessionRules{Rules: rules, Updated: time.Now().UTC()}
}
