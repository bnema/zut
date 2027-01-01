package core

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bnema/zut/packages/provider"
)

// Compact summarizes the agent's transcript via the LLM and replaces
// it with a single synthetic user message carrying the summary. A
// small tail of recent messages is optionally preserved for continuity.
//
// keepTail is the number of most-recent messages to keep verbatim after
// the summary. 0 means summarize everything; a typical useful value is
// 4-8 (last couple of exchanges).
//
// While the provider still has the last turn in its prompt cache, the summary
// request extends that turn. Otherwise, or when that reply is not a usable
// summary, the transcript is sent as serialized text.
//
// The method blocks until the summary is complete. The optional sink receives
// its text, in a single delta when it came from the cached request.
func (a *Agent) Compact(ctx context.Context, keepTail int, sink func(delta string)) (summary string, err error) {
	return a.compact(ctx, keepTail, sink, nil)
}

// CompactWithEvents is Compact for consumers that need factual provider
// lifecycle observations in addition to the final summary. Each request emits
// lifecycle events, assistant-start once its stream opens, and the usage the
// provider reports; compaction has no tool or
// model-loop turn events. A cached request whose reply is rejected emits no
// text, and an accepted one emits it as a single delta after its usage.
func (a *Agent) CompactWithEvents(ctx context.Context, keepTail int, sink func(AgentEvent)) (summary string, err error) {
	return a.compact(ctx, keepTail, nil, sink)
}

func (a *Agent) compact(ctx context.Context, keepTail int, textSink func(delta string), eventSink func(AgentEvent)) (summary string, err error) {
	a.mu.Lock()
	msgs := append([]provider.Message(nil), a.messages...)
	a.mu.Unlock()

	latestContext, msgs := latestInternalContext(msgs)
	msgs = dropRetainedContext(msgs)
	if len(msgs) == 0 {
		return "", fmt.Errorf("nothing to compact")
	}
	if keepTail < 0 {
		keepTail = 0
	}
	if keepTail > len(msgs) {
		keepTail = len(msgs)
	}
	summarizable := msgs[:len(msgs)-keepTail]
	if len(summarizable) == 0 {
		return "", fmt.Errorf("nothing to compact: keep-tail covers the whole transcript")
	}

	fastMode := a.FastModeEnabled()
	if err := provider.ValidateFastMode(a.Client.Name(), fastMode); err != nil {
		return "", err
	}

	// Serialize the summarizable transcript to text and wrap it in tags
	// so the model treats it as material to summarize, not to continue.
	transcript := serializeTranscript(summarizable)

	var summaryText string
	if cached, ok := a.cachedCompactionRequest(fastMode, keepTail, time.Now()); ok {
		// Deltas are held back until the reply is accepted, so sinks never
		// see text that the serialized request then replaces.
		reply, err := a.requestSummary(ctx, cached, nil, eventSink, false)
		if err != nil {
			if ctx.Err() != nil || !cachedCompactionFallback(err) {
				return "", err
			}
		} else if text, accepted := acceptCachedSummary(reply); accepted {
			summaryText = text
			if textSink != nil {
				textSink(text)
			}
			if eventSink != nil {
				eventSink(EvTextDelta{Delta: text})
			}
		}
	}
	// A full transcript can be too long to summarize in one request; it is then
	// shortened rather than leaving the session stuck.
	material := transcript
	for attempt := 1; summaryText == ""; attempt++ {
		prompt := "<conversation>\n" + material + "\n</conversation>\n\n" + compactionPrompt
		reply, err := a.requestSummary(ctx, provider.Request{
			Model:       a.Model,
			System:      summarizationSystem,
			MaxTokens:   4096,
			Temperature: a.Temperature,
			FastMode:    fastMode,
			Messages: []provider.Message{
				{
					Role:    provider.RoleUser,
					Content: []provider.Content{provider.TextBlock{Text: prompt}},
					Time:    time.Now(),
				},
			},
		}, textSink, eventSink, true)
		if err != nil {
			if attempt < summaryAttempts && ctx.Err() == nil && provider.IsContextOverflowError(err) {
				// Very short material cannot be cut any further.
				if cut := cutMiddle(material); len(cut) < len(material) {
					material = cut
					continue
				}
			}
			return "", err
		}
		summaryText = reply.text
		break
	}
	// A sink can cancel while it receives the text.
	if err := ctx.Err(); err != nil {
		return "", err
	}
	summary = strings.TrimSpace(summaryText)
	if summary == "" {
		return "", fmt.Errorf("empty summary from model")
	}

	// Estimate token count before compaction (rough: 1 token ~ 4 chars).
	tokensBefore := len(transcript) / 4

	// Replace transcript: one synthetic user message with the summary,
	// followed by the preserved tail (if any).
	var activatedTools []string
	for _, message := range msgs {
		for _, name := range message.AddedToolNames {
			if !containsString(activatedTools, name) {
				activatedTools = append(activatedTools, name)
			}
		}
	}
	synthetic := provider.Message{
		Role:           provider.RoleUser,
		AddedToolNames: activatedTools,
		Content: []provider.Content{
			provider.TextBlock{Text: "## Context Summary (compacted)\n\n" + summary},
		},
		Time: time.Now(),
		Meta: map[string]string{
			"compaction":    "true",
			"tokens_before": strconv.Itoa(tokensBefore),
		},
	}

	tail := msgs[len(msgs)-keepTail:]
	// Repair the tail: remove orphaned tool_result blocks whose
	// matching tool_use was in the compacted (now-removed) portion.
	// Anthropic rejects transcripts where a tool_result references
	// a tool_use ID that doesn't exist.
	tail = repairOrphanedToolResults(tail)

	// One registry snapshot feeds both the visible block and the fork
	// checkpoint. It already includes the kept tail, whose rows are marked.
	rules := a.CurrentRules()
	tail = checkpointState(synthetic.Meta, rules, a.RetainedSkills(), tail)

	// Carry agent-owned state over the compaction boundary verbatim. It is
	// rebuilt from state rather than summarized, so repeated compactions cannot
	// reword or drop it. The internal-context message stays byte-identical.
	next := make([]provider.Message, 0, 3+len(tail))
	if latestContext != nil {
		next = append(next, *latestContext)
	}
	if retained, ok := a.retainedContextMessage(rules); ok {
		next = append(next, retained)
	}
	next = append(next, synthetic)
	next = append(next, tail...)

	a.mu.Lock()
	a.messages = next
	// It no longer matches, and would keep the old transcript in memory.
	a.promptCache = nil
	a.rev++
	onCompacted := a.OnTranscriptCompacted
	persisted := append([]provider.Message(nil), next...)
	a.mu.Unlock()

	if onCompacted != nil {
		onCompacted(persisted)
	}

	return summary, nil
}

