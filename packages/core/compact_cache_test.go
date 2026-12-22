package core

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/bnema/zut/packages/provider"
)

const cachedTestSummary = `## Goal
ship it

## Active Instructions & Preferences
- (none)

## Progress
### Done
- [x] all

### In Progress
- [ ] review

### Blocked
- (none)

## Key Decisions
- **None**: n/a

## Next Steps
1. nothing

## Critical Context
- (none)`

const cachedTestReply = cachedTestSummary + "\n\n" + cachedSummaryEnd

// cachedTurn scripts a turn whose prompt the provider reports as cached.
func cachedTurn(text string) []provider.Event {
	return append([]provider.Event{provider.EventUsage{Usage: provider.Usage{InputTokens: 1, CacheReadTokens: 100, CacheWriteTokens: 10}}}, assistantDone(text)...)
}

// warmCompactionAgent returns an agent that has completed one cached turn, so
// the client's next scripts answer the compaction requests.
func warmCompactionAgent(t *testing.T, scripts ...[]provider.Event) (*Agent, *predictTestClient) {
	t.Helper()
	client := &predictTestClient{scripts: append([][]provider.Event{cachedTurn("ok")}, scripts...)}
	agent := newPredictAgent(t, client)
	if err := agent.Prompt(context.Background(), "next", nil, nil); err != nil {
		t.Fatal(err)
	}
	return agent, client
}

func isSerializedCompaction(req provider.Request) bool {
	return req.System == summarizationSystem && len(req.Messages) == 1
}

func summaryText(t *testing.T, agent *Agent) string {
	t.Helper()
	for _, message := range agent.Messages() {
		if isCompactionSummary(message) {
			return textFromMessage(message)
		}
	}
	t.Fatal("transcript has no compaction summary")
	return ""
}

func TestCompactExtendsCachedTurnPrefix(t *testing.T) {
	agent, client := warmCompactionAgent(t, assistantDone("Here it is:\n\n"+cachedTestReply))
	before := agent.Messages()

	var deltas []string
	summary, err := agent.Compact(context.Background(), 1, func(delta string) { deltas = append(deltas, delta) })
	if err != nil {
		t.Fatal(err)
	}
	if summary != cachedTestSummary {
		t.Fatalf("summary = %q", summary)
	}
	if !reflect.DeepEqual(deltas, []string{cachedTestSummary}) {
		t.Fatalf("deltas = %q", deltas)
	}
	if len(client.requests) != 2 {
		t.Fatalf("requests = %d, want the turn and one compaction", len(client.requests))
	}
	turn, compaction := client.requests[0], client.requests[1]
	if !reflect.DeepEqual(requestShape(turn), requestShape(compaction)) {
		t.Fatalf("request shape changed:\n%+v\n%+v", requestShape(turn), requestShape(compaction))
	}
	if n := len(turn.Messages); !reflect.DeepEqual(turn.Messages, compaction.Messages[:n]) {
		t.Fatal("compaction does not extend the turn's messages")
	}
	last := compaction.Messages[len(compaction.Messages)-1]
	if last.Role != provider.RoleUser || textFromMessage(last) != cachedCompactionPrompt(1) {
		t.Fatalf("last message = %+v", last)
	}
	if got := summaryText(t, agent); !strings.HasSuffix(got, cachedTestSummary) {
		t.Fatalf("stored summary = %q", got)
	}
	after := agent.Messages()
	if got, want := textFromMessage(after[len(after)-1]), textFromMessage(before[len(before)-1]); got != want {
		t.Fatalf("kept tail = %q, want %q", got, want)
	}
	if compaction.Context.CacheSessionID != turn.Context.CacheSessionID {
		t.Fatal("compaction lost the cache affinity")
	}
}

