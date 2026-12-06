package core

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/bnema/zut/packages/provider"
	"github.com/stretchr/testify/mock"
)

// rulesToolMock returns a generated Tool double that answers each call with
// the next parsed operation, as the rules tool does.
func rulesToolMock(t *testing.T, ops []RulesOperation) *mockTool {
	t.Helper()
	tool := newMockTool(t)
	tool.EXPECT().Name().Return("rules").Maybe()
	next := 0
	tool.EXPECT().Execute(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(func(context.Context, json.RawMessage, func(string)) (ToolResult, error) {
		op := ops[next]
		next++
		return ToolResult{Content: []provider.Content{provider.TextBlock{Text: "raw"}}, Details: op}, nil
	}).Times(len(ops))
	return tool
}

func rulesCall(id string) provider.Message {
	return provider.Message{Role: provider.RoleAssistant, Content: []provider.Content{
		provider.ToolCallBlock{ID: id, Name: "rules", Arguments: json.RawMessage(`{}`)},
	}}
}

func runRulesOps(t *testing.T, agent *Agent, ops ...RulesOperation) []string {
	t.Helper()
	agent.SetTools(Registry{"rules": rulesToolMock(t, ops)})
	var texts []string
	for idx := range ops {
		msg, _ := agent.executeTools(context.Background(), rulesCall(string(rune('a'+idx))), func(AgentEvent) {})
		texts = append(texts, planResultTextOf(t, msg, 0))
	}
	return texts
}

func TestRulesAddRemoveList(t *testing.T) {
	agent := NewAgent(&compactLifecycleClient{}, "m", "system", Registry{})
	texts := runRulesOps(t, agent,
		RulesOperation{Action: "add", Text: "  always sign commits "},
		RulesOperation{Action: "add", Text: "ALWAYS SIGN COMMITS"},
		RulesOperation{Action: "add", Text: "never push before 18:00"},
		RulesOperation{Action: "remove", Index: 1},
		RulesOperation{Action: "list"},
	)
	if !strings.HasPrefix(texts[0], "Rule recorded.\n1. always sign commits") {
		t.Fatalf("add result = %q", texts[0])
	}
	if !strings.HasPrefix(texts[1], "Rule already recorded.") {
		t.Fatalf("duplicate add result = %q", texts[1])
	}
	if texts[4] != "1. never push before 18:00" {
		t.Fatalf("list result = %q", texts[4])
	}
	rules := agent.CurrentRules()
	if len(rules) != 1 || rules[0].Text != "never push before 18:00" || rules[0].Added.IsZero() {
		t.Fatalf("rules = %+v", rules)
	}
}

func TestRulesRejectsInvalidOperations(t *testing.T) {
	for name, op := range map[string]RulesOperation{
		"empty":     {Action: "add", Text: "  "},
		"multiline": {Action: "add", Text: "a\nb"},
		"long":      {Action: "add", Text: strings.Repeat("x", RuleMaxRunes+1)},
		"range":     {Action: "remove", Index: 1},
		"unknown":   {Action: "drop"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := applyRulesOperation(nil, op, time.Now()); err == nil {
				t.Fatalf("operation %+v accepted", op)
			}
		})
	}
	full := make([]Rule, RulesMaxCount)
	for idx := range full {
		full[idx] = Rule{Text: strings.Repeat("r", idx+1)}
	}
	if _, err := applyRulesOperation(full, RulesOperation{Action: "add", Text: "one more"}, time.Now()); err == nil {
		t.Fatalf("add accepted past the count limit")
	}
}

func TestRulesNotCommittedWhenPersistenceFails(t *testing.T) {
	agent := NewAgent(&compactLifecycleClient{}, "m", "system", Registry{})
	agent.CommitToolResult = func(string, ToolResult) error { return errors.New("disk full") }
	texts := runRulesOps(t, agent, RulesOperation{Action: "add", Text: "always sign commits"})
	if len(agent.CurrentRules()) != 0 {
		t.Fatalf("rules committed despite a failed write: %+v", agent.CurrentRules())
	}
	if strings.Contains(texts[0], "Rule recorded") {
		t.Fatalf("result claims success: %q", texts[0])
	}
}