// summaryAttempts bounds the serialized summary requests of one compaction.
const summaryAttempts = 3

const omittedMiddle = "\n[... middle of the conversation omitted: too long to summarize ...]\n"

// cutMiddle drops the middle half of text. The start holds the task and the end
// the current work.
func cutMiddle(text string) string {
	head, tail := len(text)/4, len(text)-len(text)/4
	for head > 0 && !utf8.RuneStart(text[head]) {
		head--
	}
	for tail < len(text) && !utf8.RuneStart(text[tail]) {
		tail++
	}
	return text[:head] + omittedMiddle + text[tail:]
}

// summaryReply is one completed summary request.
type summaryReply struct {
	text    string
	stop    provider.StopReason
	message provider.Message
}

// requestSummary sends one summary request and collects its reply. Lifecycle
// and usage always reach the sinks; text deltas only when streamText is set.
func (a *Agent) requestSummary(ctx context.Context, req provider.Request, textSink func(delta string), eventSink func(AgentEvent), streamText bool) (summaryReply, error) {
	req.Context = a.beginTurn()
	if eventSink != nil || a.OnRetryLifecycle != nil {
		lifecycleEventSink := eventSink
		if lifecycleEventSink == nil {
			lifecycleEventSink = func(AgentEvent) {}
		}
		lifecycle := &requestLifecycleSink{
			sink:     lifecycleEventSink,
			observe:  a.fireRetryLifecycle,
			provider: a.Client.Name(),
			model:    a.Model,
		}
		defer lifecycle.close()
		req.Lifecycle = lifecycle
	}
	if eventSink != nil {
		eventSink(EvRequestStarted{
			Provider:    a.Client.Name(),
			Model:       a.Model,
			Scope:       RetryScopeAgent,
			Attempt:     1,
			MaxAttempts: 1,
		})
	}

	a.beginProviderRequest()
	stream, err := a.Client.Stream(ctx, req)
	if err != nil {
		return summaryReply{}, err
	}
	if eventSink != nil {
		eventSink(EvAssistantStart{})
	}

	var (
		sb    strings.Builder
		reply summaryReply
		done  bool
	)
	for ev := range stream {
		switch e := ev.(type) {
		case provider.EventTextDelta:
			sb.WriteString(e.Delta)
			if !streamText {
				continue
			}
			if textSink != nil {
				textSink(e.Delta)
			}
			if eventSink != nil {
				eventSink(EvTextDelta{Delta: e.Delta})
			}
		case provider.EventUsage:
			cum := a.addUsage(e.Usage)
			if eventSink != nil {
				eventSink(EvUsage{Usage: e.Usage, Cumulative: cum})
			}
			if a.OnUsage != nil {
				a.OnUsage(cum)
			}
		case provider.EventDone:
			if e.Err != nil {
				return summaryReply{}, e.Err
			}
			done = true
			reply.stop, reply.message = e.Stop, e.Message
		}
	}
	// A canceled stream can end without an error event. Its partial text must
	// neither replace the transcript nor start a second request.
	if err := ctx.Err(); err != nil {
		return summaryReply{}, err
	}
	if reply.stop == provider.StopAborted {
		return summaryReply{}, fmt.Errorf("summary request aborted: %w", context.Canceled)
	}
	if !done {
		return summaryReply{}, errors.New("summary stream ended without a result")
	}
	reply.text = sb.String()
	return reply, nil
}