func TestCompactRejectsUnusableCachedReply(t *testing.T) {
	toolCall := provider.ToolCallBlock{ID: "call", Name: "read"}
	for name, script := range map[string][]provider.Event{
		"continued the task":  assistantDone("Sure, next I will edit the file."),
		"missing section":     assistantDone(strings.Replace(cachedTestReply, "## Key Decisions", "## Notes", 1)),
		"repeated section":    assistantDone(cachedTestSummary + "\n\n" + cachedTestReply),
		"empty section":       assistantDone(strings.Replace(cachedTestReply, "ship it", "", 1)),
		"unfilled template":   assistantDone(compactionPrompt + "\n" + cachedSummaryEnd),
		"one placeholder":     assistantDone(strings.Replace(cachedTestReply, "ship it", "ship it\n[Current work]\n- [ ] [Current work]", 1)),
		"missing subsection":  assistantDone(strings.Replace(cachedTestReply, "### Blocked\n- (none)\n", "", 1)),
		"repeated subsection": assistantDone(strings.Replace(cachedTestReply, "### Blocked", "### Done\n- [x] again\n\n### Blocked", 1)),
		"swapped subsections": assistantDone(strings.NewReplacer("### Done", "### Blocked", "### Blocked", "### Done").Replace(cachedTestReply)),
		"marker in preamble":  assistantDone(cachedSummaryEnd + "\n" + cachedTestReply),
		"dropped connection":  assistantDone(cachedTestSummary),
		"inline end marker":   assistantDone(cachedTestSummary + " " + cachedSummaryEnd),
		"repeated marker":     assistantDone(cachedTestReply + "\nmore\n" + cachedSummaryEnd),
		"only commentary": {provider.EventTextDelta{Delta: cachedTestReply}, provider.EventDone{Stop: provider.StopEnd, Message: provider.Message{
			Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: cachedTestReply, Phase: provider.TextPhaseCommentary}},
		}}},
		"continued after": assistantDone(cachedTestReply + "\nNow I will edit the file."),
		"empty":           assistantDone(""),
		"no result":       {provider.EventTextDelta{Delta: cachedTestReply}},
		"cut off":         {provider.EventTextDelta{Delta: cachedTestReply}, provider.EventDone{Stop: provider.StopLength}},
		"asked the advisor": {provider.EventTextDelta{Delta: cachedTestReply}, provider.EventDone{Stop: provider.StopEnd, Message: provider.Message{
			Role: provider.RoleAssistant, Content: []provider.Content{provider.ServerToolBlock{ID: "srv"}, provider.TextBlock{Text: cachedTestReply}},
		}}},
		"called a tool": {provider.EventTextDelta{Delta: cachedTestReply}, provider.EventDone{Stop: provider.StopToolUse, Message: provider.Message{
			Role: provider.RoleAssistant, Content: []provider.Content{toolCall},
		}}},
		"request rejected":  {provider.EventDone{Stop: provider.StopError, Err: errors.New("anthropic: http 400: invalid request")}},
		"context too large": {provider.EventDone{Stop: provider.StopError, Err: errors.New("maximum context length exceeded")}},
	} {
		t.Run(name, func(t *testing.T) {
			agent, client := warmCompactionAgent(t, script, assistantDone("serialized summary"))
			var deltas []string
			summary, err := agent.Compact(context.Background(), 1, func(delta string) { deltas = append(deltas, delta) })
			if err != nil {
				t.Fatal(err)
			}
			if summary != "serialized summary" || !reflect.DeepEqual(deltas, []string{"serialized summary"}) {
				t.Fatalf("summary = %q, deltas = %q", summary, deltas)
			}
			if len(client.requests) != 3 || !isSerializedCompaction(client.requests[2]) {
				t.Fatalf("requests = %d, want a serialized fallback", len(client.requests))
			}
		})
	}
}

func TestCompactDoesNotRepeatSharedFailures(t *testing.T) {
	for _, failure := range []error{
		errors.New("anthropic: http 429: rate limited"),
		errors.New("anthropic: http 529: overloaded_error"),
		errors.New("openai: insufficient_quota"),
		errors.New("anthropic rate_limit_error: limit reached"),
		errors.New("codex error: rate_limit_exceeded"),
		context.Canceled,
	} {
		t.Run(failure.Error(), func(t *testing.T) {
			agent, client := warmCompactionAgent(t, []provider.Event{provider.EventDone{Stop: provider.StopError, Err: failure}})
			before := agent.Messages()
			if _, err := agent.Compact(context.Background(), 1, nil); !errors.Is(err, failure) {
				t.Fatalf("err = %v, want %v", err, failure)
			}
			if len(client.requests) != 2 {
				t.Fatalf("requests = %d, want no fallback", len(client.requests))
			}
			if !reflect.DeepEqual(agent.Messages(), before) {
				t.Fatal("failed compaction changed the transcript")
			}
		})
	}
}

