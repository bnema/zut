package provider

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
)

// cacheTTLs returns the ttl of every cache_control marker in a wire body,
// using "" for the default lifetime.
func cacheTTLs(t *testing.T, body map[string]any) []string {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	var ttls []string
	var walk func(any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			if cc, ok := x["cache_control"].(map[string]any); ok {
				ttl, _ := cc["ttl"].(string)
				ttls = append(ttls, ttl)
			}
			for _, child := range x {
				walk(child)
			}
		case []any:
			for _, child := range x {
				walk(child)
			}
		}
	}
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	walk(decoded)
	return ttls
}

func TestAnthropicCacheTTL(t *testing.T) {
	tools := []Tool{{Name: "read", Schema: json.RawMessage(`{"type":"object"}`)}}
	tests := []struct {
		name     string
		oauth    bool
		ttl      string
		wantTTL  string
		wantBeta bool
	}{
		{name: "oauth opt-in", oauth: true, ttl: PromptCacheTTL1h, wantTTL: "1h", wantBeta: true},
		{name: "oauth default", oauth: true, wantTTL: ""},
		{name: "api key ignores opt-in", ttl: PromptCacheTTL1h, wantTTL: ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var got capturedAnthRequest
			srv := serveAnthSSE(t, anthEndTurnSSE, &got)
			client := NewAnthropic("synthetic-key", srv.URL)
			if test.oauth {
				client = NewAnthropicOAuth("synthetic-token", srv.URL)
			}
			drainAnth(t, client, Request{
				Model: "claude-sonnet-4-5", System: "stable", Tools: tools, CacheTTL: test.ttl,
				Messages: []Message{{Role: RoleUser, Content: []Content{TextBlock{Text: "hi"}}}},
			})
			ttls := cacheTTLs(t, got.body)
			wantMarkers := 3 // system, last tool, last user message
			if test.oauth {
				wantMarkers = 4 // plus the identity block
			}
			if len(ttls) != wantMarkers {
				t.Fatalf("cache markers = %v, want %d", ttls, wantMarkers)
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

func TestAnthropicCacheWrite1hSurcharge(t *testing.T) {
	m := Model{PriceInput: 5, PriceCacheWrite: 6.25}
	if got := anthCacheWrite1hSurcharge(m, 1_000_000); math.Abs(got-3.75) > 1e-9 {
		t.Fatalf("surcharge = %v, want 3.75 (2x input minus the 5m write price)", got)
	}
	if got := anthCacheWrite1hSurcharge(Model{}, 1_000_000); got != 0 {
		t.Fatalf("surcharge without pricing = %v, want 0", got)
	}
}

func TestAnthropicStreamPrices1hCacheWrites(t *testing.T) {
	sse := "event: message_start\ndata: {\"message\":{\"usage\":{\"input_tokens\":1,\"cache_creation_input_tokens\":1000,\"cache_creation\":{\"ephemeral_1h_input_tokens\":1000}}}}\n\n" + anthEndTurnSSE
	var got capturedAnthRequest
	srv := serveAnthSSE(t, sse, &got)
	client := NewAnthropicOAuth("synthetic-token", srv.URL)
	model := Model{ID: "synthetic-claude", Provider: "anthropic", PriceInput: 5, PriceCacheWrite: 6.25, MaxOutput: 1024}
	client.(*anthropicClient).SetModelMetadata(model)
	events, _ := drainAnth(t, client, Request{Model: model.ID, CacheTTL: PromptCacheTTL1h, Messages: []Message{{Role: RoleUser, Content: []Content{TextBlock{Text: "hi"}}}}})
	var usage Usage
	for _, ev := range events {
		if u, ok := ev.(EventUsage); ok {
			usage = u.Usage
		}
	}
	// 1 input token at $5/M plus 1000 1h-write tokens at $10/M.
	if want := (1*5.0 + 1000*10.0) / 1_000_000; math.Abs(usage.CostUSD-want) > 1e-12 {
		t.Fatalf("cost = %v, want %v", usage.CostUSD, want)
	}
}
