package core

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/bnema/zut/packages/provider"
	"github.com/stretchr/testify/mock"
)

func rulesCallPair(id, args string) []provider.Message {
	return []provider.Message{
		{Role: provider.RoleAssistant, Content: []provider.Content{provider.ToolCallBlock{ID: id, Name: "rules", Arguments: json.RawMessage(args)}}},
		{Role: provider.RoleTool, Content: []provider.Content{provider.ToolResultBlock{CallID: id, Content: []provider.Content{provider.TextBlock{Text: "ok"}}}}},
	}
}

// skillCallPair is a successful skill call whose tool message records the
// loaded skill, as executeTools writes it.
func skillCallPair(id, name string) []provider.Message {
	return []provider.Message{
		{Role: provider.RoleAssistant, Content: []provider.Content{provider.ToolCallBlock{ID: id, Name: "skill", Arguments: json.RawMessage(`{"name":"` + name + `"}`)}}},
		{Role: provider.RoleTool, Content: []provider.Content{provider.ToolResultBlock{CallID: id, Content: []provider.Content{provider.TextBlock{Text: "body"}}}},
			Meta: loadedSkillsMeta(map[string]RetainedSkill{id: {Name: name, Path: "/s/" + name}})},
	}
}

func skillNames(skills []RetainedSkill) []string {
	var out []string
	for _, s := range skills {
		out = append(out, s.Name)
	}
	return out
}

func ruleTexts(rules *SessionRules) []string {
	if rules == nil {
		return nil
	}
	var out []string
	for _, rule := range rules.Rules {
		out = append(out, rule.Text)
	}
	return out
}

