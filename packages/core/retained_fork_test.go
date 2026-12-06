package core

import (
	"context"
	"encoding/json"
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
