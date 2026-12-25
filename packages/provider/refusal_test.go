package provider

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const anthTextSSE = "event: content_block_start\ndata: {\"index\":0,\"content_block\":{\"type\":\"text\"}}\n\n" +
	"event: content_block_delta\ndata: {\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"partial\"}}\n\n" +
	"event: content_block_stop\ndata: {\"index\":0}\n\n"

const anthToolSSE = "event: content_block_start\ndata: {\"index\":1,\"content_block\":{\"type\":\"tool_use\",\"id\":\"t1\",\"name\":\"probe\"}}\n\n" +
	"event: content_block_delta\ndata: {\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{}\"}}\n\n" +
	"event: content_block_stop\ndata: {\"index\":1}\n\n"

func anthropicStop(t *testing.T, content, delta string) EventDone {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		w.Header().Set("request-id", "req_synthetic")
		_, _ = io.WriteString(w, "event: message_start\ndata: {\"message\":{\"usage\":{\"input_tokens\":7}}}\n\n"+
			content+
			"event: message_delta\ndata: {\"delta\":"+delta+"}\n\n"+
			"event: message_stop\ndata: {}\n\n")
	}))
	t.Cleanup(server.Close)
	events, err := NewAnthropic("synthetic", server.URL).Stream(context.Background(), Request{Model: "claude-opus-5-6"})
	if err != nil {
		t.Fatal(err)
	}
	return lastDone(t, events)
}

func lastDone(t *testing.T, events <-chan Event) EventDone {
	t.Helper()
	var done EventDone
	seen := false
	for ev := range events {
		if d, ok := ev.(EventDone); ok {
			done, seen = d, true
		}
	}
	if !seen {
		t.Fatal("no done event")
	}
	return done
}

func TestAnthropicRefusal(t *testing.T) {
	const details = `{"stop_reason":"refusal","stop_details":{"type":"refusal","category":"cyber","explanation":"Declined."}}`
	for _, tc := range []struct {
		name, content, delta, category, explanation string
	}{
		{"empty", "", details, "cyber", "Declined."},
		{"partial_text", anthTextSSE, details, "cyber", "Declined."},
		{"complete_tool_use", anthTextSSE + anthToolSSE, details, "cyber", "Declined."},
		{"null_details", "", `{"stop_reason":"refusal","stop_details":null}`, "", ""},
		{"absent_details", "", `{"stop_reason":"refusal"}`, "", ""},
		{"null_fields", "", `{"stop_reason":"refusal","stop_details":{"type":"refusal","category":null,"explanation":null}}`, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			done := anthropicStop(t, tc.content, tc.delta)
			var refusal *RefusalError
			if done.Stop != StopError || !errors.As(done.Err, &refusal) {
				t.Fatalf("done = %q, %v; want StopError with RefusalError", done.Stop, done.Err)
			}
			want := RefusalError{Provider: "anthropic", StopReason: "refusal", Category: tc.category, Explanation: tc.explanation, RequestID: "req_synthetic"}
			if *refusal != want {
				t.Fatalf("refusal = %+v, want %+v", *refusal, want)
			}
			if len(done.Message.Content) != 0 {
				t.Fatalf("content = %+v, want none", done.Message.Content)
			}
		})
	}
}

