package core

import (
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bnema/zut/packages/provider"
)

// Retained-skill budgets bound the skills section of the retained-context
// message. Skills over the total budget keep their name and path only.
const (
	retainedSkillsMaxCount    = 16
	retainedSkillsBudgetRunes = 24000
)

// RetainedSkill records a skill used in this session whose guidance must
// survive compaction. Only the identity is stored; the sheet is rebuilt from
// the skill file when compaction renders it, so edits are picked up and
// session metadata stays small.
type RetainedSkill struct {
	Name string    `json:"name"`
	Path string    `json:"path,omitempty"`
	Used time.Time `json:"used"`
	// First is when the session first used the skill. A fork keeps the skill
	// when its transcript reaches that first use, even if it was reused later.
	First time.Time `json:"first,omitzero"`
}

// firstUse returns when s was first used. Entries saved before First existed
// fall back to Used, the earliest use they recorded.
func firstUse(s RetainedSkill) time.Time {
	if s.First.IsZero() {
		return s.Used
	}
	return s.First
}

// validRetainedSkill reports whether s can be rendered and resolved: a
// non-empty, single-line name and a single-line path. A line break would let
// a name or path forge headings inside the retained-context block.
func validRetainedSkill(s RetainedSkill) bool {
	return strings.TrimSpace(s.Name) != "" && !strings.ContainsAny(s.Name+s.Path, "\r\n")
}

// SkillSheet is the guidance shown for a retained skill after compaction:
// the author's rules list, or a truncated body when the skill has none.
type SkillSheet struct {
	Text      string
	Truncated bool
}

// SkillSheetResolver builds the sheet for a retained skill. It returns false
// when the skill can no longer be read; the block then keeps name and path.
type SkillSheetResolver func(RetainedSkill) (SkillSheet, bool)

// RetainSkill records s as used now, replacing an earlier entry with the same
// name. The oldest entries are dropped past retainedSkillsMaxCount.
//
// The host callback runs under skillsPersistMu, so overlapping calls persist
// their snapshots in the order they changed the list.
func (a *Agent) RetainSkill(s RetainedSkill) {
	if a == nil || !validRetainedSkill(s) {
		return
	}
	if s.Used.IsZero() {
		s.Used = time.Now().UTC()
	}
	a.skillsPersistMu.Lock()
	defer a.skillsPersistMu.Unlock()
	a.mu.Lock()
	next := make([]RetainedSkill, 0, len(a.skills)+1)
	for _, existing := range a.skills {
		if existing.Name != s.Name {
			next = append(next, existing)
		} else if first := firstUse(existing); !first.IsZero() {
			s.First = first
		}
	}
	if s.First.IsZero() {
		s.First = s.Used
	}
	next = append(next, s)
	a.skills = boundRetainedSkills(next)
	snapshot := cloneRetainedSkills(a.skills)
	onRetained := a.OnSkillsRetained
	a.mu.Unlock()
	if onRetained != nil {
		onRetained(snapshot)
	}
}

// SetRetainedSkills seeds the retained skills, for example from session
// metadata on resume. It does not fire OnSkillsRetained.
func (a *Agent) SetRetainedSkills(skills []RetainedSkill) {
	if a == nil {
		return
	}
	var valid []RetainedSkill
	for _, s := range skills {
		if validRetainedSkill(s) {
			valid = append(valid, s)
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.skills = boundRetainedSkills(valid)
}

// RetainedSkills returns a copy of the retained skills, oldest first.
func (a *Agent) RetainedSkills() []RetainedSkill {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return cloneRetainedSkills(a.skills)
}

func boundRetainedSkills(skills []RetainedSkill) []RetainedSkill {
	if len(skills) > retainedSkillsMaxCount {
		skills = skills[len(skills)-retainedSkillsMaxCount:]
	}
	return cloneRetainedSkills(skills)
}

func cloneRetainedSkills(skills []RetainedSkill) []RetainedSkill {
	if len(skills) == 0 {
		return nil
	}
	return append([]RetainedSkill(nil), skills...)
}

// skillsContextHeader opens the skills section of the retained-context message.
const skillsContextHeader = "## Active skills"

// skillReloadNote tells the model how to use a sheet. It is always present
// because a sheet is a reminder, never the full skill.
const skillReloadNote = "These skills were loaded earlier in this session and still apply. Before work a skill covers, reload it with the skill tool when its full text is not in context. Do not repeat a skill's one-time actions."

// skillsContextBlock renders retained skills newest first within the budget.
// Skills past the budget, or without a resolvable sheet, keep their name and
// path so the model can reload them.
func skillsContextBlock(skills []RetainedSkill, resolve SkillSheetResolver) string {
	if len(skills) == 0 {
		return ""
	}
	ordered := cloneRetainedSkills(skills)
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].Used.After(ordered[j].Used) })
	var b strings.Builder
	b.WriteString(skillsContextHeader)
	b.WriteString("\n")
	b.WriteString(skillReloadNote)
	remaining := retainedSkillsBudgetRunes
	for _, s := range ordered {
		fmt.Fprintf(&b, "\n\n### %s", s.Name)
		if s.Path != "" {
			fmt.Fprintf(&b, "\nPath: %s", s.Path)
		}
		var sheet SkillSheet
		ok := false
		if resolve != nil {
			sheet, ok = resolve(s)
		}
		text := strings.TrimSpace(sheet.Text)
		size := utf8.RuneCountInString(text)
		if !ok || text == "" || size > remaining {
			b.WriteString("\n(Guidance not shown here; reload the skill before relying on it.)")
			continue
		}
		remaining -= size
		b.WriteString("\n")
		b.WriteString(text)
		if sheet.Truncated {
			b.WriteString("\n(Truncated; reload the skill for the rest.)")
		}
	}
	return b.String()
}

// SkillList returns the persisted retained skills, or nil.
func (m *SessionMeta) SkillList() []RetainedSkill {
	if m == nil {
		return nil
	}
	return m.Skills
}

// UpdateSkills persists the retained skills as a meta transition and rolls
// back the in-memory value when the write fails.
func (s *Session) UpdateSkills(skills []RetainedSkill) error {
	if s == nil {
		return nil
	}
	previous := cloneRetainedSkills(s.Meta.Skills)
	s.Meta.Skills = cloneRetainedSkills(skills)
	if err := s.writeLine(sessionLine{Type: "meta", Meta: &s.Meta}); err != nil {
		s.Meta.Skills = previous
		return fmt.Errorf("update skills: %w", err)
	}
	return nil
}

// skillsAtBranch keeps the parent's retained skills for a fork at the end of
// the effective transcript. Any other fork, including one from an older
// historical segment, keeps only skills first used no later than the last kept
// message, so a branch never inherits guidance its transcript never loaded.
func skillsAtBranch(parent SessionMeta, messages []provider.Message, limit int, historical bool) []RetainedSkill {
	if limit >= len(messages) && !historical {
		return cloneRetainedSkills(parent.Skills)
	}
	limit = min(limit, len(messages))
	if limit <= 0 {
		return nil
	}
	cutoff := messages[limit-1].Time
	if cutoff.IsZero() {
		return nil
	}
	var kept []RetainedSkill
	for _, s := range parent.Skills {
		if !firstUse(s).After(cutoff) {
			kept = append(kept, s)
		}
	}
	return kept
}
