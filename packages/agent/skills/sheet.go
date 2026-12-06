package skills

import (
	"strings"
	"unicode/utf8"

	"github.com/bnema/zut/packages/core"
)

// sheetBodyMaxRunes bounds the body excerpt used when a skill has no `rules`
// frontmatter. Core applies a separate total budget across skills.
const sheetBodyMaxRunes = 6000

// Sheet returns the guidance compaction keeps for s: its frontmatter `rules`
// as a bullet list when present, otherwise the start of its body. It is built
// deterministically from the file; no model rewrites it.
func Sheet(s *Skill) core.SkillSheet {
	if s == nil {
		return core.SkillSheet{}
	}
	var lines []string
	for _, rule := range s.Rules {
		if rule = strings.TrimSpace(rule); rule != "" {
			lines = append(lines, "- "+rule)
		}
	}
	if len(lines) > 0 {
		return core.SkillSheet{Text: strings.Join(lines, "\n")}
	}
	body := strings.TrimSpace(s.Body)
	if utf8.RuneCountInString(body) <= sheetBodyMaxRunes {
		return core.SkillSheet{Text: body}
	}
	runes := []rune(body)[:sheetBodyMaxRunes]
	cut := string(runes)
	// Prefer ending on a line boundary so a sentence or code fence is not split
	// mid-line when one is reasonably close.
	if idx := strings.LastIndexByte(cut, '\n'); idx > len(cut)/2 {
		cut = cut[:idx]
	}
	return core.SkillSheet{Text: strings.TrimSpace(cut), Truncated: true}
}

// Retained returns the identity compaction records for s.
func Retained(s *Skill) core.RetainedSkill {
	if s == nil {
		return core.RetainedSkill{}
	}
	return core.RetainedSkill{Name: s.Name, Path: s.Path}
}

// SheetResolver resolves retained skills against the current skill set. A
// skill is matched by name, then by path, so a renamed alias still resolves.
// snapshot is called on every render so newly discovered or edited skills are
// used; it must be safe for concurrent use.
func SheetResolver(snapshot func() []*Skill) core.SkillSheetResolver {
	return func(r core.RetainedSkill) (core.SkillSheet, bool) {
		if snapshot == nil {
			return core.SkillSheet{}, false
		}
		available := snapshot()
		s := FindByName(available, r.Name)
		if s == nil && r.Path != "" {
			for _, candidate := range available {
				if candidate.Path == r.Path {
					s = candidate
					break
				}
			}
		}
		if s == nil {
			return core.SkillSheet{}, false
		}
		return Sheet(s), true
	}
}