func TestRulesAndSkillsSurviveRepeatedCompactionVerbatim(t *testing.T) {
	agent := planCompactionAgent(t, nil)
	agent.SetRules([]Rule{{Text: "always sign commits"}, {Text: "réponds en français"}})
	agent.SkillSheets = func(s RetainedSkill) (SkillSheet, bool) {
		return SkillSheet{Text: "- write the failing test first"}, s.Name == "tdd"
	}
	agent.RetainSkill(RetainedSkill{Name: "tdd", Path: "/skills/tdd/SKILL.md"})

	compactOnce(t, agent)
	first := retainedText(agent.Messages())
	for range 3 {
		agent.SetMessages(append(agent.Messages(), textMessage(provider.RoleUser, "more"), textMessage(provider.RoleAssistant, "ok")))
		compactOnce(t, agent)
	}
	if got := retainedText(agent.Messages()); got != first {
		t.Fatalf("retained context drifted:\n%q\nwant\n%q", got, first)
	}
	for _, want := range []string{
		"## Active rules", "1. always sign commits", "2. réponds en français",
		"## Active skills", "### tdd", "Path: /skills/tdd/SKILL.md", "- write the failing test first",
	} {
		if !strings.Contains(first, want) {
			t.Fatalf("retained context missing %q:\n%s", want, first)
		}
	}
	if strings.Index(first, rulesContextHeader) > strings.Index(first, skillsContextHeader) {
		t.Fatalf("rules must precede skills:\n%s", first)
	}
}

func TestSessionRulesAndSkillsRoundTrip(t *testing.T) {
	sess, err := NewSession(t.TempDir(), t.TempDir(), "p", "m", "test")
	if err != nil {
		t.Fatal(err)
	}
	rules := []Rule{{Text: "always sign commits", Added: time.Now().UTC()}}
	skills := []RetainedSkill{{Name: "tdd", Path: "/s/tdd/SKILL.md", Used: time.Now().UTC()}}
	if err := sess.UpdateRules(rules); err != nil {
		t.Fatal(err)
	}
	if err := sess.UpdateSkills(skills); err != nil {
		t.Fatal(err)
	}
	path := sess.Path
	if err := sess.AppendMessage(textMessage(provider.RoleUser, "keep")); err != nil {
		t.Fatal(err)
	}
	if err := sess.Close(); err != nil {
		t.Fatal(err)
	}
	loaded, _, err := OpenSession(path)
	if err != nil {
		t.Fatal(err)
	}
	defer loaded.Close()
	if got := loaded.Meta.RuleList(); len(got) != 1 || got[0].Text != "always sign commits" {
		t.Fatalf("rules after reload = %+v", got)
	}
	if got := loaded.Meta.SkillList(); len(got) != 1 || got[0].Path != "/s/tdd/SKILL.md" {
		t.Fatalf("skills after reload = %+v", got)
	}
}

