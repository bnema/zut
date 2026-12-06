package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/bnema/zut/packages/agent/skills"
	"github.com/bnema/zut/packages/agent/tools"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/provider/providermocks"
	"github.com/stretchr/testify/mock"
)

// streamOf returns a provider stream that ends with message and stop.
func streamOf(stop provider.StopReason, message provider.Message) <-chan provider.Event {
	ch := make(chan provider.Event, 1)
	ch <- provider.EventDone{Stop: stop, Message: message}
	close(ch)
	return ch
}

// TestRulesAndSkillsRoundTripThroughSessionAndCompaction drives the real rules
// and skill tools, persists through the host commit path, reopens the session,
// seeds a fresh agent, and checks the compacted transcript keeps both verbatim.
func TestRulesAndSkillsRoundTripThroughSessionAndCompaction(t *testing.T) {
	sess := newPlanPersistSession(t)
	tdd := &skills.Skill{Name: "tdd", Path: "/s/tdd/SKILL.md", Rules: []string{"Write the failing test first."}, Body: "long body"}
	skillTool := skills.NewTool([]*skills.Skill{tdd})

	client := providermocks.NewMockClient(t)
	client.EXPECT().Name().Return("test").Maybe()
	calls := provider.Message{Role: provider.RoleAssistant, Content: []provider.Content{
		provider.ToolCallBlock{ID: "r1", Name: "rules", Arguments: json.RawMessage(`{"action":"add","text":"Always sign commits."}`)},
		provider.ToolCallBlock{ID: "s1", Name: "skill", Arguments: json.RawMessage(`{"name":"tdd"}`)},
	}}
	client.EXPECT().Stream(mock.Anything, mock.Anything).Return(streamOf(provider.StopToolUse, calls), nil).Once()
	client.EXPECT().Stream(mock.Anything, mock.Anything).Return(streamOf(provider.StopEnd, provider.Message{Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: "done"}}}), nil).Once()

	live := core.NewAgent(client, "m", "", core.Registry{"rules": &tools.RulesTool{}, "skill": skillTool})
	live.CommitToolResult = func(_ string, result core.ToolResult) error { return persistToolResultState(nil, sess, result) }
	live.OnMessageAppended = func(m provider.Message) {
		if err := sess.AppendMessage(m); err != nil {
			t.Error(err)
		}
	}
	live.OnSkillsRetained = func(s []core.RetainedSkill) {
		if err := sess.UpdateSkills(s); err != nil {
			t.Error(err)
		}
	}
	if err := live.Prompt(context.Background(), "sign every commit from now on, and use tdd", nil, func(core.AgentEvent) {}); err != nil {
		t.Fatal(err)
	}
	if got := sess.Meta.RuleList(); len(got) != 1 || got[0].Text != "Always sign commits." {
		t.Fatalf("persisted rules = %+v", got)
	}
	if got := sess.Meta.SkillList(); len(got) != 1 || got[0].Name != "tdd" || got[0].Path != tdd.Path {
		t.Fatalf("persisted skills = %+v", got)
	}

	path := sess.Path
	if err := sess.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, messages, err := core.OpenSession(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()

	summarizer := providermocks.NewMockClient(t)
	summarizer.EXPECT().Name().Return("test").Maybe()
	summarizer.EXPECT().Stream(mock.Anything, mock.Anything).RunAndReturn(func(context.Context, provider.Request) (<-chan provider.Event, error) {
		ch := make(chan provider.Event, 2)
		ch <- provider.EventTextDelta{Delta: "summary"}
		ch <- provider.EventDone{Stop: provider.StopEnd}
		close(ch)
		return ch, nil
	}).Times(2)
	resumed := core.NewAgent(summarizer, "m", "", core.Registry{})
	resumed.SkillSheets = skills.SheetResolver(skillTool.Skills)
	resumed.SetMessages(messages)
	seedAgentSessionState(resumed, &reopened.Meta)

	var first string
	for range 2 {
		if _, err := resumed.Compact(context.Background(), resumed.CompactTail(), nil); err != nil {
			t.Fatal(err)
		}
		var text string
		for _, m := range resumed.Messages() {
			if core.IsRetainedContextMessage(m) {
				text = m.Content[0].(provider.TextBlock).Text
			}
		}
		if first == "" {
			first = text
		} else if text != first {
			t.Fatalf("retained context drifted between compactions:\n%s\n---\n%s", first, text)
		}
		resumed.SetMessages(append(resumed.Messages(), provider.Message{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "more"}}}))
	}
	for _, want := range []string{"1. Always sign commits.", "### tdd", "- Write the failing test first."} {
		if !strings.Contains(first, want) {
			t.Fatalf("retained context missing %q:\n%s", want, first)
		}
	}
	if strings.Contains(first, "long body") {
		t.Fatalf("frontmatter rules should replace the body:\n%s", first)
	}
}