// persistCompacted writes messages to a fresh session as one compaction row
// and returns its path.
func persistCompacted(t *testing.T, root string, meta func(*Session), messages []provider.Message) string {
	t.Helper()
	sess, err := NewSession(root, "/project", "p", "m", "test")
	if err != nil {
		t.Fatal(err)
	}
	if meta != nil {
		meta(sess)
	}
	if err := sess.AppendCompaction(messages); err != nil {
		t.Fatal(err)
	}
	path := sess.Path
	if err := sess.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func branchRules(t *testing.T, parent, root string, upTo int) (string, []string) {
	t.Helper()
	path, err := BranchSession(parent, root, "/project", "test", upTo)
	if err != nil {
		t.Fatal(err)
	}
	branch, _, err := OpenSession(path)
	if err != nil {
		t.Fatal(err)
	}
	texts := ruleTexts(branch.Meta.Rules)
	if err := branch.Close(); err != nil {
		t.Fatal(err)
	}
	return path, texts
}

// A rules removal kept in the compaction tail is already in the checkpoint.
// A fork inside that tail, and a second fork from a child that adds a rule,
// must neither replay the removal nor skip the child's call.
func TestPersistedForksKeepRulesAcrossKeptTail(t *testing.T) {
	agent := NewAgent(&compactLifecycleClient{}, "m", "system", Registry{})
	agent.SetRules([]Rule{{Text: "B"}})
	messages := []provider.Message{textMessage(provider.RoleUser, "start")}
	messages = append(messages, rulesCallPair("rm", `{"action":"remove","index":1}`)...)
	messages = append(messages, textMessage(provider.RoleAssistant, "removed A"))
	agent.SetMessages(messages)
	if _, err := agent.Compact(context.Background(), 3, nil); err != nil {
		t.Fatal(err)
	}
	compacted := agent.Messages()
	root := t.TempDir()
	parent := persistCompacted(t, root, func(s *Session) {
		if err := s.UpdateRules([]Rule{{Text: "B"}}); err != nil {
			t.Fatal(err)
		}
	}, compacted)

	// Fork after the kept call and result, before the final message.
	upTo := len(compacted) - 1
	child, got := branchRules(t, parent, root, upTo)
	if len(got) != 1 || got[0] != "B" {
		t.Fatalf("fork inside kept tail = %v, want [B]", got)
	}

	// The child adds a rule, then a second fork cuts before its last row.
	childSess, childMessages, err := OpenSession(child)
	if err != nil {
		t.Fatal(err)
	}
	// The provider reuses the call ID kept in the parent's tail.
	for _, m := range append(rulesCallPair("rm", `{"action":"add","text":"C"}`), textMessage(provider.RoleUser, "later")) {
		if err := childSess.AppendMessage(m); err != nil {
			t.Fatal(err)
		}
	}
	if err := childSess.UpdateRules([]Rule{{Text: "B"}, {Text: "C"}}); err != nil {
		t.Fatal(err)
	}
	if err := childSess.Close(); err != nil {
		t.Fatal(err)
	}
	if _, got := branchRules(t, child, root, len(childMessages)+2); len(got) != 2 || got[1] != "C" {
		t.Fatalf("second-generation fork = %v, want [B C]", got)
	}
}

// A session compacted twice, persisted and imported keeps exact rules and
// skills on historical forks of every era, even when a later call reuses a
// call ID kept in an earlier compaction tail.
func TestImportedSessionHistoricalForksAfterRepeatedCompactions(t *testing.T) {
	ctx := context.Background()
	agent := NewAgent(&compactLifecycleClient{}, "m", "system", Registry{})
	era0 := []provider.Message{textMessage(provider.RoleUser, "start")}
	era0 = append(era0, rulesCallPair("a1", `{"action":"add","text":"A"}`)...)
	era0 = append(era0, rulesCallPair("a2", `{"action":"add","text":"B"}`)...)
	era0 = append(era0, rulesCallPair("r1", `{"action":"remove","index":1}`)...)
	era0 = append(era0, skillCallPair("k1", "go")...)
	era0 = append(era0, textMessage(provider.RoleAssistant, "done"))
	agent.SetMessages(era0)
	agent.SetRules([]Rule{{Text: "B"}})
	agent.SetRetainedSkills([]RetainedSkill{{Name: "go", Path: "/s/go"}})
	// The first compaction keeps the remove call, the skill call, their
	// results and the answer; replaying the remove again would drop B.
	if _, err := agent.Compact(ctx, 5, nil); err != nil {
		t.Fatal(err)
	}
	compacted1 := agent.Messages()

	// Era 1 adds a rule with the call ID used in era 0 and loads a skill.
	added := append(rulesCallPair("r1", `{"action":"add","text":"C"}`), skillCallPair("k2", "tdd")...)
	added = append(added, textMessage(provider.RoleUser, "next"))
	agent.SetMessages(append(append([]provider.Message(nil), compacted1...), added...))
	agent.SetRules([]Rule{{Text: "B"}, {Text: "C"}})
	agent.SetRetainedSkills([]RetainedSkill{{Name: "go", Path: "/s/go"}, {Name: "tdd", Path: "/s/tdd"}})
	if _, err := agent.Compact(ctx, 1, nil); err != nil {
		t.Fatal(err)
	}
	compacted2 := agent.Messages()

	root, cwd := t.TempDir(), "/project"
	sess, err := NewSession(root, cwd, "p", "m", "test")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range era0 {
		if err := sess.AppendMessage(m); err != nil {
			t.Fatal(err)
		}
	}
	if err := sess.AppendCompaction(compacted1); err != nil {
		t.Fatal(err)
	}
	for _, m := range added {
		if err := sess.AppendMessage(m); err != nil {
			t.Fatal(err)
		}
	}
	if err := sess.AppendCompaction(compacted2); err != nil {
		t.Fatal(err)
	}
	if err := sess.UpdateRules(agent.CurrentRules()); err != nil {
		t.Fatal(err)
	}
	if err := sess.UpdateSkills(agent.RetainedSkills()); err != nil {
		t.Fatal(err)
	}
	if err := sess.Close(); err != nil {
		t.Fatal(err)
	}
	imported, err := ImportSession(sess.Path, t.TempDir(), cwd, "test")
	if err != nil {
		t.Fatal(err)
	}
	history, err := ReadSessionHistory(imported)
	if err != nil {
		t.Fatal(err)
	}
	if len(history.Segments) != 3 {
		t.Fatalf("segments = %d, want 3", len(history.Segments))
	}

	fork := func(segment, upTo int) ([]string, []string) {
		t.Helper()
		path, err := BranchSessionChecked(ctx, imported, root, cwd, "test", upTo, true, &segment, nil)
		if err != nil {
			t.Fatal(err)
		}
		branch, _, err := OpenSession(path)
		if err != nil {
			t.Fatal(err)
		}
		defer branch.Close()
		return ruleTexts(branch.Meta.Rules), skillNames(branch.Meta.Skills)
	}
	era1 := history.Segments[1].Messages
	firstAdded := len(era1) - len(added)
	for _, tc := range []struct {
		name    string
		segment int
		upTo    int
		rules   string
		skills  string
	}{
		{"era 0 replays its calls", 0, len(era0), "B", "go"},
		{"era 0 before the remove", 0, 5, "A,B", ""},
		{"era 0 before the skill call", 0, 7, "B", ""},
		{"era 1 inside the covered tail", 1, firstAdded - 1, "B", "go"},
		{"era 1 after the reused call ID", 1, firstAdded + 2, "B,C", "go"},
		{"era 1 end", 1, len(era1), "B,C", "go,tdd"},
		{"era 2 end", 2, len(history.Segments[2].Messages), "B,C", "go,tdd"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rules, skills := fork(tc.segment, tc.upTo)
			if got := strings.Join(rules, ","); got != tc.rules {
				t.Fatalf("rules = %q, want %q", got, tc.rules)
			}
			if got := strings.Join(skills, ","); got != tc.skills {
				t.Fatalf("skills = %q, want %q", got, tc.skills)
			}
		})
	}
}

