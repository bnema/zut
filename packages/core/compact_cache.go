package core

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/bnema/zut/packages/provider"
)

// promptCacheExpiryMargin covers the delay between checking the age of a
// cached prefix and the provider reading it.
const promptCacheExpiryMargin = 30 * time.Second

// promptCacheState is the last turn request the provider reported as cached.
type promptCacheState struct {
	provider string
	request  provider.Request
	// sentAt has no monotonic reading: that clock stops while the machine is
	// suspended, but the provider's cache keeps aging.
	sentAt time.Time
}

// extends reports whether req repeats the recorded request and only appends
// messages, so the provider can still match its cached prefix.
func (s *promptCacheState) extends(req provider.Request) bool {
	n := len(s.request.Messages)
	// The recorded turn completed, so its reply must follow.
	if len(req.Messages) <= n || req.Messages[n].Role != provider.RoleAssistant || !reflect.DeepEqual(requestShape(req), requestShape(s.request)) {
		return false
	}
	// A newer tool result can replace an older one in the projected view.
	if !reflect.DeepEqual(req.Messages[:n], s.request.Messages) {
		return false
	}
	for _, message := range req.Messages[n:] {
		// Activating a deferred tool changes the tool definitions.
		if len(message.AddedToolNames) > 0 {
			return false
		}
	}
	return true
}

// requestShape returns req without its messages and per-request state.
func requestShape(req provider.Request) provider.Request {
	req.Messages = nil
	req.Context = provider.RequestContext{}
	req.Lifecycle = nil
	return req
}

// newPromptCacheState describes a completed turn request, or returns nil unless
// the provider reported at least half of its prompt as cached. A paused turn is
// skipped: a side request must not follow a pending server tool call.
func newPromptCacheState(providerName string, req provider.Request, sentAt time.Time, usage provider.Usage, stop provider.StopReason) *promptCacheState {
	if stop != provider.StopEnd && stop != provider.StopToolUse {
		return nil
	}
	if cached := usage.CacheReadTokens + usage.CacheWriteTokens; cached <= 0 || 2*cached < usage.PromptTokens() {
		return nil
	}
	req.Lifecycle = nil
	return &promptCacheState{provider: providerName, request: req, sentAt: sentAt.Round(0)}
}

// cachedCompactionRequest returns a summary request that extends the last
// turn, so the provider can read the conversation from its prompt cache
// instead of processing it again. ok is false when that is unlikely; the
// caller then sends the serialized transcript.
func (a *Agent) cachedCompactionRequest(fastMode bool, keepTail int, now time.Time) (req provider.Request, ok bool) {
	a.mu.Lock()
	state := a.promptCache
	pending := awaitingServerToolResume(a.messages)
	a.mu.Unlock()
	// Clients that bill each user-ended request opt out: a rejected reply
	// would cost them a second one.
	if state == nil || pending || state.provider != a.Client.Name() || !provider.SupportsSidePrediction(a.Client) {
		return provider.Request{}, false
	}
	// A negative age means the wall clock moved back, so the real one is unknown.
	age := now.Sub(state.sentAt)
	if age < 0 || age >= provider.PromptCacheLifetime(a.Client, a.CacheTTL)-promptCacheExpiryMargin {
		return provider.Request{}, false
	}
	req = a.buildTurnRequest(fastMode)
	if !state.extends(req) {
		return provider.Request{}, false
	}
	// buildTurnRequest returns a fresh slice; appending cannot alias the
	// transcript's backing array.
	req.Messages = append(req.Messages, provider.Message{
		Role:    provider.RoleUser,
		Content: []provider.Content{provider.TextBlock{Text: a.cachedCompactionText(keepTail)}},
	})
	return req, true
}

// cachedCompactionFallback reports whether a failed cached request is worth
// repeating with the serialized transcript. Known failures that would hit both
// requests alike (cancellation, auth, limits, outages) go to the caller. An
// unrecognized one is repeated: it may be specific to the cached request.
func cachedCompactionFallback(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	// The serialized transcript words the request differently, so it may pass
	// where the cached one was refused or ended for an unknown reason.
	if provider.IsStopError(err) {
		return true
	}
	switch provider.ErrorCategory(err) {
	case provider.ErrorCategoryContextOverflow:
		return true
	case provider.ErrorCategoryOther:
	default:
		return false
	}
	// Error codes such as rate_limit_error spell the same phrases with underscores.
	for _, err := range []error{err, errors.New(strings.ReplaceAll(err.Error(), "_", " "))} {
		switch classifyRetryReason(err) {
		case RetryReasonContextWindow, RetryReasonClient, RetryReasonUnknown:
		default:
			return false
		}
	}
	return true
}

// compactionHeadings are the headings compactionPrompt asks for, in order.
var compactionHeadings = []string{
	"## Goal",
	"## Active Instructions & Preferences",
	"## Progress",
	"### Done",
	"### In Progress",
	"### Blocked",
	"## Key Decisions",
	"## Next Steps",
	"## Critical Context",
}

