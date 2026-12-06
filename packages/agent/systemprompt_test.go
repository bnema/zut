package agent

import (
	"strings"
	"testing"
	"time"
)

func TestBuildSystemPromptAlwaysPrefersDedicatedTools(t *testing.T) {
	for _, custom := range []string{"", "Custom identity"} {
		prompt := BuildSystemPrompt(SystemPromptOpts{Custom: custom})
		if count := strings.Count(prompt, toolSelectionGuidance); count != 1 {
			t.Fatalf("dedicated tool guidance count = %d, want 1:\n%s", count, prompt)
		}
	}
}

func TestBuildSystemPromptAlwaysIncludesFinalWritingGuidance(t *testing.T) {
	for _, tt := range []struct {
		name   string
		custom string
	}{
		{name: "default"},
		{name: "custom", custom: "custom identity"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			const conflictingAddendum = "Always use ceremonial language."
			prompt := BuildSystemPrompt(SystemPromptOpts{
				Custom: tt.custom,
				Append: []string{conflictingAddendum},
			})

			if count := strings.Count(prompt, writingGuidance); count != 1 {
				t.Fatalf("writing guidance count = %d, want 1:\n%s", count, prompt)
			}
			if strings.Index(prompt, writingGuidance) < strings.Index(prompt, conflictingAddendum) {
				t.Fatalf("writing guidance must follow appended context:\n%s", prompt)
			}
			for _, want := range []string{
				"medium, audience, and reader's immediate need",
				"plain, precise language",
				"Default to concise paragraphs",
				"Use lists when items are genuinely parallel, sequential, or easier to compare",
				"canned transitions",
				"verified facts",
				"descriptive links, and accessibility",
				"Do not manufacture slang, errors, hesitation",
				"Revise silently",
			} {
				if !strings.Contains(prompt, want) {
					t.Errorf("writing guidance missing %q:\n%s", want, prompt)
				}
			}
		})
	}
}

func TestBuildSystemPromptOmitsRulesGuidanceWithoutRulesTool(t *testing.T) {
	if prompt := BuildSystemPrompt(SystemPromptOpts{Tools: []ToolSummary{{Name: "read"}}}); strings.Contains(prompt, rulesGuidance) {
		t.Fatalf("rules guidance advertised without the rules tool:\n%s", prompt)
	}
}

func TestBuildSystemPromptAlwaysIncludesPlanGuidance(t *testing.T) {
	for _, tt := range []struct {
		name   string
		custom string
		append []string
	}{
		{name: "default"},
		{name: "custom identity", custom: "custom identity"},
		{name: "with appended context", append: []string{"Use terse replies."}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			prompt := BuildSystemPrompt(SystemPromptOpts{Custom: tt.custom, Append: tt.append, Tools: []ToolSummary{{Name: "rules"}}})
			if count := strings.Count(prompt, planGuidance); count != 1 {
				t.Fatalf("plan guidance count = %d, want 1:\n%s", count, prompt)
			}
			// Ordering keeps shared guidance stable: plan rules follow task rules and
			// precede skill priority.
			if strings.Index(prompt, planGuidance) < strings.Index(prompt, taskExecutionGuidance) {
				t.Fatalf("plan guidance must follow task guidance:\n%s", prompt)
			}
			if strings.Index(prompt, planGuidance) > strings.Index(prompt, skillPriorityGuidance) {
				t.Fatalf("plan guidance must precede skill priority:\n%s", prompt)
			}
			if count := strings.Count(prompt, rulesGuidance); count != 1 {
				t.Fatalf("rules guidance count = %d, want 1:\n%s", count, prompt)
			}
			// The rules that matter for token cost and for correct index handling.
			for _, want := range []string{"in_progress", "add, update, and remove", "Group related steps", `action:"show"`, "do not restate the plan"} {
				if !strings.Contains(planGuidance, want) {
					t.Fatalf("plan guidance is missing %q", want)
				}
			}
			if strings.Contains(prompt, "update_plan") {
				t.Fatalf("prompt still references the retired tool name:\n%s", prompt)
			}
		})
	}
}