func TestAnthropicOtherStopReasons(t *testing.T) {
	for _, tc := range []struct {
		name, content, reason string
		stop                  StopReason
		wantErr               bool
	}{
		{"window_empty", "", "model_context_window_exceeded", StopError, true},
		{"window_text", anthTextSSE, "model_context_window_exceeded", StopLength, false},
		{"unknown_empty", "", "brand_new", StopError, true},
		{"unknown_text", anthTextSSE, "brand_new", StopEnd, false},
		{"end_turn_empty", "", "end_turn", StopEnd, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			done := anthropicStop(t, tc.content, `{"stop_reason":"`+tc.reason+`"}`)
			if done.Stop != tc.stop || (done.Err != nil) != tc.wantErr {
				t.Fatalf("done = %q, %v; want %q, error %v", done.Stop, done.Err, tc.stop, tc.wantErr)
			}
			if !tc.wantErr {
				return
			}
			var unknown *StopReasonError
			want := StopReasonError{Provider: "anthropic", StopReason: tc.reason, RequestID: "req_synthetic"}
			if !errors.As(done.Err, &unknown) || *unknown != want {
				t.Fatalf("error = %#v, want %+v", done.Err, want)
			}
			for _, part := range []string{tc.reason, "req_synthetic"} {
				if !strings.Contains(done.Err.Error(), part) {
					t.Fatalf("error %q does not name %q", done.Err, part)
				}
			}
		})
	}
}

func TestRefusalErrorText(t *testing.T) {
	full := (&RefusalError{Provider: "anthropic", Category: "cyber", Explanation: "Why."}).Error()
	for _, want := range []string{"safety filter", "cyber", "Why.", "/model", "ephrase"} {
		if !strings.Contains(full, want) {
			t.Fatalf("%q misses %q", full, want)
		}
	}
	if strings.Contains(full, "request ID") || strings.Contains(full, "no reason") {
		t.Fatalf("unexpected parts in %q", full)
	}
	bare := (&RefusalError{Provider: "anthropic", RequestID: "req_1"}).Error()
	for _, want := range []string{"gave no reason", "request ID: req_1", "/model"} {
		if !strings.Contains(bare, want) {
			t.Fatalf("%q misses %q", bare, want)
		}
	}
	if strings.Contains(bare, "category") {
		t.Fatalf("%q names an absent category", bare)
	}
	extraction := (&RefusalError{Provider: "anthropic", Category: "reasoning_extraction"}).Error()
	if strings.Contains(extraction, "/model") || !strings.Contains(extraction, "Rephrase") {
		t.Fatalf("reasoning_extraction text = %q", extraction)
	}
}

func TestRefusalClassification(t *testing.T) {
	// Provider prose must not be read as another failure.
	err := fmt.Errorf("turn: %w", &RefusalError{Provider: "anthropic", Explanation: "maximum context length, http 429"})
	if got := ErrorCategory(err); got != "refusal" {
		t.Fatalf("category = %q, want refusal", got)
	}
	if IsContextOverflowError(err) {
		t.Fatal("refusal classified as context overflow")
	}
}

// bedrockEvent frames one event-stream message; CRCs are not validated.
func bedrockEvent(eventType, payload string) []byte {
	header := []byte{byte(len(":event-type"))}
	header = append(header, ":event-type"...)
	header = append(header, 7)
	header = binary.BigEndian.AppendUint16(header, uint16(len(eventType)))
	header = append(header, eventType...)
	out := binary.BigEndian.AppendUint32(nil, uint32(16+len(header)+len(payload)))
	out = binary.BigEndian.AppendUint32(out, uint32(len(header)))
	out = append(out, 0, 0, 0, 0)
	out = append(out, header...)
	out = append(out, payload...)
	return append(out, 0, 0, 0, 0)
}