func TestCompactSerializesWithoutWarmPrefix(t *testing.T) {
	for name, change := range map[string]func(*Agent){
		"model changed":       func(a *Agent) { a.Model = "other" },
		"reasoning changed":   func(a *Agent) { a.Reasoning = "low" },
		"system changed":      func(a *Agent) { a.SetSystemPrompt("other") },
		"transcript replaced": func(a *Agent) { a.SetMessages(a.Messages()) },
		"transcript restored": func(a *Agent) { a.RestoreMessages(a.Messages()) },
		"earlier message changed": func(a *Agent) {
			a.messages[0] = textMessage(provider.RoleUser, "edited")
		},
		"tool activated": func(a *Agent) {
			message := textMessage(provider.RoleUser, "new tool")
			message.AddedToolNames = []string{"deferred"}
			a.messages = append(a.messages, message)
		},
		"reply replaced": func(a *Agent) {
			a.messages[len(a.messages)-1] = textMessage(provider.RoleUser, "other")
		},
		"reply removed": func(a *Agent) {
			a.messages = a.messages[:len(a.messages)-1]
		},
		"clock moved back": func(a *Agent) {
			a.promptCache.sentAt = a.promptCache.sentAt.Add(time.Hour)
		},
		"cache expired": func(a *Agent) {
			a.promptCache.sentAt = a.promptCache.sentAt.Add(-provider.DefaultPromptCacheLifetime)
		},
	} {
		t.Run(name, func(t *testing.T) {
			agent, client := warmCompactionAgent(t, assistantDone("serialized summary"))
			change(agent)
			if _, err := agent.Compact(context.Background(), 1, nil); err != nil {
				t.Fatal(err)
			}
			if len(client.requests) != 2 || !isSerializedCompaction(client.requests[1]) {
				t.Fatal("compaction did not use the serialized transcript")
			}
		})
	}
}