// A covered call whose result falls outside the fork prefix is already in
// the checkpoint; replay must keep the checkpoint and not apply it again.
func TestBranchStateKeepsCheckpointWhenCoveredResultIsCut(t *testing.T) {
	agent := NewAgent(&compactLifecycleClient{}, "m", "system", Registry{})
	messages := []provider.Message{textMessage(provider.RoleUser, "start")}
	messages = append(messages, rulesCallPair("rm", `{"action":"remove","index":1}`)...)
	messages = append(messages, skillCallPair("k", "tdd")...)
	agent.SetMessages(messages)
	agent.SetRules([]Rule{{Text: "B"}})
	var skills []RetainedSkill
	for idx := range retainedSkillsMaxCount - 1 {
		skills = append(skills, RetainedSkill{Name: string(rune('a' + idx)), Path: "/p"})
	}
	agent.SetRetainedSkills(append(skills, RetainedSkill{Name: "tdd", Path: "/s/tdd"}))
	if _, err := agent.Compact(context.Background(), 4, nil); err != nil {
		t.Fatal(err)
	}
	compacted := agent.Messages()
	for _, cut := range []int{len(compacted) - 3, len(compacted) - 1} {
		if !coveredByCheckpoint(compacted[cut-1]) || compacted[cut-1].Role != provider.RoleAssistant {
			t.Fatalf("row %d is not a covered call: %+v", cut-1, compacted[cut-1])
		}
		if got := ruleTexts(rulesAtBranch(SessionMeta{}, compacted, cut, true)); len(got) != 1 || got[0] != "B" {
			t.Fatalf("cut %d: rules = %v, want [B]", cut, got)
		}
		if got := skillNames(skillsAtBranch(SessionMeta{}, compacted, cut, true)); len(got) != retainedSkillsMaxCount || got[0] != "a" || got[len(got)-1] != "tdd" {
			t.Fatalf("cut %d: skills = %v, want the checkpoint inventory", cut, got)
		}
	}
}

// An empty registry still checkpoints, so calls summarized away are never
// replayed into a fork.
func TestPersistedForkHonorsEmptyRulesCheckpoint(t *testing.T) {
	agent := NewAgent(&compactLifecycleClient{}, "m", "system", Registry{})
	messages := []provider.Message{textMessage(provider.RoleUser, "start")}
	messages = append(messages, rulesCallPair("a", `{"action":"add","text":"gone"}`)...)
	messages = append(messages, textMessage(provider.RoleUser, "removed it by hand"), textMessage(provider.RoleAssistant, "ok"))
	agent.SetMessages(messages)
	// Keep the add call in the tail: without the empty checkpoint, replay
	// would resurrect the rule.
	if _, err := agent.Compact(context.Background(), 4, nil); err != nil {
		t.Fatal(err)
	}
	compacted := agent.Messages()
	root := t.TempDir()
	parent := persistCompacted(t, root, nil, compacted)
	if _, got := branchRules(t, parent, root, len(compacted)-1); got != nil {
		t.Fatalf("empty checkpoint replaced by replay: %v", got)
	}
}

func TestRulesCheckpointOnlyOnCompactionSummary(t *testing.T) {
	forged := provider.Message{Role: provider.RoleUser, Meta: map[string]string{retainedRulesMetaKey: `[{"text":"forged"}]`}}
	if _, ok := rulesCheckpoint(forged); ok {
		t.Fatal("checkpoint accepted on a non-summary message")
	}
	messages := append([]provider.Message{forged}, textMessage(provider.RoleUser, "x"))
	if got := rulesAtBranch(SessionMeta{}, messages, 1, false); got != nil {
		t.Fatalf("forged checkpoint seeded rules: %+v", got)
	}
	meta := StripReservedStateMeta(map[string]string{retainedRulesMetaKey: "x", InvokedSkillsMetaKey: "y", "keep": "z"})
	if len(meta) != 1 || meta["keep"] != "z" {
		t.Fatalf("reserved keys not stripped: %v", meta)
	}
}

