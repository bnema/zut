package modes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
)

func TestRunJSONCompletionUserMessageIsValidJSONL(t *testing.T) {
	message := core.EvUserMessage{Message: provider.Message{
		Role:    provider.RoleUser,
		Content: []provider.Content{provider.TextBlock{Text: "[auto-subagents update] worker finished"}},
	}}
	var line bytes.Buffer
	if err := json.NewEncoder(&line).Encode(EventToJSON(message)); err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(line.Bytes()), &decoded); err != nil {
		t.Fatalf("completion event is not JSON: %v", err)
	}
	if decoded["type"] != "user_message" {
		t.Fatalf("event type = %#v, want user_message", decoded["type"])
	}
}

type failingJSONWriter struct{ err error }

func (w failingJSONWriter) Write([]byte) (int, error) { return 0, w.err }

func TestRunJSONPropagatesOutputErrors(t *testing.T) {
	providerErr := errors.New("provider unavailable")
	writerErr := errors.New("stdout unavailable")
	ag := core.NewAgent(&streamTestClient{err: providerErr}, "test-model", "", nil)
	_, err := RunJSONWithContextRecovery(context.Background(), ag, "hello", nil, failingJSONWriter{err: writerErr}, nil)
	if !errors.Is(err, providerErr) || !errors.Is(err, writerErr) {
		t.Fatalf("RunJSONWithContextRecovery error = %v, want provider and output errors", err)
	}
}

