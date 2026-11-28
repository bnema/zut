package provider

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

func TestParseAnthropicUnifiedLimits(t *testing.T) {
	headers := func(kv ...string) http.Header {
		h := http.Header{}
		for i := 0; i+1 < len(kv); i += 2 {
			h.Set(kv[i], kv[i+1])
		}
		return h
	}
	tests := []struct {
		name string
		h    http.Header
		want *SubscriptionLimits
	}{
		{name: "limiter did not run", h: headers("anthropic-ratelimit-unified-7d-utilization", "0.5")},
		{name: "no windows", h: headers("anthropic-ratelimit-unified-status", "allowed")},
		{
			name: "both windows",
			h: headers(
				"anthropic-ratelimit-unified-status", "allowed",
				"anthropic-ratelimit-unified-5h-utilization", "0.12",
				"anthropic-ratelimit-unified-5h-reset", "1700000000",
				"anthropic-ratelimit-unified-7d-utilization", "0.31",
				"anthropic-ratelimit-unified-7d-reset", "1700500000",
			),
			want: &SubscriptionLimits{
				Provider:  "anthropic",
				Primary:   LimitWindow{Known: true, UsedPercent: 12, WindowMinutes: 300, ResetsAtUnix: 1700000000},
				Secondary: LimitWindow{Known: true, UsedPercent: 31, WindowMinutes: 10080, ResetsAtUnix: 1700500000},
			},
		},
		{
			name: "invalid values are ignored and overuse is kept",
			h: headers(
				"anthropic-ratelimit-unified-status", "allowed_warning",
				"anthropic-ratelimit-unified-5h-utilization", "NaN",
				"anthropic-ratelimit-unified-7d-utilization", "1.4",
				"anthropic-ratelimit-unified-7d-reset", "soon",
			),
			want: &SubscriptionLimits{Provider: "anthropic", Secondary: LimitWindow{Known: true, UsedPercent: 140, WindowMinutes: 10080}},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := parseAnthropicUnifiedLimits("anthropic", test.h)
			if (got == nil) != (test.want == nil) || (got != nil && *got != *test.want) {
				t.Fatalf("limits = %#v, want %#v", got, test.want)
			}
		})
	}
}

// officialAnthropicOAuth returns a subscription client addressed to the
// official API whose transport is routed to srv, so subscription-only
// features can be tested offline.
func officialAnthropicOAuth(t *testing.T, srv *httptest.Server) Client {
	t.Helper()
	return officialAnthropicOAuthAt(t, srv, "")
}

func officialAnthropicOAuthAt(t *testing.T, srv *httptest.Server, baseURL string) Client {
	t.Helper()
	target, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	client := NewAnthropicOAuth("synthetic-token", baseURL).(*anthropicClient)
	client.http = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "api.anthropic.com" {
			t.Errorf("request host = %q, want the official API", r.URL.Host)
		}
		r = r.Clone(r.Context())
		r.URL.Scheme, r.URL.Host = target.Scheme, target.Host
		return srv.Client().Transport.RoundTrip(r)
	})}
	return client
}

func TestAnthropicStreamReportsSubscriptionLimitsForClaudeSubscriptionOnly(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("anthropic-ratelimit-unified-status", "allowed")
		w.Header().Set("anthropic-ratelimit-unified-7d-utilization", "0.25")
		w.Header().Set("anthropic-ratelimit-unified-7d-reset", "1700500000")
		fmt.Fprint(w, anthEndTurnSSE)
	}))
	t.Cleanup(srv.Close)

	for _, test := range []struct {
		name   string
		client Client
		want   bool
	}{
		{name: "oauth official", client: officialAnthropicOAuth(t, srv), want: true},
		{name: "oauth official versioned base", client: officialAnthropicOAuthAt(t, srv, "https://api.anthropic.com/v1/"), want: true},
		{name: "oauth custom gateway", client: NewAnthropicOAuth("synthetic-token", srv.URL), want: false},
		{name: "api key", client: NewAnthropic("synthetic-key", srv.URL), want: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			events, _ := drainAnth(t, test.client, Request{Model: "claude-sonnet-4-5", Messages: []Message{{Role: RoleUser, Content: []Content{TextBlock{Text: "hi"}}}}})
			var limits *SubscriptionLimits
			for _, ev := range events {
				if u, ok := ev.(EventUsage); ok {
					limits = u.Limits
				}
			}
			if !test.want {
				if limits != nil {
					t.Fatalf("limits = %#v, want none outside a Claude subscription", limits)
				}
				return
			}
			if limits == nil || limits.Provider != "anthropic" || limits.Secondary != (LimitWindow{Known: true, UsedPercent: 25, WindowMinutes: WeekWindowMinutes, ResetsAtUnix: 1700500000}) {
				t.Fatalf("limits = %#v", limits)
			}
		})
	}
}
