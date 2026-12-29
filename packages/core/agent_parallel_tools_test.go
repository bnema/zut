package core

import (
	"cmp"
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bnema/zut/packages/provider"
)

// scriptedTool runs a test-provided function, keyed by the "id" argument.
type scriptedTool struct {
	parallel bool
	run      func(ctx context.Context, id string)
}

func (*scriptedTool) Name() string            { return "scripted" }
func (*scriptedTool) Description() string     { return "scripted" }
func (*scriptedTool) Schema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (s *scriptedTool) ParallelSafe() bool    { return s.parallel }
func (s *scriptedTool) Execute(ctx context.Context, raw json.RawMessage, _ func(string)) (ToolResult, error) {
	var args struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return ToolResult{}, err
	}
	s.run(ctx, args.ID)
	return ToolResult{Content: []provider.Content{provider.TextBlock{Text: args.ID}}}, nil
}

func scriptedCalls(calls ...[2]string) provider.Message {
	var msg provider.Message
	for _, c := range calls {
		msg.Content = append(msg.Content, provider.ToolCallBlock{ID: c[0], Name: c[1], Arguments: json.RawMessage(`{"id":"` + c[0] + `"}`)})
	}
	return msg
}

func resultTexts(t *testing.T, msg provider.Message) []string {
	t.Helper()
	var out []string
	for _, c := range msg.Content {
		block := c.(provider.ToolResultBlock)
		out = append(out, block.CallID+"="+block.Content[0].(provider.TextBlock).Text)
	}
	return out
}

// sleepingTool takes the given time per call. Inside synctest the clock is
// fake, so the elapsed time of a batch tells exactly what overlapped.
func sleepingTool(parallel bool, took func(id string) time.Duration) *scriptedTool {
	return &scriptedTool{parallel: parallel, run: func(_ context.Context, id string) { time.Sleep(took(id)) }}
}

func oneSecond(string) time.Duration { return time.Second }

func TestParallelToolCallsOverlapAndKeepCallOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		finished := make(chan string, 2)
		tool := &scriptedTool{parallel: true, run: func(_ context.Context, id string) {
			// The first call is the slowest one.
			if id == "1" {
				time.Sleep(2 * time.Second)
			} else {
				time.Sleep(time.Second)
			}
			finished <- id
		}}
		agent := NewAgent(nil, "test", "", Registry{"scripted": tool})
		var guarded, results []string
		agent.BeforeToolExecute = func(call provider.ToolCallBlock) (bool, string, json.RawMessage) {
			// Unsynchronized on purpose: the race detector fails if guards overlap.
			guarded = append(guarded, call.ID)
			return true, "", nil
		}
		start := time.Now()

		msg, hadError := agent.executeTools(t.Context(), scriptedCalls([2]string{"1", "scripted"}, [2]string{"2", "scripted"}), func(ev AgentEvent) {
			if r, ok := ev.(EvToolResult); ok {
				results = append(results, r.ID)
			}
		})

		if hadError {
			t.Fatalf("unexpected error: %+v", msg)
		}
		if took := time.Since(start); took != 2*time.Second {
			t.Fatalf("batch took %v, want the slowest call only", took)
		}
		if first := <-finished; first != "2" {
			t.Fatalf("first finished = %s", first)
		}
		if got := resultTexts(t, msg); !slices.Equal(got, []string{"1=1", "2=2"}) {
			t.Fatalf("results = %v", got)
		}
		if !slices.Equal(guarded, []string{"1", "2"}) || !slices.Equal(results, []string{"1", "2"}) {
			t.Fatalf("guarded = %v, result events = %v", guarded, results)
		}
	})
}

func TestSerialToolCallSeparatesParallelBatches(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		agent := NewAgent(nil, "test", "", Registry{
			"read":  sleepingTool(true, oneSecond),
			"write": sleepingTool(false, oneSecond),
		})
		start := time.Now()

		agent.executeTools(t.Context(), scriptedCalls(
			[2]string{"1", "read"}, [2]string{"2", "read"}, [2]string{"3", "write"}, [2]string{"4", "read"},
		), func(AgentEvent) {})

		// [1 2], then [3] alone, then [4].
		if took := time.Since(start); took != 3*time.Second {
			t.Fatalf("calls took %v, want 3s", took)
		}
	})
}

func TestParallelToolCallsAreBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		agent := NewAgent(nil, "test", "", Registry{"read": sleepingTool(true, oneSecond)})
		var calls [][2]string
		for i := range MaxParallelToolCalls + 1 {
			calls = append(calls, [2]string{strconv.Itoa(i), "read"})
		}
		start := time.Now()

		agent.executeTools(t.Context(), scriptedCalls(calls...), func(AgentEvent) {})

		if took := time.Since(start); took != 2*time.Second {
			t.Fatalf("calls took %v, want 2s", took)
		}
	})
}

