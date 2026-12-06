package core

import (
	"encoding/json"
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
}

// InvokedSkillsMetaKey tags a user message with the skills it expands
// (/skill: invocations and pinned skills) as a JSON list of name and path.
// Core retains them when it appends the message, and fork replay reads them
// back.
const InvokedSkillsMetaKey = "zut_invoked_skills"

// loadedSkillsMetaKey records, on a tool message, the skill each successful
// skill tool call actually loaded, keyed by call ID, with the time it loaded.
// Replay uses it instead of the call arguments, which may name an alias or
// have been rewritten, and dates the use like live retention did.
const loadedSkillsMetaKey = "zut_loaded_skills"

// skillIdentity is the persisted identity of a used skill.
type skillIdentity struct {
	Name string `json:"name"`
	Path string `json:"path,omitempty"`
}

func loadedSkillsMeta(loaded map[string]RetainedSkill) map[string]string {
	if len(loaded) == 0 {
		return nil
	}
	raw, _ := json.Marshal(loaded)
	return map[string]string{loadedSkillsMetaKey: string(raw)}
}

// loadedSkills returns the skills a tool message records as loaded.
func loadedSkills(message provider.Message) map[string]RetainedSkill {
	raw := message.Meta[loadedSkillsMetaKey]
	if message.Role != provider.RoleTool || raw == "" {
		return nil
	}
	var ids map[string]RetainedSkill
	if json.Unmarshal([]byte(raw), &ids) != nil {
		return nil
	}
	return ids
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
		} else if s.Path == "" {
			s.Path = existing.Path
		}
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

// WithInvokedSkills returns meta with the invoked-skills tag set to skills
// (name and path; Used is ignored), copying meta first. Empty skills leave
// meta unchanged. Hosts tag a prompt with it; core retains the skills when it
// appends the message.
func WithInvokedSkills(meta map[string]string, skills []RetainedSkill) map[string]string {
	if len(skills) == 0 {
		return meta
	}
	ids := make([]skillIdentity, 0, len(skills))
	for _, s := range skills {
		ids = append(ids, skillIdentity{Name: s.Name, Path: s.Path})
	}
	raw, _ := json.Marshal(ids)
	out := make(map[string]string, len(meta)+1)
	for k, v := range meta {
		out[k] = v
	}
	out[InvokedSkillsMetaKey] = string(raw)
	return out
}

// invokedSkills returns the skills a user message expands, from its tag.
func invokedSkills(message provider.Message) []skillIdentity {
	raw := message.Meta[InvokedSkillsMetaKey]
	if message.Role != provider.RoleUser || raw == "" {
		return nil
	}
	var ids []skillIdentity
	if json.Unmarshal([]byte(raw), &ids) != nil {
		return nil
	}
	return ids
}

// retainInvokedSkills records the skills an appended user message expands.
// It runs where the message is appended, before the next provider request,
// so the record matches the transcript even if the session closes next.
func (a *Agent) retainInvokedSkills(message provider.Message) {
	for _, s := range invokedSkills(message) {
		a.RetainSkill(RetainedSkill{Name: s.Name, Path: s.Path, Used: message.Time.UTC()})
	}
}

// skillsAtBranch keeps the parent's retained skills for a fork at the end of
// the effective transcript. Any other fork, including one from an older
// historical segment, replays the prefix like rulesAtBranch: it starts from
// the last compaction checkpoint, skips rows that checkpoint covers, then
// applies tagged user messages and the skills tool messages record as loaded,
// in transcript order, with the same replace-and-bound rule as RetainSkill.
func skillsAtBranch(parent SessionMeta, messages []provider.Message, limit int, historical bool) []RetainedSkill {
	if limit >= len(messages) && !historical {
		return cloneRetainedSkills(parent.Skills)
	}
	segment := messages[:max(0, min(limit, len(messages)))]
	var skills []RetainedSkill
	add := func(id skillIdentity, used time.Time) {
		s := RetainedSkill{Name: id.Name, Path: id.Path, Used: used.UTC()}
		if !validRetainedSkill(s) {
			return
		}
		next := make([]RetainedSkill, 0, len(skills)+1)
		for _, existing := range skills {
			if existing.Name != s.Name {
				next = append(next, existing)
			} else if s.Path == "" {
				s.Path = existing.Path
			}
		}
		skills = boundRetainedSkills(append(next, s))
	}
	for idx := len(segment) - 1; idx >= 0; idx-- {
		if seeded, ok := skillsCheckpoint(segment[idx]); ok {
			skills = seeded
			segment = segment[idx+1:]
			break
		}
	}
	for idx, message := range segment {
		if coveredByCheckpoint(message) {
			continue
		}
		for _, s := range invokedSkills(message) {
			add(s, message.Time)
		}
		if message.Role != provider.RoleAssistant || idx+1 >= len(segment) {
			continue
		}
		loaded := loadedSkills(segment[idx+1])
		succeeded := succeededCalls(segment, idx)
		for _, content := range message.Content {
			call, ok := content.(provider.ToolCallBlock)
			if !ok || !succeeded[call.ID] {
				continue
			}
			if s, found := loaded[call.ID]; found {
				used := s.Used
				if used.IsZero() {
					used = segment[idx+1].Time
				}
				add(skillIdentity{Name: s.Name, Path: s.Path}, used)
			}
		}
	}
	return skills
}