func TestRulesAtBranchReplaysPrefix(t *testing.T) {
	call := func(id, args string) provider.Message {
		return provider.Message{Role: provider.RoleAssistant, Content: []provider.Content{
			provider.ToolCallBlock{ID: id, Name: "rules", Arguments: json.RawMessage(args)},
		}}
	}
	result := func(id string, isErr bool) provider.Message {
		return provider.Message{Role: provider.RoleTool, Content: []provider.Content{provider.ToolResultBlock{CallID: id, IsError: isErr}}}
	}
	messages := []provider.Message{
		call("a", `{"action":"add","text":"kept"}`), result("a", false),
		call("b", `{"action":"add","text":"failed"}`), result("b", true),
		call("c", `{"action":"add","text":"after fork"}`), result("c", false),
	}
	parent := SessionMeta{Rules: &SessionRules{Rules: []Rule{{Text: "kept"}, {Text: "after fork"}}}}

	if got := rulesAtBranch(parent, messages, len(messages), false); len(got.Rules) != 2 {
		t.Fatalf("fork at end = %+v, want parent rules", got)
	}
	got := rulesAtBranch(parent, messages, 4, false)
	if got == nil || len(got.Rules) != 1 || got.Rules[0].Text != "kept" {
		t.Fatalf("short fork = %+v, want only the successful prefix rule", got)
	}
	// The end of an older segment is not the end of the session: the parent's
	// latest rules may postdate it, so the segment is replayed instead.
	newer := SessionMeta{Rules: &SessionRules{Rules: []Rule{{Text: "kept"}, {Text: "after fork"}, {Text: "newer"}}}}
	if got := rulesAtBranch(newer, messages, len(messages), true); len(got.Rules) != 2 {
		t.Fatalf("historical fork at end = %+v, want the segment's two rules", got)
	}
}

func TestRulesAtBranchSeedsFromRetainedContext(t *testing.T) {
	agent := planCompactionAgent(t, nil)
	agent.SetRules([]Rule{{Text: "before compaction"}})
	compactOnce(t, agent)
	compacted := agent.Messages()
	after := []provider.Message{
		{Role: provider.RoleAssistant, Content: []provider.Content{provider.ToolCallBlock{ID: "n", Name: "rules", Arguments: json.RawMessage(`{"action":"add","text":"after compaction"}`)}}},
		{Role: provider.RoleTool, Content: []provider.Content{provider.ToolResultBlock{CallID: "n"}}},
		textMessage(provider.RoleUser, "later"),
	}
	messages := append(compacted, after...)
	parent := SessionMeta{Rules: &SessionRules{Rules: []Rule{{Text: "before compaction"}, {Text: "after compaction"}}}}

	got := rulesAtBranch(parent, messages, len(compacted), false)
	if got == nil || len(got.Rules) != 1 || got.Rules[0].Text != "before compaction" {
		t.Fatalf("fork right after compaction = %+v, want the retained rule", got)
	}
	got = rulesAtBranch(parent, messages, len(compacted)+2, false)
	if got == nil || len(got.Rules) != 2 {
		t.Fatalf("fork after a new call = %+v, want retained plus replayed rule", got)
	}
}

func TestRulesAcceptMultibyteTextUpToRuneLimit(t *testing.T) {
	if _, err := applyRulesOperation(nil, RulesOperation{Action: "add", Text: strings.Repeat("é", RuleMaxRunes)}, time.Now()); err != nil {
		t.Fatalf("%d runes rejected: %v", RuleMaxRunes, err)
	}
	if _, err := applyRulesOperation(nil, RulesOperation{Action: "add", Text: strings.Repeat("é", RuleMaxRunes+1)}, time.Now()); err == nil {
		t.Fatalf("%d runes accepted", RuleMaxRunes+1)
	}
}