// A callback that replaces the transcript while the reply is delivered must
// not have the cache state put back afterwards.
func TestCompactIgnoresTurnReplacedDuringDelivery(t *testing.T) {
	client := &predictTestClient{scripts: [][]provider.Event{cachedTurn("ok"), assistantDone("serialized summary")}}
	agent := newPredictAgent(t, client)
	if err := agent.Prompt(context.Background(), "next", nil, func(event AgentEvent) {
		if _, ok := event.(EvAssistantMessage); ok {
			agent.SetMessages(agent.Messages())
		}
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := agent.Compact(context.Background(), 1, nil); err != nil {
		t.Fatal(err)
	}
	if !isSerializedCompaction(client.requests[1]) {
		t.Fatal("compaction extended a replaced transcript")
	}
}

// The choice depends only on what a provider reports, not on which one it is.
func TestCompactFollowsReportedCacheUsage(t *testing.T) {
	for name, tc := range map[string]struct {
		usage  provider.Usage
		cached bool
	}{
		"explicit cache writes":  {provider.Usage{InputTokens: 2, CacheReadTokens: 900, CacheWriteTokens: 98}, true},
		"first cache write":      {provider.Usage{InputTokens: 2, CacheWriteTokens: 998}, true},
		"automatic, reads only":  {provider.Usage{InputTokens: 300, CacheReadTokens: 700}, true},
		"just under half":        {provider.Usage{InputTokens: 51, CacheReadTokens: 50}, false},
		"only a small prefix":    {provider.Usage{InputTokens: 900, CacheReadTokens: 100}, false},
		"automatic, cache miss":  {provider.Usage{InputTokens: 1000, CacheMeasuredPromptTokens: 1000}, false},
		"no cache usage details": {provider.Usage{InputTokens: 1000}, false},
	} {
		t.Run(name, func(t *testing.T) {
			client := &predictTestClient{scripts: [][]provider.Event{
				append([]provider.Event{provider.EventUsage{Usage: tc.usage}}, assistantDone("ok")...),
				assistantDone(cachedTestReply),
			}}
			agent := newPredictAgent(t, client)
			if err := agent.Prompt(context.Background(), "next", nil, nil); err != nil {
				t.Fatal(err)
			}
			if _, err := agent.Compact(context.Background(), 1, nil); err != nil {
				t.Fatal(err)
			}
			if got := !isSerializedCompaction(client.requests[1]); got != tc.cached {
				t.Fatalf("extended the cached turn = %v, want %v", got, tc.cached)
			}
		})
	}
}

// The answer comes from the assembled message: commentary is not part of it,
// and a client may send no deltas.
func TestCompactReadsFinalAnswer(t *testing.T) {
	agent, client := warmCompactionAgent(t, []provider.Event{provider.EventDone{Stop: provider.StopEnd, Message: provider.Message{
		Role: provider.RoleAssistant, Content: []provider.Content{
			provider.TextBlock{Text: "## Goal\nthinking aloud\n", Phase: provider.TextPhaseCommentary},
			provider.TextBlock{Text: cachedTestReply, Phase: provider.TextPhaseFinal},
		},
	}}})
	summary, err := agent.Compact(context.Background(), 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if summary != cachedTestSummary || len(client.requests) != 2 {
		t.Fatalf("summary = %q after %d requests", summary, len(client.requests))
	}
}

// A sink that cancels on the first text must leave the transcript alone,
// whichever request the text came from.
func TestCompactCancelFromSink(t *testing.T) {
	for name, scripts := range map[string][][]provider.Event{
		"cached":     {assistantDone(cachedTestReply)},
		"serialized": {assistantDone("not a summary"), assistantDone("serialized summary")},
	} {
		t.Run(name, func(t *testing.T) {
			agent, _ := warmCompactionAgent(t, scripts...)
			before := agent.Messages()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if _, err := agent.Compact(ctx, 1, func(string) { cancel() }); !errors.Is(err, context.Canceled) {
				t.Fatalf("err = %v, want canceled", err)
			}
			if !reflect.DeepEqual(agent.Messages(), before) {
				t.Fatal("canceled compaction changed the transcript")
			}
		})
	}
}

func TestCompactRejectsUnfinishedSerializedReply(t *testing.T) {
	agent, _ := warmCompactionAgent(t, assistantDone("not a summary"), []provider.Event{provider.EventTextDelta{Delta: "partial"}})
	before := agent.Messages()
	if _, err := agent.Compact(context.Background(), 1, nil); err == nil {
		t.Fatal("Compact accepted a stream without a result")
	}
	if !reflect.DeepEqual(agent.Messages(), before) {
		t.Fatal("failed compaction changed the transcript")
	}
}

func TestCompactWithEventsHidesRejectedText(t *testing.T) {
	agent, _ := warmCompactionAgent(t, assistantDone("not a summary"), assistantDone("serialized summary"))
	var got []string
	if _, err := agent.CompactWithEvents(context.Background(), 1, func(event AgentEvent) {
		switch e := event.(type) {
		case EvAssistantStart:
			got = append(got, "start")
		case EvTextDelta:
			got = append(got, e.Delta)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if want := []string{"start", "start", "serialized summary"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("events = %q, want %q", got, want)
	}
}

// Canceling during the cached request must not start the serialized one.
func TestCompactCancelDuringCachedRequest(t *testing.T) {
	agent, client := warmCompactionAgent(t, []provider.Event{
		provider.EventUsage{Usage: provider.Usage{OutputTokens: 1}},
		provider.EventTextDelta{Delta: "## Goal"},
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	agent.OnUsage = func(provider.Usage) { cancel() }
	if _, err := agent.Compact(ctx, 1, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want canceled", err)
	}
	if len(client.requests) != 2 {
		t.Fatalf("requests = %d, want no fallback after cancel", len(client.requests))
	}
}

type longCacheClient struct{ predictTestClient }

func (*longCacheClient) PromptCacheLifetime(ttl string) time.Duration {
	if ttl == provider.PromptCacheTTL1h {
		return time.Hour
	}
	return provider.DefaultPromptCacheLifetime
}

func TestCompactUsesProviderCacheLifetime(t *testing.T) {
	client := &longCacheClient{predictTestClient{scripts: [][]provider.Event{cachedTurn("ok"), assistantDone(cachedTestReply)}}}
	agent := newPredictAgent(t, client)
	agent.CacheTTL = provider.PromptCacheTTL1h
	if err := agent.Prompt(context.Background(), "next", nil, nil); err != nil {
		t.Fatal(err)
	}
	agent.promptCache.sentAt = agent.promptCache.sentAt.Add(-30 * time.Minute)
	if _, err := agent.Compact(context.Background(), 1, nil); err != nil {
		t.Fatal(err)
	}
	if len(client.requests) != 2 || isSerializedCompaction(client.requests[1]) {
		t.Fatal("compaction ignored the provider's cache lifetime")
	}
}

// Both requests of a rejected cached compaction are billed, so both must reach
// the usage total.
func TestCompactCountsRejectedCachedUsage(t *testing.T) {
	usage := provider.EventUsage{Usage: provider.Usage{OutputTokens: 5}}
	agent, _ := warmCompactionAgent(t,
		append([]provider.Event{usage}, assistantDone("not a summary")...),
		append([]provider.Event{usage}, assistantDone("serialized summary")...))
	before := agent.Cost().OutputTokens
	if _, err := agent.Compact(context.Background(), 1, nil); err != nil {
		t.Fatal(err)
	}
	if got := agent.Cost().OutputTokens - before; got != 10 {
		t.Fatalf("compaction output tokens = %d, want 10", got)
	}
}

// The validator must track the format the prompt asks for.
func TestCompactionHeadingsMatchPrompt(t *testing.T) {
	var got []string
	for _, line := range strings.Split(compactionPrompt, "\n") {
		if strings.HasPrefix(line, "#") {
			got = append(got, line)
		}
	}
	if !reflect.DeepEqual(got, compactionHeadings) {
		t.Fatalf("prompt headings = %q, want %q", got, compactionHeadings)
	}
}