func TestQueuedInputDoesNotSplitParallelBatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var agent *Agent
		ran := make(chan string, 3)
		run := func(_ context.Context, id string) {
			if id == "1" {
				agent.QueueMessage("new direction", nil)
			}
			ran <- id
		}
		agent = NewAgent(nil, "test", "", Registry{
			"read":  &scriptedTool{parallel: true, run: run},
			"write": &scriptedTool{run: run},
		})

		msg, _ := agent.executeTools(t.Context(), scriptedCalls(
			[2]string{"1", "read"}, [2]string{"2", "read"}, [2]string{"3", "write"},
		), func(AgentEvent) {})

		if len(ran) != 2 {
			t.Fatalf("executed %d calls, want the whole parallel batch only", len(ran))
		}
		if got := resultTexts(t, msg)[2]; !strings.HasPrefix(got, "3=Skipped:") {
			t.Fatalf("third result = %q", got)
		}
	})
}

// nestedBatch is a parent tool that runs two "read" calls through InvokeAll.
type nestedBatch struct {
	scriptedTool
	outcomes chan []NestedOutcome
	second   string // name of the second call, "read" when empty
}

func (n *nestedBatch) Execute(ctx context.Context, _ json.RawMessage, _ func(string)) (ToolResult, error) {
	inv, _ := NestedInvokerFrom(ctx)
	// Codemode invokes from its own goroutine, which nothing recovers.
	done := make(chan []NestedOutcome)
	go func() {
		done <- inv.InvokeAll(ctx, []NestedCall{
			{Name: "read", Args: json.RawMessage(`{"id":"a"}`)},
			{Name: cmp.Or(n.second, "read"), Args: json.RawMessage(`{"id":"b"}`)},
		})
	}()
	n.outcomes <- <-done
	return ToolResult{}, nil
}

func TestNestedInvokeAllOverlapsAndKeepsCallOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent := &nestedBatch{outcomes: make(chan []NestedOutcome, 1)}
		agent := NewAgent(nil, "test", "", Registry{"batch": parent, "read": sleepingTool(true, oneSecond)})
		start := time.Now()

		agent.executeTools(t.Context(), scriptedCalls([2]string{"1", "batch"}), func(AgentEvent) {})

		if took := time.Since(start); took != time.Second {
			t.Fatalf("nested calls took %v, want 1s", took)
		}
		var got []string
		for _, out := range <-parent.outcomes {
			got = append(got, out.ID+"="+out.Result.Content[0].(provider.TextBlock).Text)
		}
		if !slices.Equal(got, []string{"1/1=a", "1/2=b"}) {
			t.Fatalf("outcomes = %v", got)
		}
	})
}

func TestCancelledBatchStartsNoMoreCalls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		ran := make(chan string, 3)
		tool := &scriptedTool{parallel: true, run: func(_ context.Context, id string) { ran <- id }}
		agent := NewAgent(nil, "test", "", Registry{"read": tool})
		agent.BeforeToolExecute = func(provider.ToolCallBlock) (bool, string, json.RawMessage) {
			cancel()
			return true, "", nil
		}

		msg, _ := agent.executeTools(ctx, scriptedCalls(
			[2]string{"1", "read"}, [2]string{"2", "read"}, [2]string{"3", "read"},
		), func(AgentEvent) {})

		if len(ran) != 0 {
			t.Fatalf("executed %d calls after cancellation", len(ran))
		}
		if got := resultTexts(t, msg); len(got) != 3 || !strings.HasPrefix(got[0], "1=aborted:") || !strings.HasPrefix(got[2], "3=aborted:") {
			t.Fatalf("results = %v", got)
		}
	})
}

func TestNestedInvokeAllRefusesSerialToolsBeforeRunningAny(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ran := make(chan string, 2)
		record := func(_ context.Context, id string) { ran <- id }
		parent := &nestedBatch{outcomes: make(chan []NestedOutcome, 1), second: "write"}
		agent := NewAgent(nil, "test", "", Registry{
			"batch": parent,
			"read":  &scriptedTool{parallel: true, run: record},
			"write": &scriptedTool{run: record},
		})

		agent.executeTools(t.Context(), scriptedCalls([2]string{"1", "batch"}), func(AgentEvent) {})

		outcomes := <-parent.outcomes
		if len(ran) != 0 || len(outcomes) != 2 || !outcomes[0].Result.IsError || !outcomes[1].Result.IsError {
			t.Fatalf("ran %d calls, outcomes = %+v", len(ran), outcomes)
		}
	})
}