func TestBedrockRefusalStopReasons(t *testing.T) {
	for _, reason := range []string{"refusal", "guardrail_intervened", "content_filtered"} {
		t.Run(reason, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("x-amzn-requestid", "amzn-synthetic")
				_, _ = w.Write(bedrockEvent("contentBlockDelta", `{"contentBlockIndex":0,"delta":{"text":"partial"}}`))
				_, _ = w.Write(bedrockEvent("contentBlockStop", `{"contentBlockIndex":0}`))
				_, _ = w.Write(bedrockEvent("messageStop", `{"stopReason":"`+reason+`"}`))
				_, _ = w.Write(bedrockEvent("metadata", `{"usage":{"inputTokens":3}}`))
			}))
			t.Cleanup(server.Close)
			client := &bedrockClient{bearerToken: "synthetic", region: "us-east-1", baseURL: server.URL, http: server.Client()}
			events, err := client.Stream(context.Background(), Request{Model: "anthropic.claude-sonnet-4-5"})
			if err != nil {
				t.Fatal(err)
			}
			done := lastDone(t, events)
			var refusal *RefusalError
			if done.Stop != StopError || !errors.As(done.Err, &refusal) || *refusal != (RefusalError{Provider: "amazon-bedrock", StopReason: reason, RequestID: "amzn-synthetic"}) {
				t.Fatalf("done = %q, %v; want StopError with RefusalError", done.Stop, done.Err)
			}
			if len(done.Message.Content) != 0 {
				t.Fatalf("content = %+v, want none", done.Message.Content)
			}
		})
	}
}

func bedrockDone(t *testing.T, frames ...[]byte) EventDone {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("x-amzn-requestid", "amzn-synthetic")
		for _, frame := range frames {
			_, _ = w.Write(frame)
		}
	}))
	t.Cleanup(server.Close)
	client := &bedrockClient{bearerToken: "synthetic", region: "us-east-1", baseURL: server.URL, http: server.Client()}
	events, err := client.Stream(context.Background(), Request{Model: "anthropic.claude-sonnet-4-5"})
	if err != nil {
		t.Fatal(err)
	}
	return lastDone(t, events)
}

func TestBedrockExceptionAfterRefusalKeepsRefusal(t *testing.T) {
	// A frame whose only header is :message-type = exception.
	header := append([]byte{byte(len(":message-type"))}, ":message-type"...)
	header = append(header, 7, 0, byte(len("exception")))
	header = append(header, "exception"...)
	frame := binary.BigEndian.AppendUint32(nil, uint32(16+len(header)+2))
	frame = binary.BigEndian.AppendUint32(frame, uint32(len(header)))
	frame = append(append(append(frame, 0, 0, 0, 0), header...), '{', '}', 0, 0, 0, 0)

	done := bedrockDone(t, bedrockEvent("messageStop", `{"stopReason":"refusal"}`), frame)
	var refusal *RefusalError
	if !errors.As(done.Err, &refusal) {
		t.Fatalf("err = %v, want the refusal", done.Err)
	}
}

func TestBedrockOtherStopReasons(t *testing.T) {
	for _, tc := range []struct {
		reason  string
		text    bool
		stop    StopReason
		wantErr bool
	}{
		{"stop_sequence", false, StopEnd, false},
		{"model_context_window_exceeded", true, StopLength, false},
		{"model_context_window_exceeded", false, StopError, true},
		{"brand_new", true, StopEnd, false},
		{"brand_new", false, StopError, true},
	} {
		t.Run(fmt.Sprintf("%s_text_%v", tc.reason, tc.text), func(t *testing.T) {
			var frames [][]byte
			if tc.text {
				frames = append(frames, bedrockEvent("contentBlockDelta", `{"contentBlockIndex":0,"delta":{"text":"partial"}}`),
					bedrockEvent("contentBlockStop", `{"contentBlockIndex":0}`))
			}
			done := bedrockDone(t, append(frames, bedrockEvent("messageStop", `{"stopReason":"`+tc.reason+`"}`))...)
			if done.Stop != tc.stop || (done.Err != nil) != tc.wantErr {
				t.Fatalf("done = %q, %v; want %q, error %v", done.Stop, done.Err, tc.stop, tc.wantErr)
			}
			var unknown *StopReasonError
			want := StopReasonError{Provider: "amazon-bedrock", StopReason: tc.reason, RequestID: "amzn-synthetic"}
			if tc.wantErr && (!errors.As(done.Err, &unknown) || *unknown != want) {
				t.Fatalf("error = %#v, want %+v", done.Err, want)
			}
		})
	}
}
