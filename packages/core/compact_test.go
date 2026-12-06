package core

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/bnema/zut/packages/provider"
)

// planCompactionAgent returns an agent whose retained internal-context message
// is "clock", so a test can tell exactly what the plan block was merged into.
func planCompactionAgent(t *testing.T, steps []PlanStep) *Agent {
	t.Helper()
	agent := NewAgent(&compactLifecycleClient{}, "compact-model", "system", Registry{})
	agent.SetMessages([]provider.Message{
		{Role: provider.RoleDeveloper, Content: []provider.Content{provider.TextBlock{Text: "clock"}}, Meta: map[string]string{internalContextMarker: "true"}},
		textMessage(provider.RoleUser, "do the thing"),
		textMessage(provider.RoleAssistant, "working"),
	})
	agent.SetPlan(steps)
	return agent
}

func compactOnce(t *testing.T, agent *Agent) {
	t.Helper()
	if _, err := agent.Compact(context.Background(), 0, nil); err != nil {
		t.Fatalf("Compact: %v", err)
	}
}

// retainedText returns the text of the retained-context message, or "".
func retainedText(messages []provider.Message) string {
	for _, message := range messages {
		if isRetainedContextMessage(message) {
			return internalContextText(message)
		}
	}
	return ""
}

func TestCompactCarriesPlanIntoRetainedContextMessage(t *testing.T) {
	agent := planCompactionAgent(t, []PlanStep{
		{Step: "first", Status: PlanCompleted},
		{Step: "second", Status: PlanInProgress},
		{Step: "third", Status: PlanPending},
	})
	compactOnce(t, agent)

	messages := agent.Messages()
	if len(messages) != 3 {
		t.Fatalf("compacted messages = %d, want internal context, retained context, summary", len(messages))
	}
	if !isInternalContextMessage(messages[0]) || internalContextText(messages[0]) != "clock" {
		t.Fatalf("internal context changed: %#v", messages[0])
	}
	if !isRetainedContextMessage(messages[1]) {
		t.Fatalf("second message = %#v, want retained context", messages[1])
	}
	want := retainedContextIntro + "\n\n## Current plan\n1. [x] first\n2. [~] second\n3. [ ] third"
	if got := internalContextText(messages[1]); got != want {
		t.Fatalf("retained context =\n%q\nwant\n%q", got, want)
	}
}

func TestCompactWithoutStateAddsNoRetainedContext(t *testing.T) {
	agent := planCompactionAgent(t, nil)
	compactOnce(t, agent)

	messages := agent.Messages()
	if got := internalContextText(messages[0]); got != "clock" {
		t.Fatalf("internal context changed without a plan: %q", got)
	}
	if got := retainedText(messages); got != "" {
		t.Fatalf("retained context added without state: %q", got)
	}
}

func TestCompactPlanBlockTruncatesAfterTwelveSteps(t *testing.T) {
	steps := make([]PlanStep, 15)
	for i := range steps {
		steps[i] = PlanStep{Step: fmt.Sprintf("step %d", i+1), Status: PlanPending}
	}
	agent := planCompactionAgent(t, steps)
	compactOnce(t, agent)

	got := retainedText(agent.Messages())
	if !strings.Contains(got, "12. [ ] step 12") {
		t.Fatalf("block did not include the twelfth step:\n%s", got)
	}
	if !strings.Contains(got, `…and 3 more (call action:"show")`) {
		t.Fatalf("block missing truncation trailer:\n%s", got)
	}
	if strings.Contains(got, "13. [") {
		t.Fatalf("block included a step past the cap:\n%s", got)
	}
}

func TestCompactRetainedContextReplacedOnEachCompaction(t *testing.T) {
	agent := planCompactionAgent(t, []PlanStep{{Step: "alpha", Status: PlanPending}})
	compactOnce(t, agent)

	agent.SetPlan([]PlanStep{{Step: "beta", Status: PlanInProgress}})
	compactOnce(t, agent)
	compactOnce(t, agent)

	messages := agent.Messages()
	count := 0
	for _, message := range messages {
		if isRetainedContextMessage(message) {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("retained context messages = %d, want 1", count)
	}
	want := retainedContextIntro + "\n\n## Current plan\n1. [~] beta"
	if got := retainedText(messages); got != want {
		t.Fatalf("retained context =\n%q\nwant\n%q", got, want)
	}
	if internalContextText(messages[0]) != "clock" {
		t.Fatalf("internal context changed: %q", internalContextText(messages[0]))
	}
}

func TestCompactRetainedContextNotSummarized(t *testing.T) {
	client := &compactLifecycleClient{}
	agent := NewAgent(client, "compact-model", "system", Registry{})
	agent.SetMessages([]provider.Message{
		textMessage(provider.RoleUser, "do the thing"),
		textMessage(provider.RoleAssistant, "working"),
	})
	agent.SetPlan([]PlanStep{{Step: "alpha", Status: PlanPending}})
	compactOnce(t, agent)
	if retainedText(agent.Messages()) == "" {
		t.Fatalf("retained context missing without internal context: %#v", agent.Messages())
	}
	agent.SetMessages(append(agent.Messages(), textMessage(provider.RoleUser, "next")))
	compactOnce(t, agent)
	for _, message := range client.req.Messages {
		for _, content := range message.Content {
			if text, ok := content.(provider.TextBlock); ok && strings.Contains(text.Text, retainedContextIntro) {
				t.Fatalf("retained context was sent for summarization")
			}
		}
	}
}

func TestCompactTailLeavesOneSummarizableMessage(t *testing.T) {
	internal := provider.Message{Role: provider.RoleDeveloper, Content: []provider.Content{provider.TextBlock{Text: "clock"}}, Meta: map[string]string{internalContextMarker: "true"}}
	retained := provider.Message{Role: provider.RoleDeveloper, Content: []provider.Content{provider.TextBlock{Text: "state"}}, Meta: map[string]string{retainedContextMarker: "true"}}
	summary := textMessage(provider.RoleUser, "summary")
	for name, messages := range map[string][]provider.Message{
		"retained":          {retained, summary, textMessage(provider.RoleUser, "u"), textMessage(provider.RoleAssistant, "a")},
		"internal+retained": {internal, retained, summary, textMessage(provider.RoleUser, "u"), textMessage(provider.RoleAssistant, "a")},
	} {
		t.Run(name, func(t *testing.T) {
			agent := NewAgent(&compactLifecycleClient{}, "compact-model", "system", Registry{})
			agent.SetMessages(messages)
			if got := agent.CompactTail(); got != 2 {
				t.Fatalf("CompactTail = %d, want 2", got)
			}
			if _, err := agent.Compact(context.Background(), agent.CompactTail(), nil); err != nil {
				t.Fatalf("Compact: %v", err)
			}
		})
	}
	for n, want := range map[int]int{0: 0, 1: 0, 2: 1, 5: 4, 50: 4} {
		if got := compactTail(n); got != want {
			t.Fatalf("compactTail(%d) = %d, want %d", n, got, want)
		}
	}
}