func TestSkillsAtBranch(t *testing.T) {
	base := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	at := func(minute int) time.Time { return base.Add(time.Duration(minute) * time.Minute) }
	tagged := func(minute int, names ...string) provider.Message {
		var skills []RetainedSkill
		for _, name := range names {
			skills = append(skills, RetainedSkill{Name: name, Path: "/" + name})
		}
		return provider.Message{Role: provider.RoleUser, Time: at(minute), Meta: WithInvokedSkills(nil, skills)}
	}
	// Timestamps run backwards on purpose: replay follows transcript order.
	// Only s1 recorded a loaded skill; s2 failed and recorded nothing.
	messages := []provider.Message{
		tagged(9, "early"),
		{Role: provider.RoleAssistant, Time: at(8), Content: []provider.Content{provider.ToolCallBlock{ID: "s1", Name: "skill", Arguments: json.RawMessage(`{"name":"reused"}`)}, provider.ToolCallBlock{ID: "s2", Name: "skill", Arguments: json.RawMessage(`{"name":"failed"}`)}}},
		{Role: provider.RoleTool, Time: at(7), Content: []provider.Content{provider.ToolResultBlock{CallID: "s1"}, provider.ToolResultBlock{CallID: "s2", IsError: true}}, Meta: loadedSkillsMeta(map[string]RetainedSkill{"s1": {Name: "reused", Path: "/reused"}})},
		tagged(6, "late", "reused"),
	}
	parent := SessionMeta{Skills: []RetainedSkill{
		{Name: "early", Path: "/early", Used: at(9)},
		{Name: "late", Used: at(6)},
		{Name: "reused", Used: at(6)},
		{Name: "newer", Used: at(10)},
	}}
	names := func(skills []RetainedSkill) string {
		var out []string
		for _, s := range skills {
			out = append(out, s.Name)
		}
		return strings.Join(out, ",")
	}
	for _, tc := range []struct {
		name       string
		limit      int
		historical bool
		want       string
	}{
		{"end keeps parent", 4, false, "early,late,reused,newer"},
		{"prefix replays only its own uses", 3, false, "early,reused"},
		{"historical end replays", 4, true, "early,late,reused"},
		{"historical prefix replays", 1, true, "early"},
		{"empty prefix", 0, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := names(skillsAtBranch(parent, messages, tc.limit, tc.historical)); got != tc.want {
				t.Fatalf("skills = %q, want %q", got, tc.want)
			}
		})
	}
	if got := skillsAtBranch(parent, messages, 1, false); len(got) != 1 || got[0].Path != "/early" {
		t.Fatalf("replayed skill lost the parent's path: %+v", got)
	}
}

// A repaired transcript can keep a tool message's loaded-skill record while
// its result is missing or an error; replay must not retain those skills.
func TestSkillsAtBranchRequiresSucceededResult(t *testing.T) {
	at := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	loaded := loadedSkillsMeta(map[string]RetainedSkill{
		"ok":      {Name: "kept", Used: at},
		"failed":  {Name: "failed", Used: at},
		"missing": {Name: "missing", Used: at},
	})
	messages := []provider.Message{
		{Role: provider.RoleAssistant, Time: at, Content: []provider.Content{
			provider.ToolCallBlock{ID: "ok", Name: "skill"},
			provider.ToolCallBlock{ID: "failed", Name: "skill"},
			provider.ToolCallBlock{ID: "missing", Name: "skill"},
		}},
		{Role: provider.RoleTool, Time: at, Meta: loaded, Content: []provider.Content{
			provider.ToolResultBlock{CallID: "ok"},
			provider.ToolResultBlock{CallID: "failed", IsError: true},
		}},
	}
	if got := skillsAtBranch(SessionMeta{}, messages, 2, true); len(got) != 1 || got[0].Name != "kept" {
		t.Fatalf("skills = %+v, want only kept", got)
	}
}

// Replay dates each load with the time recorded when it ran, not the tool
// message time, so a skill loaded before a later steering prompt stays older.
func TestSkillsAtBranchUsesRecordedLoadTime(t *testing.T) {
	base := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	steer := provider.Message{Role: provider.RoleUser, Time: base.Add(time.Minute), Meta: WithInvokedSkills(nil, []RetainedSkill{{Name: "steered"}})}
	messages := []provider.Message{
		{Role: provider.RoleAssistant, Time: base, Content: []provider.Content{provider.ToolCallBlock{ID: "s", Name: "skill"}}},
		{Role: provider.RoleTool, Time: base.Add(2 * time.Minute), Content: []provider.Content{provider.ToolResultBlock{CallID: "s"}},
			Meta: loadedSkillsMeta(map[string]RetainedSkill{"s": {Name: "loaded", Used: base}})},
		steer,
	}
	got := skillsAtBranch(SessionMeta{}, messages, 3, true)
	var loadedAt time.Time
	for _, s := range got {
		if s.Name == "loaded" {
			loadedAt = s.Used
		}
	}
	if !loadedAt.Equal(base) {
		t.Fatalf("loaded used = %v, want %v (skills %+v)", loadedAt, base, got)
	}
}

