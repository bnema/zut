package provider

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/websocket"
)

func TestParseCodexHeaderLimits(t *testing.T) {
	h := http.Header{}
	h.Set("x-codex-primary-used-percent", "42.5")
	h.Set("x-codex-primary-window-minutes", "300")
	h.Set("x-codex-primary-reset-at", "1700000000")
	h.Set("x-codex-secondary-used-percent", "12")
	h.Set("x-codex-secondary-window-minutes", "10080")
	h.Set("x-codex-secondary-reset-at", "1700500000")
	// A model-specific family must not replace the default meter.
	h.Set("x-codex-other-primary-used-percent", "99")
	got := parseCodexHeaderLimits(ProviderOpenAICodex, h)
	want := &SubscriptionLimits{
		Provider:  ProviderOpenAICodex,
		Primary:   LimitWindow{Known: true, UsedPercent: 42.5, WindowMinutes: 300, ResetsAtUnix: 1700000000},
		Secondary: LimitWindow{Known: true, UsedPercent: 12, WindowMinutes: 10080, ResetsAtUnix: 1700500000},
	}
	if got == nil || *got != *want {
		t.Fatalf("limits = %#v, want %#v", got, want)
	}

	empty := http.Header{}
	empty.Set("x-codex-primary-used-percent", "0")
	empty.Set("x-codex-secondary-used-percent", "bogus")
	// An overflowing reset is unknown, not saturated.
	empty.Set("x-codex-primary-reset-at", "99999999999999999999")
	if got := parseCodexHeaderLimits(ProviderOpenAICodex, empty); got != nil {
		t.Fatalf("limits without data = %#v, want nil", got)
	}
}

func TestParseCodexEventLimits(t *testing.T) {
	tests := []struct {
		name string
		data string
		want *SubscriptionLimits
	}{
		{name: "other event", data: `{"type":"response.created"}`},
		{name: "invalid json", data: `{`},
		{name: "no windows", data: `{"type":"codex.rate_limits","rate_limits":{"primary":null,"secondary":null}}`},
		{name: "model-specific family", data: `{"type":"codex.rate_limits","metered_limit_name":"codex_other","rate_limits":{"primary":{"used_percent":5,"window_minutes":300}}}`},
		{
			name: "weekly primary with default family",
			data: `{"type":"codex.rate_limits","plan_type":"plus","limit_name":"Codex","rate_limits":{"primary":{"used_percent":42,"window_minutes":10080,"reset_at":1700000000},"secondary":null}}`,
			want: &SubscriptionLimits{Provider: ProviderOpenAICodex, Primary: LimitWindow{Known: true, UsedPercent: 42, WindowMinutes: 10080, ResetsAtUnix: 1700000000}},
		},
		{
			name: "window without length",
			data: `{"type":"codex.rate_limits","rate_limits":{"secondary":{"used_percent":1.0}}}`,
			want: &SubscriptionLimits{Provider: ProviderOpenAICodex, Secondary: LimitWindow{Known: true, UsedPercent: 1}},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := parseCodexEventLimits(ProviderOpenAICodex, test.data)
			if (got == nil) != (test.want == nil) || (got != nil && *got != *test.want) {
				t.Fatalf("limits = %#v, want %#v", got, test.want)
			}
		})
	}
}