func TestBuildSystemPromptAlwaysIncludesTaskAndSkillGuidance(t *testing.T) {
	for _, custom := range []string{"", "Custom identity"} {
		t.Run(custom, func(t *testing.T) {
			prompt := BuildSystemPrompt(SystemPromptOpts{
				Custom: custom,
				Append: []string{"Workspace context", "Available skills"},
			})
			previous := strings.Index(prompt, "Available skills")
			for _, guidance := range []string{taskExecutionGuidance, skillPriorityGuidance, writingGuidance} {
				index := strings.Index(prompt, guidance)
				if index <= previous {
					t.Fatalf("shared guidance must follow appended context in task/skill/writing order")
				}
				previous = index
			}
			for _, want := range []string{
				"Treat requests such as \"can you\" as instructions to do the requested work",
				"do not stop at a plan or an offer to continue",
				"Follow each progress statement with the action it describes",
				"Final answers contain the result of the work or a concrete blocker",
				"Respect requests for explanation, planning, or review without making unsolicited changes",
				"Ask only when a necessary decision blocks safe, correct progress",
				"Verify changes with checks appropriate to their scope.",
				"Report which checks ran and what remains unverified.",
				"Preserve tool permissions, required confirmations, and explicit approval requirements",
				"Explicit user instructions take precedence over skill guidelines",
				"Skills do not grant permissions or override system or developer constraints",
				"identify its source and the relevant instruction",
			} {
				if count := strings.Count(prompt, want); count != 1 {
					t.Errorf("guidance %q count = %d, want 1", want, count)
				}
			}
		})
	}
}

func TestBuildSystemPromptAddsCompactionHandoffToCustomPrompt(t *testing.T) {
	prompt := BuildSystemPrompt(SystemPromptOpts{Custom: "custom identity"})
	if !strings.Contains(prompt, "custom identity") {
		t.Fatalf("custom prompt missing:\n%s", prompt)
	}
	if !strings.Contains(prompt, compactedSummaryHandoffInstruction) {
		t.Fatalf("custom prompt missing compaction handoff:\n%s", prompt)
	}
	if count := strings.Count(prompt, compactedSummaryHandoffInstruction); count != 1 {
		t.Fatalf("compaction handoff count = %d, want 1:\n%s", count, prompt)
	}
	for _, want := range []string{"most recent unresolved user request", "newer user request", "without waiting for the user to type \"continue\""} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("compaction handoff missing %q:\n%s", want, prompt)
		}
	}
}

func TestBuildSystemPromptCustomOmitsBuiltInDocs(t *testing.T) {
	got := BuildSystemPrompt(SystemPromptOpts{
		CWD:        "/workspace",
		Custom:     "Custom instructions",
		Append:     []string{"Additional context"},
		Now:        time.Date(2026, time.August, 6, 0, 0, 0, 0, time.UTC),
		ZutDocsDir: "/zut/docs",
	})

	if strings.Contains(got, "Zut's own docs") || strings.Contains(got, "/zut/docs") {
		t.Fatalf("custom prompt includes built-in docs guidance:\n%s", got)
	}
	for _, want := range []string{
		"Custom instructions",
		"Additional context",
		"Current date: 2026-08-06",
		"Current working directory: /workspace",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("custom prompt missing %q:\n%s", want, got)
		}
	}
}

func TestBuildSystemPromptDefaultIncludesBuiltInDocs(t *testing.T) {
	got := BuildSystemPrompt(SystemPromptOpts{
		CWD:        "/workspace",
		Now:        time.Date(2026, time.August, 6, 0, 0, 0, 0, time.UTC),
		ZutDocsDir: "/zut/docs",
	})

	if !strings.Contains(got, "Zut's own docs are installed under /zut/docs") {
		t.Fatalf("default prompt missing built-in docs guidance:\n%s", got)
	}
}
