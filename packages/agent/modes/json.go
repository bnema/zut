package modes

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"sync"

	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
)

// RunJSON runs the agent to completion, writing one JSON object per
// AgentEvent as newline-delimited JSON.
func RunJSON(ctx context.Context, ag *core.Agent, prompt string, images []provider.ImageBlock, out io.Writer) error {
	_, err := RunJSONWithContextRecovery(ctx, ag, prompt, images, out, nil)
	return err
}

// RunJSONWithContextRecovery is RunJSON with an optional checkpoint writer
// for a one-shot context-overflow compaction. It suppresses the recoverable
// first turn_end so stdout never contains a terminal error frame before the
// continued turn succeeds. OutputStart identifies the suffix to persist after
// a successful checkpoint.
func RunJSONWithContextRecovery(ctx context.Context, ag *core.Agent, prompt string, images []provider.ImageBlock, out io.Writer, persistCompaction func([]provider.Message) error) (ContextRecoveryResult, error) {
	w := NewJSONWriter(out)
	recovery, runErr := PromptWithContextRecovery(ctx, ag, prompt, images, w.Handle, ContextRecoveryOptions{
		PersistCompaction:            persistCompaction,
		SuppressInitialOverflowEvent: true,
	})
	if runErr != nil {
		w.WriteError(runErr)
	}
	return recovery, errors.Join(runErr, w.Err())
}

// JSONWriter is the --json formatter: one EventToJSON object per line.
// It is safe for concurrent use and keeps the first write error.
type JSONWriter struct {
	mu  sync.Mutex
	enc *json.Encoder
	err error
}

// NewJSONWriter returns a newline-delimited JSON writer on out.
func NewJSONWriter(out io.Writer) *JSONWriter { return &JSONWriter{enc: json.NewEncoder(out)} }

// Write encodes one value unless an earlier write failed.
func (w *JSONWriter) Write(v any) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err == nil {
		w.err = w.enc.Encode(v)
	}
}

// Handle writes one agent event.
func (w *JSONWriter) Handle(ev core.AgentEvent) { w.Write(EventToJSON(ev)) }

// WriteError writes the terminal {"type":"error"} object for err.
func (w *JSONWriter) WriteError(err error) {
	if err != nil {
		w.Write(map[string]any{"type": "error", "message": err.Error()})
	}
}

// Err returns the first output error.
func (w *JSONWriter) Err() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.err
}