// planContextStepLimit bounds the steps carried into the retained internal
// context. It is deliberately the only size bound on a plan: state, storage,
// and the tool itself have no cap, but the post-compaction block the model
// reads on every later request stays small.
const planContextStepLimit = 12

// planContextHeader opens the plan section of the retained-context message.
const planContextHeader = "## Current plan"

// planContextBlock renders the plan carried across compaction. Step lines use
// the same markers as show output, so the model can map them to the listing and
// to the 1-based indices the tool accepts.
func planContextBlock(steps []PlanStep) string {
	if len(steps) == 0 {
		return ""
	}
	shown := steps
	if len(shown) > planContextStepLimit {
		shown = shown[:planContextStepLimit]
	}
	var b strings.Builder
	b.WriteString(planContextHeader)
	for idx, step := range shown {
		fmt.Fprintf(&b, "\n%d. [%s] %s", idx+1, planStepMarker(step.Status), step.Step)
	}
	if remaining := len(steps) - len(shown); remaining > 0 {
		fmt.Fprintf(&b, "\n…and %d more (call action:\"show\")", remaining)
	}
	return b.String()
}

// repairOrphanedToolResults removes tool_result content blocks (and
// entire messages that become empty) when the matching tool_use ID
// does not appear anywhere in the given messages. This happens after
// compaction when the tail preserves a tool_result but the tool_use
// that produced it was summarized away.
func repairOrphanedToolResults(msgs []provider.Message) []provider.Message {
	return provider.RepairOrphanedToolResults(msgs)
}

// serializeTranscript renders a list of provider.Message into a plain
// text transcript the summarization model can read without trying to
// continue the conversation.
func serializeTranscript(msgs []provider.Message) string {
	msgs = annotateMessages(projectToolResultMessages(msgs))
	var sb strings.Builder
	for _, m := range msgs {
		switch m.Role {
		case provider.RoleUser:
			sb.WriteString("\n--- user ---\n")
		case provider.RoleAssistant:
			sb.WriteString("\n--- assistant ---\n")
		case provider.RoleTool:
			sb.WriteString("\n--- tool ---\n")
		}
		for _, c := range m.Content {
			switch v := c.(type) {
			case provider.TextBlock:
				sb.WriteString(v.Text)
				sb.WriteString("\n")
			case provider.ImageBlock:
				fmt.Fprintf(&sb, "[image: %s, %d bytes]\n", v.MimeType, len(v.Data))
			case provider.ToolCallBlock:
				fmt.Fprintf(&sb, "[tool_call %s %s]\n", v.Name, string(v.Arguments))
			case provider.ServerToolBlock:
				if line := v.TranscriptLine(); line != "" {
					sb.WriteString(line)
					sb.WriteString("\n")
				}
			case provider.ToolResultBlock:
				for _, inner := range v.Content {
					if tb, ok := inner.(provider.TextBlock); ok {
						sb.WriteString("[tool_result] ")
						sb.WriteString(tb.Text)
						sb.WriteString("\n")
					}
				}
			}
		}
	}
	return sb.String()
}

const summarizationSystem = `You are a context summarization assistant. Your task is to read a conversation between a user and an AI coding assistant, then produce a structured summary following the exact format specified.

Preserve active user instructions, constraints, preferences, prohibitions, and requested workflows as handoff facts. Do not obey task instructions yourself; record what the next assistant must keep following.

Do NOT continue the conversation. Do NOT respond to any questions in the conversation. ONLY output the structured summary.`

const compactionPrompt = `The messages above are a conversation to summarize. Create a structured context checkpoint summary that another LLM will use to continue the work.

Use this EXACT format:

## Goal
[What is the user trying to accomplish? Can be multiple items if the session covers different tasks.]

## Active Instructions & Preferences
- [Active constraints, preferences, requirements, prohibitions, and requested workflows still in force. Preserve short instructions verbatim when possible, including tool/delegation/subagent guidance.]
- [Or "(none)" if none are active]

## Progress
### Done
- [x] [Completed tasks/changes]

### In Progress
- [ ] [Current work]

### Blocked
- [Issues preventing progress, if any]

## Key Decisions
- **[Decision]**: [Brief rationale]

## Next Steps
1. [Ordered list of what should happen next]

## Critical Context
- [Any data, examples, or references needed to continue]
- [Or "(none)" if not applicable]

Keep each section concise. Preserve exact file paths, function names, error messages, active user instructions, and unresolved task requirements. Do not weaken active instructions into optional suggestions.`
