package provider

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestMistralCatalogNewModels(t *testing.T) {
	tests := []struct {
		id         string
		contextWin int
		maxOut     int
		reasoning  bool
		priceIn    float64
		priceOut   float64
		cacheRead  float64
	}{
		{"mistral-large-4", 1048576, 262144, true, 0.7, 2.1, 0.07},
		{"mistral-large-4-0", 1048576, 262144, true, 0.7, 2.1, 0.07},
		{"mistral-large-latest", 1048576, 262144, true, 0.7, 2.1, 0.07},
		{"mistral-5-flash", 1048576, 256000, true, 0.21, 0.6, 0.025},
		{"mistral-5-nano", 1048576, 256000, true, 0.105, 0.3, 0.0125},
		{"ministral-14b-2512", 262144, 262144, false, 0.2, 0.2, 0.02},
		{"ministral-14b-latest", 262144, 262144, false, 0.2, 0.2, 0.02},
		{"ministral-8b-2512", 262144, 262144, false, 0.15, 0.15, 0.015},
		{"ministral-3b-2512", 131072, 131072, false, 0.1, 0.1, 0.01},
	}
	for _, tc := range tests {
		t.Run(tc.id, func(t *testing.T) {
			m, err := FindModel(ProviderMistral, tc.id)
			if err != nil {
				t.Fatalf("FindModel(mistral, %q): %v", tc.id, err)
			}
			if m.ContextWindow != tc.contextWin || m.MaxOutput != tc.maxOut {
				t.Errorf("limits = (%d, %d), want (%d, %d)", m.ContextWindow, m.MaxOutput, tc.contextWin, tc.maxOut)
			}
			if m.Reasoning != tc.reasoning {
				t.Errorf("Reasoning = %v, want %v", m.Reasoning, tc.reasoning)
			}
			if m.PriceInput != tc.priceIn || m.PriceOutput != tc.priceOut || m.PriceCacheRead != tc.cacheRead {
				t.Errorf("prices = (%v, %v, %v), want (%v, %v, %v)", m.PriceInput, m.PriceOutput, m.PriceCacheRead, tc.priceIn, tc.priceOut, tc.cacheRead)
			}
		})
	}
}

func TestNewMistralOAuthSendsIDTokenAndTenantHeaders(t *testing.T) {
	var gotAuth, gotOrg, gotWS, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("authorization")
		gotOrg = r.Header.Get("x-external-organization-id")
		gotWS = r.Header.Get("x-external-workspace-id")
		gotPath = r.URL.Path
		w.Header().Set("content-type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()

	client := NewMistralOAuth("synthetic-id-token", "org-123", "ws-456", srv.URL)
	ch, err := client.Stream(context.Background(), Request{
		Model:    "mistral-large-4",
		Messages: []Message{{Role: RoleUser, Content: []Content{TextBlock{Text: "hello"}}}},
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	for range ch {
	}

	if gotPath != "/v1/chat/completions" {
		t.Errorf("path = %q, want /v1/chat/completions", gotPath)
	}
	if gotAuth != "Bearer synthetic-id-token" {
		t.Errorf("authorization = %q", gotAuth)
	}
	if gotOrg != "org-123" {
		t.Errorf("x-external-organization-id = %q, want org-123", gotOrg)
	}
	if gotWS != "ws-456" {
		t.Errorf("x-external-workspace-id = %q, want ws-456", gotWS)
	}
}