func streamLimits(t *testing.T, client Client, req Request) *SubscriptionLimits {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stream, err := client.Stream(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	var limits *SubscriptionLimits
	var sawUsage, sawDone bool
	for ev := range stream {
		switch e := ev.(type) {
		case EventUsage:
			limits, sawUsage = e.Limits, true
		case EventDone:
			if e.Err != nil {
				t.Fatalf("stream failed: %v", e.Err)
			}
			sawDone = true
		}
	}
	if !sawUsage || !sawDone {
		t.Fatalf("stream ended without usage (%v) or completion (%v)", sawUsage, sawDone)
	}
	return limits
}

func TestCodexHTTPStreamReportsSubscriptionLimitsForChatGPTOnly(t *testing.T) {
	sse := "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"r\",\"usage\":{}}}\n\n"
	respond := func(r *http.Request) (*http.Response, error) {
		h := http.Header{"Content-Type": []string{"text/event-stream"}}
		h.Set("x-codex-secondary-used-percent", "30")
		h.Set("x-codex-secondary-window-minutes", "10080")
		return &http.Response{StatusCode: http.StatusOK, Header: h, Body: io.NopCloser(strings.NewReader(sse))}, nil
	}
	req := Request{Model: "gpt-5.2", Messages: []Message{{Role: RoleUser, Content: []Content{TextBlock{Text: "hi"}}}}}

	codex := newOpenAICodexClient("token", "acct", "https://example.test/backend-api/codex/responses")
	codex.http.Transport = roundTripFunc(respond)
	want := &SubscriptionLimits{Provider: ProviderOpenAICodex, Secondary: LimitWindow{Known: true, UsedPercent: 30, WindowMinutes: 10080}}
	if got := streamLimits(t, codex, req); got == nil || *got != *want {
		t.Fatalf("codex limits = %#v, want %#v", got, want)
	}

	// An API-key Responses client never reports a ChatGPT allowance, even
	// when named after the Codex provider.
	for _, name := range []string{"openai-responses", ProviderOpenAICodex} {
		other := NewOpenAIResponsesNamed("key", "https://gateway.example.test/v1", name)
		WithHTTPClient(other, &http.Client{Transport: roundTripFunc(respond)})
		if got := streamLimits(t, other, req); got != nil {
			t.Fatalf("%s API-key limits = %#v, want nil", name, got)
		}
	}
}

func TestCodexSSERateLimitsFrameReplacesHeaders(t *testing.T) {
	sse := "data: {\"type\":\"codex.rate_limits\",\"rate_limits\":{\"secondary\":{\"used_percent\":35,\"window_minutes\":10080}}}\n\n" +
		"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"r\",\"usage\":{}}}\n\n"
	codex := newOpenAICodexClient("token", "acct", "https://example.test/backend-api/codex/responses")
	codex.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		h := http.Header{"Content-Type": []string{"text/event-stream"}}
		h.Set("x-codex-secondary-used-percent", "30")
		h.Set("x-codex-secondary-window-minutes", "10080")
		return &http.Response{StatusCode: http.StatusOK, Header: h, Body: io.NopCloser(strings.NewReader(sse))}, nil
	})
	got := streamLimits(t, codex, Request{Model: "gpt-5.2", Messages: []Message{{Role: RoleUser, Content: []Content{TextBlock{Text: "hi"}}}}})
	if got == nil || got.Secondary.UsedPercent != 35 {
		t.Fatalf("limits = %#v, want the stream frame", got)
	}
}

func codexRateLimitsFrame(used float64) map[string]any {
	return map[string]any{"type": "codex.rate_limits", "rate_limits": map[string]any{
		"primary":   map[string]any{"used_percent": 10, "window_minutes": 300, "reset_at": 1700000000},
		"secondary": map[string]any{"used_percent": used, "window_minutes": 10080, "reset_at": 1700500000},
	}}
}

// TestCodexWebSocketReportsRateLimitsFrames covers a frame sent before
// response.created and one sent between two turns on the same socket, which
// must reach the second turn rather than the finished first one.
func TestCodexWebSocketReportsRateLimitsFrames(t *testing.T) {
	secondTurn := make(chan struct{})
	server := httptest.NewServer(websocket.Handler(func(conn *websocket.Conn) {
		defer conn.Close()
		for i, id := range []string{"resp_1", "resp_2"} {
			var payload map[string]any
			if websocket.JSON.Receive(conn, &payload) != nil {
				return
			}
			events := []map[string]any{
				{"type": "response.created", "response": map[string]any{"id": id}},
				{"type": "response.output_item.added", "output_index": 0, "item": map[string]any{"type": "message"}},
				{"type": "response.output_text.delta", "output_index": 0, "delta": "ok"},
				{"type": "response.completed", "response": map[string]any{"id": id, "usage": map[string]any{}}},
			}
			if i == 0 {
				events = append([]map[string]any{codexRateLimitsFrame(55)}, events...)
				// The second allowance arrives after the first turn ended.
				events = append(events, codexRateLimitsFrame(60))
			}
			for _, event := range events {
				_ = websocket.JSON.Send(conn, event)
			}
			if i == 0 {
				close(secondTurn)
			}
		}
	}))
	defer server.Close()

	client := NewOpenAICodex("subscription-token", "account-1", server.URL)
	defer client.(*responsesWebSocketClient).Close()
	first := Request{
		Model:    "gpt-5.2",
		Context:  RequestContext{CacheSessionID: "root-1", ThreadID: "thread-1"},
		Messages: []Message{{Role: RoleUser, Content: []Content{TextBlock{Text: "hi"}}}},
	}
	got := streamLimits(t, client, first)
	want := &SubscriptionLimits{
		Provider:  ProviderOpenAICodex,
		Primary:   LimitWindow{Known: true, UsedPercent: 10, WindowMinutes: 300, ResetsAtUnix: 1700000000},
		Secondary: LimitWindow{Known: true, UsedPercent: 55, WindowMinutes: 10080, ResetsAtUnix: 1700500000},
	}
	if got == nil || *got != *want {
		t.Fatalf("first limits = %#v, want %#v", got, want)
	}

	<-secondTurn
	second := first
	second.Messages = append(append([]Message(nil), first.Messages...),
		Message{Role: RoleAssistant, Content: []Content{TextBlock{Text: "ok"}}},
		Message{Role: RoleUser, Content: []Content{TextBlock{Text: "again"}}},
	)
	got = streamLimits(t, client, second)
	want.Secondary.UsedPercent = 60
	if got == nil || *got != *want {
		t.Fatalf("second limits = %#v, want %#v", got, want)
	}
}