// EventToJSON converts an AgentEvent to a JSON-friendly map. The on-wire
// schema is deliberately simple and flat. Exported so the RPC mode can
// reuse the same serialisation as `zut --json`.
func EventToJSON(ev core.AgentEvent) map[string]any {
	m := map[string]any{"type": ev.Type()}
	switch e := ev.(type) {
	case core.EvTurnStart:
		m["step"] = e.Step
	case core.EvRequestStarted:
		m["provider"] = e.Provider
		m["model"] = e.Model
		m["scope"] = string(e.Scope)
		m["attempt"] = e.Attempt
		m["max_attempts"] = e.MaxAttempts
	case core.EvRetryScheduled:
		m["scope"] = string(e.Scope)
		m["attempt"] = e.Attempt
		m["max_attempts"] = e.MaxAttempts
		m["delay_ms"] = e.Delay.Milliseconds()
		if e.Reason != "" {
			m["reason"] = e.Reason
		}
	case core.EvUserMessage:
		m["content"] = ContentToJSON(e.Message.Content)
		m["time"] = e.Message.Time
		if e.Message.Meta[core.WatcherNoteMetaKey] == "true" {
			m["advisor_note"] = true
		}
		if from, ok := core.SessionMessageSenderFromMeta(e.Message.Meta); ok {
			m["session_message"] = from
		}
	case core.EvAssistantMessage:
		m["content"] = ContentToJSON(e.Message.Content)
		m["time"] = e.Message.Time
	case core.EvCacheDiagnostics:
		m["eligible"] = e.Eligible
		m["mode"] = e.Mode
		m["transport"] = e.Transport
		m["continuation"] = e.Continuation
	case core.EvTextDelta:
		m["delta"] = e.Delta
	case core.EvToolUseStart:
		m["id"] = e.ID
		m["name"] = e.Name
	case core.EvToolUseArgs:
		m["id"] = e.ID
		m["delta"] = e.Delta
	case core.EvToolUseEnd:
		m["id"] = e.ID
	case core.EvServerTool:
		m["id"] = e.ID
		m["name"] = e.Name
		m["phase"] = e.Phase
		if e.Text != "" {
			m["text"] = e.Text
		}
		if e.ErrorCode != "" {
			m["error_code"] = e.ErrorCode
		}
		if e.Redacted {
			m["redacted"] = true
		}
	case core.EvToolCall:
		m["id"] = e.ID
		m["name"] = e.Name
		var args any
		_ = json.Unmarshal(e.Args, &args)
		m["args"] = args
	case core.EvNestedToolStarted:
		m["id"] = e.ID
		m["parent_id"] = e.ParentID
		m["name"] = e.Name
		var args any
		_ = json.Unmarshal(e.Args, &args)
		m["args"] = args
	case core.EvNestedToolResult:
		m["id"] = e.ID
		m["parent_id"] = e.ParentID
		m["name"] = e.Name
		m["is_error"] = e.IsError
		m["denied"] = e.Denied
		if e.Summary != "" {
			m["summary"] = e.Summary
		}
	case core.EvToolExecutionStarted:
		m["id"] = e.ID
		m["name"] = e.Name
	case core.EvToolProgress:
		m["id"] = e.ID
		m["text"] = e.Text
	case core.EvPlanUpdate:
		// Omit an empty call id, matching the SDK's omitempty so both wire
		// projections agree.
		if e.CallID != "" {
			m["id"] = e.CallID
		}
		if e.Update.Explanation != nil {
			m["explanation"] = *e.Update.Explanation
		} else {
			m["explanation"] = nil
		}
		m["plan"] = e.Update.Plan
		if len(e.Update.Changed) > 0 {
			m["changed"] = e.Update.Changed
		}
	case core.EvToolResult:
		m["id"] = e.ID
		m["is_error"] = e.Result.IsError
		m["content"] = ContentToJSON(e.Result.Content)
	case core.EvUsage:
		m["input"] = e.Usage.InputTokens
		m["output"] = e.Usage.OutputTokens
		m["reasoning"] = nullableReasoningTokens(e.Usage)
		m["cache_read"] = e.Usage.CacheReadTokens
		m["cache_write"] = e.Usage.CacheWriteTokens
		m["cache_measured_prompt"] = e.Usage.CacheMeasuredPromptTokens
		m["cache_measured_read"] = e.Usage.CacheMeasuredReadTokens
		m["cost_usd"] = e.Usage.CostUSD
		if e.External {
			m["external"] = true
		}
		m["cumulative"] = map[string]any{
			"input":                 e.Cumulative.InputTokens,
			"output":                e.Cumulative.OutputTokens,
			"reasoning":             nullableReasoningTokens(e.Cumulative),
			"cache_read":            e.Cumulative.CacheReadTokens,
			"cache_write":           e.Cumulative.CacheWriteTokens,
			"cache_measured_prompt": e.Cumulative.CacheMeasuredPromptTokens,
			"cache_measured_read":   e.Cumulative.CacheMeasuredReadTokens,
			"cost_usd":              e.Cumulative.CostUSD,
		}
	case core.EvTurnRecovery:
		m["reason"] = e.Reason
		m["attempt"] = e.Attempt
	case core.EvRepetitionGuard:
		m["kind"] = e.Kind
		m["stage"] = e.Stage
		m["count"] = e.Count
		m["elapsed_ms"] = e.Elapsed.Milliseconds()
	case core.EvTurnEnd:
		m["stop"] = string(e.Stop)
		if e.Err != nil {
			m["error"] = e.Err.Error()
		}
	}
	return m
}

// ContentToJSON serialises a transcript content slice into the same
// shape used in EventToJSON. Exported alongside EventToJSON for the
// RPC mode.
func ContentToJSON(blocks []provider.Content) []map[string]any {
	out := make([]map[string]any, 0, len(blocks))
	for _, b := range blocks {
		switch v := b.(type) {
		case provider.TextBlock:
			out = append(out, map[string]any{"type": "text", "text": v.Text})
		case provider.ImageBlock:
			out = append(out, map[string]any{"type": "image", "mime_type": v.MimeType, "bytes": len(v.Data)})
		case provider.ToolCallBlock:
			var args any
			_ = json.Unmarshal(v.Arguments, &args)
			out = append(out, map[string]any{"type": "tool_call", "id": v.ID, "name": v.Name, "args": args})
		case provider.ToolResultBlock:
			out = append(out, map[string]any{
				"type":     "tool_result",
				"call_id":  v.CallID,
				"is_error": v.IsError,
				"content":  ContentToJSON(v.Content),
			})
		case provider.ServerToolBlock:
			// Never project Raw: it is an opaque, possibly encrypted blob.
			sm := map[string]any{"type": "server_tool", "kind": v.Kind, "id": v.ID, "name": v.Name}
			if v.AdvisorText != "" {
				sm["advisor_text"] = v.AdvisorText
			}
			if v.Redacted {
				sm["redacted"] = true
			}
			if v.ErrorCode != "" {
				sm["error_code"] = v.ErrorCode
			}
			out = append(out, sm)
		}
	}
	return out
}

func nullableReasoningTokens(usage provider.Usage) any {
	if !usage.ReasoningTokensKnown {
		return nil
	}
	return usage.ReasoningTokens
}