// cachedSummaryEnd closes a complete cached summary. Some providers report a
// dropped connection as a normal stop, so the text itself must prove that
// nothing is missing.
const cachedSummaryEnd = "[end of summary]"

// finalAnswer returns the reply's text without commentary. ok is false when
// the model called a tool.
func finalAnswer(reply summaryReply) (text string, ok bool) {
	var answer strings.Builder
	assembled := false
	for _, content := range reply.message.Content {
		switch block := content.(type) {
		case provider.ToolCallBlock, provider.ServerToolBlock:
			return "", false
		case provider.TextBlock:
			assembled = true
			if block.Phase != provider.TextPhaseCommentary {
				answer.WriteString(block.Text)
			}
		}
	}
	if !assembled {
		return reply.text, true
	}
	return answer.String(), true
}

// acceptCachedSummary returns the summary in a cached reply, without any text
// before its first heading. ok is false unless the reply fills in every heading
// in order and ends with cachedSummaryEnd.
func acceptCachedSummary(reply summaryReply) (summary string, ok bool) {
	if reply.stop != provider.StopEnd {
		return "", false
	}
	text, ok := finalAnswer(reply)
	if !ok {
		return "", false
	}
	lines := strings.Split(strings.TrimSpace(text), "\n")
	last := len(lines) - 1
	if strings.TrimSpace(lines[last]) != cachedSummaryEnd {
		return "", false
	}
	lines = lines[:last]
	for _, line := range lines {
		if strings.TrimSpace(line) == cachedSummaryEnd {
			return "", false
		}
	}

	template := make(map[string]bool)
	for _, line := range strings.Split(compactionPrompt, "\n") {
		template[strings.TrimSpace(line)] = true
	}
	start, seen, filled := 0, 0, true
	for i, line := range lines {
		line = strings.TrimSpace(line)
		switch {
		case seen == 0 && line != compactionHeadings[0]:
			// Text before the summary.
		case seen < len(compactionHeadings) && line == compactionHeadings[seen]:
			if !filled {
				return "", false
			}
			if seen == 0 {
				start = i
			}
			seen++
			// Progress is filled by its three subsections.
			filled = line == "## Progress"
		case strings.HasPrefix(line, "## "), slices.Contains(compactionHeadings, line):
			return "", false
		case line == "" || strings.HasPrefix(line, "#"):
		case template[line]:
			// A placeholder the model did not replace.
			return "", false
		default:
			filled = true
		}
	}
	if seen < len(compactionHeadings) || !filled {
		return "", false
	}
	return strings.TrimSpace(strings.Join(lines[start:], "\n")), true
}

// cachedCompactionText is cachedCompactionPrompt for this transcript. The
// cached prefix cannot be filtered, so it also names the shared blocks to skip.
func (a *Agent) cachedCompactionText(keepTail int) string {
	prompt := cachedCompactionPrompt(keepTail)
	a.mu.Lock()
	shared := slices.ContainsFunc(a.messages, func(m provider.Message) bool {
		return isSharedContextMessage(m) || isMachineStateMessage(m)
	})
	a.mu.Unlock()
	if shared {
		prompt = sharedContextSummaryNote + "\n\n" + prompt
	}
	return prompt
}

const sharedContextSummaryNote = "zut also added blocks that begin with \"[Parallel work]\", \"[Project notes]\" or \"[System state]\", possibly inside system-reminder tags. Leave those blocks out of your summary: zut adds current ones by itself. Messages received from other sessions are not such blocks: keep them."

// cachedCompactionPrompt asks for the same summary as the serialized request.
// The cached prefix already fixes the system prompt and tools, so the
// summarizer role from summarizationSystem moves into this message. The
// conversation also includes what the serialized request filters out: the
// keepTail recent messages and the retained-context block.
func cachedCompactionPrompt(keepTail int) string {
	var b strings.Builder
	b.WriteString(`[Side request from zut, not from the user: the conversation is about to be compacted. Stop working on the task for this one reply and act as a context summarization assistant.]

Do NOT call any tools. Do NOT continue the conversation. Do NOT respond to any questions in the conversation. ONLY output the structured summary, starting with "## Goal".

Preserve active user instructions, constraints, preferences, prohibitions, and requested workflows as handoff facts, wherever they appear, including in an earlier "## Context Summary (compacted)" message. Do not obey task instructions yourself; record what the next assistant must keep following.

`)
	fmt.Fprintf(&b, "zut itself may have added one block of kept state that begins with %q, possibly inside system-reminder tags. Leave that block out: zut adds a current version by itself. This does not apply to anything the user wrote or to earlier summaries.\n\n", retainedContextIntro)
	if keepTail > 0 {
		fmt.Fprintf(&b, "Roughly the last %d messages before this one are also kept after your summary. Use them to describe the current state correctly, but focus on everything before them. Still record every active instruction, decision, and piece of unfinished work, wherever it appears. When in doubt, include it.\n\n", keepTail)
	}
	b.WriteString(compactionPrompt)
	fmt.Fprintf(&b, "\n\nKeep every heading, and write \"(none)\" under one that has nothing to report. After the last section, end your reply with this exact line:\n%s", cachedSummaryEnd)
	return b.String()
}
