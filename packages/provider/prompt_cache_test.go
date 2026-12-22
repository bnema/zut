package provider

import (
	"testing"
	"time"
)

func TestPromptCacheLifetime(t *testing.T) {
	subscription := NewAnthropicOAuth("synthetic-token", "")
	cases := map[string]struct {
		client Client
		ttl    string
		want   time.Duration
	}{
		"provider without a lifetime":  {NewOpenAI("synthetic-key", ""), PromptCacheTTL1h, DefaultPromptCacheLifetime},
		"subscription default":         {subscription, "", DefaultPromptCacheLifetime},
		"subscription 1h":              {subscription, PromptCacheTTL1h, time.Hour},
		"refreshing subscription 1h":   {NewRefreshingClient(subscription, nil, nil), PromptCacheTTL1h, time.Hour},
		"renamed subscription 1h":      {&renamedClient{inner: subscription, name: "x"}, PromptCacheTTL1h, time.Hour},
		"api key ignores 1h":           {NewAnthropic("synthetic-key", ""), PromptCacheTTL1h, DefaultPromptCacheLifetime},
		"custom gateway ignores 1h":    {NewAnthropicOAuth("synthetic-token", "http://127.0.0.1:1"), PromptCacheTTL1h, DefaultPromptCacheLifetime},
		"refreshing without lifetimer": {NewRefreshingClient(NewOpenAI("synthetic-key", ""), nil, nil), "", DefaultPromptCacheLifetime},
	}
	for name, tc := range cases {
		if got := PromptCacheLifetime(tc.client, tc.ttl); got != tc.want {
			t.Errorf("%s: got %v, want %v", name, got, tc.want)
		}
	}
}
