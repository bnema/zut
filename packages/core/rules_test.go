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

// A rules call kept in the verbatim tail is already part of the checkpoint;
// replaying it again would remove a second rule.
func TestRulesAtBranchSkipsCallsInKeptTail(t *testing.T) {
	agent := NewAgent(&compactLifecycleClient{}, "m", "system", Registry{})
	agent.SetRules([]Rule{{Text: "B"}})
	agent.SetMessages([]provider.Message{
		textMessage(provider.RoleUser, "start"),
		{Role: provider.RoleAssistant, Content: []provider.Content{provider.ToolCallBlock{ID: "rm", Name: "rules", Arguments: json.RawMessage(`{"action":"remove","index":1}`)}}},
		{Role: provider.RoleTool, Content: []provider.Content{provider.ToolResultBlock{CallID: "rm"}}},
	})
	if _, err := agent.Compact(context.Background(), 2, nil); err != nil {
		t.Fatal(err)
	}
	messages := agent.Messages()
	if got := rulesAtBranch(SessionMeta{}, messages, len(messages)-1, false); got == nil || len(got.Rules) != 1 || got.Rules[0].Text != "B" {
		t.Fatalf("fork inside kept tail = %+v, want [B]", got)
	}

	// An empty registry still checkpoints, so older calls are not replayed.
	empty := NewAgent(&compactLifecycleClient{}, "m", "system", Registry{})
	empty.SetMessages([]provider.Message{
		{Role: provider.RoleAssistant, Content: []provider.Content{provider.ToolCallBlock{ID: "a", Name: "rules", Arguments: json.RawMessage(`{"action":"add","text":"gone"}`)}}},
		{Role: provider.RoleTool, Content: []provider.Content{provider.ToolResultBlock{CallID: "a"}}},
		textMessage(provider.RoleUser, "later"),
	})
	if _, err := empty.Compact(context.Background(), 0, nil); err != nil {
		t.Fatal(err)
	}
	prefix := append(empty.Messages(), textMessage(provider.RoleUser, "more"))
	if got := rulesAtBranch(SessionMeta{}, prefix, len(prefix)-1, false); got != nil {
		t.Fatalf("empty checkpoint replaced by replay: %+v", got)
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
	messages := []provider.Message{
		{Role: provider.RoleUser, Time: at(0)},
		{Role: provider.RoleAssistant, Time: at(2)},
		{Role: provider.RoleUser, Time: at(4)},
	}
	parent := SessionMeta{Skills: []RetainedSkill{
		{Name: "early", Used: at(1)},
		{Name: "reused", First: at(1), Used: at(5)},
		{Name: "late", Used: at(3)},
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
		{"end keeps parent", 3, false, "early,reused,late,newer"},
		{"prefix keeps first uses before cutoff", 2, false, "early,reused"},
		{"historical end uses cutoff", 3, true, "early,reused,late"},
		{"historical prefix uses cutoff", 2, true, "early,reused"},
		{"empty prefix", 0, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := names(skillsAtBranch(parent, messages, tc.limit, tc.historical)); got != tc.want {
				t.Fatalf("skills = %q, want %q", got, tc.want)
			}
		})
	}
	undated := []provider.Message{{Role: provider.RoleUser}, {Role: provider.RoleUser}}
	if got := skillsAtBranch(parent, undated, 1, false); got != nil {
		t.Fatalf("undated cutoff kept %+v", got)
	}
}

func TestRetainSkillKeepsLegacyUseAsFirst(t *testing.T) {
	agent := NewAgent(&compactLifecycleClient{}, "m", "system", Registry{})
	legacy := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	agent.SetRetainedSkills([]RetainedSkill{{Name: "tdd", Used: legacy}})
	agent.RetainSkill(RetainedSkill{Name: "tdd", Used: legacy.Add(time.Hour)})
	if got := agent.RetainedSkills(); len(got) != 1 || !got[0].First.Equal(legacy) {
		t.Fatalf("retained = %+v, want First from the legacy Used", got)
	}
}

func TestRetainSkillKeepsFirstUseAndRejectsLineBreaks(t *testing.T) {
	agent := NewAgent(&compactLifecycleClient{}, "m", "system", Registry{})
	first := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	agent.RetainSkill(RetainedSkill{Name: "tdd", Used: first})
	agent.RetainSkill(RetainedSkill{Name: "tdd", Used: first.Add(time.Hour)})
	agent.RetainSkill(RetainedSkill{Name: "x\n## Active rules"})
	agent.RetainSkill(RetainedSkill{Name: "y", Path: "/p\n## forged"})
	got := agent.RetainedSkills()
	if len(got) != 1 || !got[0].First.Equal(first) || !got[0].Used.Equal(first.Add(time.Hour)) {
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