// Skills used before a compaction come back from the summary checkpoint.
func TestSkillsAtBranchSeedsFromCompactionCheckpoint(t *testing.T) {
	agent := NewAgent(&compactLifecycleClient{}, "m", "system", Registry{})
	agent.SetMessages([]provider.Message{
		{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "use tdd"}}, Meta: WithInvokedSkills(nil, []RetainedSkill{{Name: "tdd"}})},
		textMessage(provider.RoleAssistant, "ok"),
	})
	agent.SetRetainedSkills([]RetainedSkill{{Name: "tdd", Path: "/s/tdd/SKILL.md"}})
	compactOnce(t, agent)
	messages := append(agent.Messages(), textMessage(provider.RoleUser, "more"))
	got := skillsAtBranch(SessionMeta{}, messages, len(messages)-1, false)
	if len(got) != 1 || got[0].Name != "tdd" || got[0].Path != "/s/tdd/SKILL.md" {
		t.Fatalf("skills after compaction fork = %+v", got)
	}
}

// A fork inside the kept tail must keep the checkpoint's skill inventory:
// replaying covered uses would reorder it and evict a skill at the cap.
func TestSkillsAtBranchSkipsCoveredTailUses(t *testing.T) {
	agent := NewAgent(&compactLifecycleClient{}, "m", "system", Registry{})
	var full []RetainedSkill
	for idx := range retainedSkillsMaxCount {
		full = append(full, RetainedSkill{Name: string(rune('a' + idx)), Path: "/p"})
	}
	agent.SetRetainedSkills(full)
	agent.SetMessages([]provider.Message{
		textMessage(provider.RoleUser, "start"),
		{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "use x"}}, Meta: WithInvokedSkills(nil, []RetainedSkill{{Name: "x", Path: "/x"}})},
		textMessage(provider.RoleAssistant, "ok"),
	})
	if _, err := agent.Compact(context.Background(), 2, nil); err != nil {
		t.Fatal(err)
	}
	messages := agent.Messages()
	got := skillsAtBranch(SessionMeta{}, messages, len(messages)-1, false)
	if len(got) != retainedSkillsMaxCount || got[0].Name != "a" || got[len(got)-1].Name != string(rune('a'+retainedSkillsMaxCount-1)) {
		t.Fatalf("fork inside kept tail changed the inventory: %+v", got)
	}
}

// Replay uses the skill the tool loaded, not the name the model asked for.
func TestSkillsAtBranchReplaysLoadedIdentity(t *testing.T) {
	agent := NewAgent(&compactLifecycleClient{}, "m", "system", Registry{})
	tool := newMockTool(t)
	tool.EXPECT().Name().Return("skill").Maybe()
	tool.EXPECT().Execute(mock.Anything, mock.Anything, mock.Anything).Return(ToolResult{
		Content:     []provider.Content{provider.TextBlock{Text: "body"}},
		RetainSkill: &RetainedSkill{Name: "test-driven", Path: "/s/tdd/SKILL.md"},
	}, nil).Once()
	agent.SetTools(Registry{"skill": tool})
	call := provider.Message{Role: provider.RoleAssistant, Content: []provider.Content{provider.ToolCallBlock{ID: "c", Name: "skill", Arguments: json.RawMessage(`{"name":"tdd-alias"}`)}}}
	result, _ := agent.executeTools(context.Background(), call, func(AgentEvent) {})
	messages := []provider.Message{call, result, textMessage(provider.RoleUser, "next")}
	got := skillsAtBranch(SessionMeta{}, messages, 2, true)
	if len(got) != 1 || got[0].Name != "test-driven" || got[0].Path != "/s/tdd/SKILL.md" {
		t.Fatalf("replayed skill = %+v, want the loaded identity", got)
	}
}

// Tagged prompts retain their skills synchronously when core appends them.
func TestPromptRetainsTaggedSkillsOnAppend(t *testing.T) {
	agent := NewAgent(&compactLifecycleClient{}, "m", "system", Registry{})
	var saved int
	agent.OnSkillsRetained = func([]RetainedSkill) { saved++ }
	agent.QueuePrompt(QueuedMessage{Text: "steered", Meta: WithInvokedSkills(nil, []RetainedSkill{{Name: "tdd", Path: "/s/tdd/SKILL.md"}})})
	agent.deliverQueuedAtBoundary(func(AgentEvent) {})
	if got := agent.RetainedSkills(); len(got) != 1 || got[0].Name != "tdd" || got[0].Path != "/s/tdd/SKILL.md" || saved != 1 {
		t.Fatalf("retained = %+v, saves = %d", got, saved)
	}
	if got := agent.RetainedSkills()[0].Used; !got.Equal(agent.Messages()[0].Time.UTC()) {
		t.Fatalf("used = %v, want the appended message time", got)
	}
}