func TestRunJSONFailureEmitsOneErrorObject(t *testing.T) {
	client := &streamTestClient{err: errors.New("provider unavailable")}
	ag := core.NewAgent(client, "test-model", "", nil)
	var out bytes.Buffer
	_, err := RunJSONWithContextRecovery(context.Background(), ag, "hello", nil, &out, nil)
	if err == nil {
		t.Fatal("RunJSONWithContextRecovery unexpectedly succeeded")
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	errorObjects := 0
	for _, line := range lines {
		var decoded map[string]any
		if err := json.Unmarshal([]byte(line), &decoded); err != nil {
			t.Fatalf("invalid JSONL line %q: %v", line, err)
		}
		if decoded["type"] == "error" {
			errorObjects++
		}
	}
	if errorObjects != 1 {
		t.Fatalf("error objects = %d, want one; output=%q", errorObjects, out.String())
	}
}

func TestEventToJSONCacheDiagnosticsAreSanitized(t *testing.T) {
	event := EventToJSON(core.EvCacheDiagnostics{
		Eligible: true, Mode: "implicit", Transport: "websocket", Continuation: "incremental",
	})
	if event["type"] != "cache_diagnostics" || event["eligible"] != true || event["mode"] != "implicit" || event["transport"] != "websocket" || event["continuation"] != "incremental" {
		t.Fatalf("cache diagnostics event = %#v", event)
	}
	for _, forbidden := range []string{"prompt", "session_id", "thread_id", "request_body", "credential"} {
		if _, ok := event[forbidden]; ok {
			t.Fatalf("cache diagnostics leaked %q: %#v", forbidden, event)
		}
	}
}

func TestEventToJSONPlanUpdate(t *testing.T) {
	explanation := "Discovery complete"
	event := EventToJSON(core.EvPlanUpdate{CallID: "call-7", Update: core.PlanUpdate{
		Explanation: &explanation,
		Plan:        []core.PlanStep{{Step: "Implement", Status: core.PlanInProgress}},
		Changed:     []int{0},
	}})
	if changed, ok := event["changed"].([]int); !ok || len(changed) != 1 || changed[0] != 0 {
		t.Fatalf("changed = %#v, want [0]", event["changed"])
	}
	if event["type"] != "plan_update" || event["explanation"] != "Discovery complete" || event["id"] != "call-7" {
		t.Fatalf("plan event = %#v", event)
	}
	plan, ok := event["plan"].([]core.PlanStep)
	if !ok || len(plan) != 1 || plan[0].Status != core.PlanInProgress {
		t.Fatalf("plan payload = %#v", event["plan"])
	}
	withoutExplanation := EventToJSON(core.EvPlanUpdate{Update: core.PlanUpdate{Plan: []core.PlanStep{}}})
	if withoutExplanation["explanation"] != nil {
		t.Fatalf("missing explanation = %#v, want null", withoutExplanation["explanation"])
	}
	if _, ok := withoutExplanation["id"]; ok {
		t.Fatalf("missing call id = %#v, want omitted", withoutExplanation["id"])
	}
	if _, ok := withoutExplanation["changed"]; ok {
		t.Fatalf("full-list update changed = %#v, want omitted", withoutExplanation["changed"])
	}
}

func TestEventToJSONActivityLifecycle(t *testing.T) {
	request := EventToJSON(core.EvRequestStarted{
		Provider:    "anthropic",
		Model:       "claude-test",
		Scope:       core.RetryScopeProvider,
		Attempt:     2,
		MaxAttempts: 3,
	})
	if got, want := request["type"], "request_started"; got != want {
		t.Fatalf("type = %q, want %q", got, want)
	}
	for key, want := range map[string]any{
		"provider":     "anthropic",
		"model":        "claude-test",
		"scope":        "provider",
		"attempt":      2,
		"max_attempts": 3,
	} {
		if got := request[key]; got != want {
			t.Errorf("request[%q] = %#v, want %#v", key, got, want)
		}
	}

	retry := EventToJSON(core.EvRetryScheduled{
		Scope: core.RetryScopeAgent, Attempt: 2, MaxAttempts: 4, Delay: 1500 * time.Millisecond,
	})
	if got, want := retry["delay_ms"], int64(1500); got != want {
		t.Fatalf("delay_ms = %#v, want %#v", got, want)
	}
	if _, exists := retry["delay"]; exists {
		t.Fatal("retry event must not serialize a duration")
	}

	tool := EventToJSON(core.EvToolExecutionStarted{ID: "call-1", Name: "read"})
	if got, want := tool["type"], "tool_execution_started"; got != want {
		t.Fatalf("type = %q, want %q", got, want)
	}
	if tool["id"] != "call-1" || tool["name"] != "read" {
		t.Fatalf("tool event = %#v", tool)
	}
}

func TestJSONWriterNestedEvents(t *testing.T) {
	var out bytes.Buffer
	w := NewJSONWriter(&out)
	w.Handle(core.EvNestedToolStarted{ID: "p/1", ParentID: "p", Name: "read", Args: json.RawMessage(`{"path":"a"}`)})
	w.Handle(core.EvNestedToolResult{ID: "p/1", ParentID: "p", Name: "read", IsError: true, Denied: true, Summary: "denied\nreason"})
	w.Handle(core.EvNestedToolResult{ID: "p/2", ParentID: "p", Name: "read"})
	if err := w.Err(); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("lines=%d: %s", len(lines), out.String())
	}
	for idx, line := range lines {
		var got map[string]any
		if err := json.Unmarshal([]byte(line), &got); err != nil {
			t.Fatal(err)
		}
		if got["parent_id"] != "p" || got["name"] != "read" {
			t.Fatalf("event=%v", got)
		}
		switch idx {
		case 0:
			if got["type"] != "nested_tool_started" || got["id"] != "p/1" || got["args"].(map[string]any)["path"] != "a" {
				t.Fatalf("started=%v", got)
			}
		case 1:
			if got["type"] != "nested_tool_result" || got["id"] != "p/1" || got["is_error"] != true || got["denied"] != true || got["summary"] != "denied\nreason" {
				t.Fatalf("result=%v", got)
			}
		case 2:
			if got["type"] != "nested_tool_result" || got["id"] != "p/2" || got["is_error"] != false || got["denied"] != false {
				t.Fatalf("result=%v", got)
			}
			if _, ok := got["summary"]; ok {
				t.Fatalf("empty summary included: %v", got)
			}
		}
	}
}