// TestLiveSkillSheetsFollowRegistryRefresh covers /reload-ext and other tool
// refreshes: a skill only the new registry knows must resolve at compaction.
func TestLiveSkillSheetsFollowRegistryRefresh(t *testing.T) {
	ag := core.NewAgent(providermocks.NewMockClient(t), "m", "", core.Registry{"skill": skills.NewTool([]*skills.Skill{{Name: "old", Rules: []string{"old rule"}}})})
	resolve := liveSkillSheets(ag)
	if sheet, ok := resolve(core.RetainedSkill{Name: "old"}); !ok || sheet.Text != "- old rule" {
		t.Fatalf("initial skill not resolved: %+v %v", sheet, ok)
	}
	ag.SetPromptConfig("", core.Registry{"skill": skills.NewTool([]*skills.Skill{{Name: "new", Rules: []string{"new rule"}}})})
	if sheet, ok := resolve(core.RetainedSkill{Name: "new"}); !ok || sheet.Text != "- new rule" {
		t.Fatalf("refreshed skill not resolved: %+v %v", sheet, ok)
	}
	if _, ok := resolve(core.RetainedSkill{Name: "old"}); ok {
		t.Fatal("skill removed by the refresh still resolves")
	}
	ag.SetPromptConfig("", core.Registry{})
	if _, ok := resolve(core.RetainedSkill{Name: "new"}); ok {
		t.Fatal("skill resolves after the skill tool was removed")
	}
}

func TestPersistRulesToolResultWithoutSessionFails(t *testing.T) {
	op := core.RulesOperation{Action: "add", Text: "x"}
	err := persistToolResultState(nil, nil, core.ToolResult{Details: core.RulesUpdate{Rules: []core.Rule{{Text: "x"}}, Changed: true}, RulesOperation: &op})
	if err == nil || !strings.Contains(err.Error(), "rules") {
		t.Fatalf("err = %v, want rules storage error", err)
	}
}

// TestWireAgentPersistSeedsStateForSwappedAgent covers model swap and rescue:
// both build a fresh agent through wireAgentPersist, which must carry the
// session's plan, rules, and retained skills.
func TestWireAgentPersistSeedsStateForSwappedAgent(t *testing.T) {
	sess := newPlanPersistSession(t)
	if err := sess.UpdatePlan(&core.SessionPlan{Steps: []core.PlanStep{{Step: "ship", Status: core.PlanInProgress}}}); err != nil {
		t.Fatal(err)
	}
	if err := sess.UpdateRules([]core.Rule{{Text: "Always sign commits."}}); err != nil {
		t.Fatal(err)
	}
	if err := sess.UpdateSkills([]core.RetainedSkill{{Name: "tdd"}}); err != nil {
		t.Fatal(err)
	}
	a := &sessionAssembly{sess: sess}
	swapped := a.wireAgentPersist(core.NewAgent(providermocks.NewMockClient(t), "m", "", core.Registry{}), "")
	if got := swapped.CurrentPlan(); len(got) != 1 || got[0].Step != "ship" {
		t.Fatalf("plan = %+v", got)
	}
	if got := swapped.CurrentRules(); len(got) != 1 || got[0].Text != "Always sign commits." {
		t.Fatalf("rules = %+v", got)
	}
	if got := swapped.RetainedSkills(); len(got) != 1 || got[0].Name != "tdd" {
		t.Fatalf("skills = %+v", got)
	}
}
