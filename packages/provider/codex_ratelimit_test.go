package provider

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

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
	stream, err := client.Stream(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	var limits *SubscriptionLimits
	var done EventDone
	for ev := range stream {
		switch e := ev.(type) {
		case EventUsage:
			limits = e.Limits
		case EventDone:
			done = e
		}
	}
	if done.Err != nil {
		t.Fatalf("stream failed: %v", done.Err)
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

	other := newOpenAICodexClient("token", "acct", "https://example.test/backend-api/codex/responses")
	other.providerName = "openai-responses"
	other.http.Transport = roundTripFunc(respond)
	if got := streamLimits(t, other, req); got != nil {
		t.Fatalf("non-subscription limits = %#v, want nil", got)
	}
}

func TestCodexWebSocketReportsRateLimitsFrameBeforeResponseCreated(t *testing.T) {
	server := httptest.NewServer(websocket.Handler(func(conn *websocket.Conn) {
		defer conn.Close()
		var payload map[string]any
		if websocket.JSON.Receive(conn, &payload) != nil {
			return
		}
		for _, event := range []map[string]any{
			{"type": "codex.rate_limits", "rate_limits": map[string]any{
				"primary":   map[string]any{"used_percent": 10, "window_minutes": 300, "reset_at": 1700000000},
				"secondary": map[string]any{"used_percent": 55, "window_minutes": 10080, "reset_at": 1700500000},
			}},
			{"type": "response.created", "response": map[string]any{"id": "resp_limits"}},
			{"type": "response.completed", "response": map[string]any{"id": "resp_limits", "usage": map[string]any{}}},
		} {
			_ = websocket.JSON.Send(conn, event)
		}
	}))
	defer server.Close()

	client := NewOpenAICodex("subscription-token", "account-1", server.URL)
	defer client.(*responsesWebSocketClient).Close()
	got := streamLimits(t, client, Request{
		Model:    "gpt-5.2",
		Context:  RequestContext{CacheSessionID: "root-1", ThreadID: "thread-1"},
		Messages: []Message{{Role: RoleUser, Content: []Content{TextBlock{Text: "hi"}}}},
	})
	want := &SubscriptionLimits{
		Provider:  ProviderOpenAICodex,
		Primary:   LimitWindow{Known: true, UsedPercent: 10, WindowMinutes: 300, ResetsAtUnix: 1700000000},
		Secondary: LimitWindow{Known: true, UsedPercent: 55, WindowMinutes: 10080, ResetsAtUnix: 1700500000},
	}
	if got == nil || *got != *want {
		t.Fatalf("limits = %#v, want %#v", got, want)
	}
}