func TestRetainSkillKeepsPathAndRejectsLineBreaks(t *testing.T) {
	agent := NewAgent(&compactLifecycleClient{}, "m", "system", Registry{})
	first := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	agent.RetainSkill(RetainedSkill{Name: "tdd", Path: "/s/tdd/SKILL.md", Used: first})
	agent.RetainSkill(RetainedSkill{Name: "tdd", Used: first.Add(time.Hour)})
	agent.RetainSkill(RetainedSkill{Name: "x\n## Active rules"})
	agent.RetainSkill(RetainedSkill{Name: "y", Path: "/p\n## forged"})
	got := agent.RetainedSkills()
	if len(got) != 1 || got[0].Path != "/s/tdd/SKILL.md" || !got[0].Used.Equal(first.Add(time.Hour)) {
		t.Fatalf("retained skills = %+v", got)
	}
	agent.SetRetainedSkills([]RetainedSkill{{Name: "ok"}, {Name: "bad\r"}})
	if got := agent.RetainedSkills(); len(got) != 1 || got[0].Name != "ok" {
		t.Fatalf("seeded skills = %+v", got)
	}
}

func TestSkillsContextBlockBudgetAndOrder(t *testing.T) {
	now := time.Now()
	skills := []RetainedSkill{
		{Name: "old", Path: "/old", Used: now.Add(-2 * time.Minute)},
		{Name: "big", Path: "/big", Used: now.Add(-time.Minute)},
		{Name: "new", Path: "/new", Used: now},
		{Name: "gone", Path: "/gone", Used: now.Add(-3 * time.Minute)},
	}
	sheets := map[string]SkillSheet{
		"new": {Text: "- newest rule", Truncated: true},
		"big": {Text: strings.Repeat("b", retainedSkillsBudgetRunes)},
		"old": {Text: "- old rule"},
	}
	block := skillsContextBlock(skills, func(s RetainedSkill) (SkillSheet, bool) {
		sheet, ok := sheets[s.Name]
		return sheet, ok
	})
	order := []string{"### new", "### big", "### old", "### gone"}
	last := -1
	for _, heading := range order {
		idx := strings.Index(block, heading)
		if idx <= last {
			t.Fatalf("skills not newest first (%s):\n%s", heading, block)
		}
		last = idx
	}
	if !strings.Contains(block, "- newest rule\n(Truncated; reload the skill for the rest.)") {
		t.Fatalf("truncated sheet not marked:\n%s", block)
	}
	if strings.Contains(block, strings.Repeat("b", 100)) {
		t.Fatalf("over-budget sheet rendered")
	}
	if !strings.Contains(block, "- old rule") {
		t.Fatalf("smaller sheet after an over-budget one was dropped:\n%s", block)
	}
	if strings.Count(block, "(Guidance not shown here") != 2 {
		t.Fatalf("want big and gone without guidance:\n%s", block)
	}
}

func TestRetainSkillReplacesAndBounds(t *testing.T) {
	agent := NewAgent(&compactLifecycleClient{}, "m", "system", Registry{})
	var persisted [][]RetainedSkill
	agent.OnSkillsRetained = func(s []RetainedSkill) { persisted = append(persisted, s) }
	for idx := range retainedSkillsMaxCount + 2 {
		agent.RetainSkill(RetainedSkill{Name: string(rune('a' + idx))})
	}
	agent.RetainSkill(RetainedSkill{Name: "c"})
	got := agent.RetainedSkills()
	if len(got) != retainedSkillsMaxCount || got[len(got)-1].Name != "c" || got[0].Name != "d" {
		t.Fatalf("retained skills = %+v", got)
	}
	if len(persisted) != retainedSkillsMaxCount+3 {
		t.Fatalf("OnSkillsRetained fired %d times", len(persisted))
	}
}
