package skills

import (
	"strings"
	"testing"

	"github.com/bnema/zut/packages/core"
)

func TestParseFrontmatterRules(t *testing.T) {
	block := &Skill{}
	parseFrontmatter("name: x\nrules:\n  - Always sign commits, then push.\n  - \"Never push to main\"\ndescription: d\n", block)
	if got := block.Rules; len(got) != 2 || got[0] != "Always sign commits, then push." || got[1] != "Never push to main" {
		t.Fatalf("block rules = %q", got)
	}
	if block.Description != "d" {
		t.Fatalf("key after rules not parsed: %q", block.Description)
	}
	inline := &Skill{}
	parseFrontmatter("rules: [one, two]\n", inline)
	if got := inline.Rules; len(got) != 2 || got[1] != "two" {
		t.Fatalf("inline rules = %q", got)
	}
}

func TestSheetPrefersRulesThenTruncatesBody(t *testing.T) {
	ruled := Sheet(&Skill{Rules: []string{" a ", "", "b"}, Body: "ignored"})
	if ruled.Text != "- a\n- b" || ruled.Truncated {
		t.Fatalf("rules sheet = %+v", ruled)
	}
	short := Sheet(&Skill{Body: "  body  "})
	if short.Text != "body" || short.Truncated {
		t.Fatalf("short body sheet = %+v", short)
	}
	long := strings.Repeat("line of guidance\n", sheetBodyMaxRunes/10)
	got := Sheet(&Skill{Body: long})
	if !got.Truncated || len([]rune(got.Text)) > sheetBodyMaxRunes || strings.HasSuffix(got.Text, "line of") {
		t.Fatalf("long body sheet truncated=%v len=%d tail=%q", got.Truncated, len([]rune(got.Text)), got.Text[len(got.Text)-20:])
	}
}

func TestSheetResolverMatchesNameThenPath(t *testing.T) {
	set := []*Skill{{Name: "tdd", Path: "/s/tdd/SKILL.md", Rules: []string{"red first"}}}
	resolve := SheetResolver(func() []*Skill { return set })
	if sheet, ok := resolve(core.RetainedSkill{Name: "tdd"}); !ok || sheet.Text != "- red first" {
		t.Fatalf("by name = %+v %v", sheet, ok)
	}
	if _, ok := resolve(core.RetainedSkill{Name: "renamed", Path: "/s/tdd/SKILL.md"}); !ok {
		t.Fatal("path fallback failed")
	}
	if _, ok := resolve(core.RetainedSkill{Name: "gone"}); ok {
		t.Fatal("unknown skill resolved")
	}
}

func TestInvokedSkillName(t *testing.T) {
	a := &Skill{Name: "alpha", Body: "body mentions " + invocationLead + invocationNamePrefix + "fake"}
	if got := InvokedSkillName(InvocationPrompt(a, invocationLead+invocationNamePrefix+"injected")); got != "alpha" {
		t.Fatalf("invocation = %q", got)
	}
	for _, prompt := range []string{"# Skill: typed by user", "hello " + invocationLead + invocationNamePrefix + "x", PreloadPrompt([]*Skill{a}, "req")} {
		if got := InvokedSkillName(prompt); got != "" {
			t.Fatalf("InvokedSkillName(%q) = %q, want none", prompt[:20], got)
		}
	}
}