func TestNestedInvokeAllPublishesResultsInCallOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent := &nestedBatch{outcomes: make(chan []NestedOutcome, 1)}
		// The first call is the slowest one.
		slowFirst := func(id string) time.Duration {
			if id == "a" {
				return 2 * time.Second
			}
			return time.Second
		}
		agent := NewAgent(nil, "test", "", Registry{"batch": parent, "read": sleepingTool(true, slowFirst)})
		var published []string

		agent.executeTools(t.Context(), scriptedCalls([2]string{"1", "batch"}), func(ev AgentEvent) {
			if r, ok := ev.(EvNestedToolResult); ok {
				published = append(published, r.ID)
			}
		})

		if !slices.Equal(published, []string{"1/1", "1/2"}) {
			t.Fatalf("published = %v", published)
		}
	})
}

type usageTool struct{ scriptedTool }

func (u *usageTool) Execute(ctx context.Context, raw json.RawMessage, progress func(string)) (ToolResult, error) {
	res, err := u.scriptedTool.Execute(ctx, raw, progress)
	res.Usage = &provider.Usage{InputTokens: 1}
	return res, err
}

func TestParallelToolUsageTotalsGrowInCallOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		slowFirst := func(id string) time.Duration {
			if id == "1" {
				return 2 * time.Second
			}
			return time.Second
		}
		agent := NewAgent(nil, "test", "", Registry{"read": &usageTool{*sleepingTool(true, slowFirst)}})
		var totals []int
		agent.OnUsage = func(u provider.Usage) { totals = append(totals, u.InputTokens) }

		agent.executeTools(t.Context(), scriptedCalls([2]string{"1", "read"}, [2]string{"2", "read"}), func(AgentEvent) {})

		if !slices.Equal(totals, []int{1, 2}) {
			t.Fatalf("totals = %v", totals)
		}
	})
}

// writingTool is parallel-safe for the test only and reports a changed file.
type writingTool struct{ scriptedTool }

func (w *writingTool) Execute(ctx context.Context, raw json.RawMessage, progress func(string)) (ToolResult, error) {
	res, err := w.scriptedTool.Execute(ctx, raw, progress)
	res.Context.Mutates = []string{"file"}
	return res, err
}

func TestNestedResultObserverPanicFailsOnlyThatCall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent := &nestedBatch{outcomes: make(chan []NestedOutcome, 1)}
		agent := NewAgent(nil, "test", "", Registry{"batch": parent, "read": &writingTool{*sleepingTool(true, oneSecond)}})
		var published []string

		agent.executeTools(t.Context(), scriptedCalls([2]string{"1", "batch"}), func(ev AgentEvent) {
			if r, ok := ev.(EvNestedToolResult); ok {
				published = append(published, r.ID)
				if r.ID == "1/1" {
					panic("observer")
				}
			}
		})

		outcomes := <-parent.outcomes
		if !outcomes[0].Result.IsError || outcomes[1].Result.IsError || !slices.Equal(published, []string{"1/1", "1/2"}) {
			t.Fatalf("published = %v, outcomes = %+v", published, outcomes)
		}
		// The failed call still ran: what it changed must stay known.
		if failed := outcomes[0]; !slices.Equal(failed.Result.Context.Mutates, []string{"file"}) || failed.Step.Name != "read" || !failed.Step.IsError {
			t.Fatalf("recovered outcome = %+v", failed)
		}
	})
}

func TestCancellationStopsLaterSerialCalls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		ran := make(chan string, 2)
		record := func(_ context.Context, id string) {
			cancel()
			ran <- id
		}
		agent := NewAgent(nil, "test", "", Registry{"write": &scriptedTool{run: record}})

		msg, _ := agent.executeTools(ctx, scriptedCalls([2]string{"1", "write"}, [2]string{"2", "write"}), func(AgentEvent) {})

		if len(ran) != 1 || !strings.HasPrefix(resultTexts(t, msg)[1], "2=aborted:") {
			t.Fatalf("executed %d calls, results = %v", len(ran), resultTexts(t, msg))
		}
	})
}

func TestDeniedCallDoesNotStopItsBatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		agent := NewAgent(nil, "test", "", Registry{"read": sleepingTool(true, oneSecond)})
		agent.BeforeToolExecute = func(call provider.ToolCallBlock) (bool, string, json.RawMessage) {
			return call.ID != "2", "no", nil
		}

		msg, _ := agent.executeTools(t.Context(), scriptedCalls(
			[2]string{"1", "read"}, [2]string{"2", "read"}, [2]string{"3", "read"},
		), func(AgentEvent) {})

		if got := resultTexts(t, msg); !slices.Equal(got, []string{"1=1", "2=no", "3=3"}) {
			t.Fatalf("results = %v", got)
		}
	})
}
