package provider

import (
	"encoding/json"
	"math"
	"net/http/httptest"
	"strings"
	"testing"
)

// cacheTTLs returns the ttl of every cache_control marker in a decoded wire
// body, using "" for the default lifetime.
func cacheTTLs(v any) []string {
	var ttls []string
	switch x := v.(type) {
	case map[string]any:
		if cc, ok := x["cache_control"].(map[string]any); ok {
			ttl, _ := cc["ttl"].(string)
			ttls = append(ttls, ttl)
		}
		for _, child := range x {
			ttls = append(ttls, cacheTTLs(child)...)
		}
	case []any:
		for _, child := range x {
			ttls = append(ttls, cacheTTLs(child)...)
		}
	}
	return ttls
}

func TestAnthropicCacheTTL(t *testing.T) {
	tools := []Tool{{Name: "read", Schema: json.RawMessage(`{"type":"object"}`)}}
	tests := []struct {
		name     string
		client   func(*httptest.Server) Client
		ttl      string
		markers  int // system (+ identity for OAuth), last tool, last user message
		wantTTL  string
		wantBeta bool
	}{
		{name: "subscription opt-in", client: func(s *httptest.Server) Client { return officialAnthropicOAuth(t, s) }, ttl: PromptCacheTTL1h, markers: 4, wantTTL: "1h", wantBeta: true},
		{name: "subscription default", client: func(s *httptest.Server) Client { return officialAnthropicOAuth(t, s) }, markers: 4},
		{name: "oauth custom gateway ignores opt-in", client: func(s *httptest.Server) Client { return NewAnthropicOAuth("synthetic-token", s.URL) }, ttl: PromptCacheTTL1h, markers: 4},
		{name: "api key ignores opt-in", client: func(s *httptest.Server) Client { return NewAnthropic("synthetic-key", s.URL) }, ttl: PromptCacheTTL1h, markers: 3},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var got capturedAnthRequest
			srv := serveAnthSSE(t, anthEndTurnSSE, &got)
			drainAnth(t, test.client(srv), Request{
				Model: "claude-sonnet-4-5", System: "stable", Tools: tools, CacheTTL: test.ttl,
				Messages: []Message{{Role: RoleUser, Content: []Content{TextBlock{Text: "hi"}}}},
			})
			ttls := cacheTTLs(got.body)
			if len(ttls) != test.markers {
				t.Fatalf("cache markers = %v, want %d", ttls, test.markers)
			}
			for _, ttl := range ttls {
				if ttl != test.wantTTL {
					t.Fatalf("cache ttls = %v, want all %q", ttls, test.wantTTL)
				}
			}
			if hasBeta := strings.Contains(got.beta, anthropicExtendedCacheTTLBeta); hasBeta != test.wantBeta {
				t.Fatalf("anthropic-beta = %q, want extended ttl beta %t", got.beta, test.wantBeta)
			}
		})
	}
}

func TestAnthropicStreamPricesCacheWritesByTTL(t *testing.T) {
	model := Model{ID: "synthetic-claude", Provider: "anthropic", PriceInput: 5, PriceCacheWrite: 6.25, MaxOutput: 1024,
		PriceTiers: []ModelPriceTier{{InputTokens: 2000, PriceInput: 10, PriceCacheWrite: 12.5}}}
	tests := []struct {
		name  string
		usage string
		want  float64
	}{
		// 1 input token at $5/M plus 1000 1h-write tokens at 2x input.
		{name: "1h writes", usage: `"input_tokens":1,"cache_creation_input_tokens":1000,"cache_creation":{"ephemeral_1h_input_tokens":1000}`, want: 1*5.0 + 1000*10.0},
		{name: "5m writes", usage: `"input_tokens":1,"cache_creation_input_tokens":1000`, want: 1*5.0 + 1000*6.25},
		// Above the 2000-token tier: input $10/M, 5m writes $12.5/M, 1h writes $20/M.
		{name: "mixed writes above tier", usage: `"input_tokens":1,"cache_creation_input_tokens":3000,"cache_creation":{"ephemeral_1h_input_tokens":2000,"ephemeral_5m_input_tokens":1000}`, want: 1*10.0 + 1000*12.5 + 2000*20.0},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			sse := "event: message_start\ndata: {\"message\":{\"usage\":{" + test.usage + "}}}\n\n" + anthEndTurnSSE
			var got capturedAnthRequest
			srv := serveAnthSSE(t, sse, &got)
			client := officialAnthropicOAuth(t, srv)
			client.(*anthropicClient).SetModelMetadata(model)
			events, _ := drainAnth(t, client, Request{Model: model.ID, CacheTTL: PromptCacheTTL1h, Messages: []Message{{Role: RoleUser, Content: []Content{TextBlock{Text: "hi"}}}}})
			var usage Usage
			for _, ev := range events {
				if u, ok := ev.(EventUsage); ok {
					usage = u.Usage
				}
			}
			if want := test.want / 1_000_000; math.Abs(usage.CostUSD-want) > 1e-12 {
				t.Fatalf("cost = %v, want %v", usage.CostUSD, want)
			}
		})
	}
}
