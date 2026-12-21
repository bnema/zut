package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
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

func TestMistralReasoningLevelsAndEffortClamping(t *testing.T) {
	tests := []struct {
		model     string
		wantAvl   []string
		requested string
		wantWire  string
	}{
		{"mistral-5-flash", []string{"", "low", "high", "max"}, "medium", "high"},
		{"mistral-5-flash", []string{"", "low", "high", "max"}, "low", "low"},
		{"mistral-5-flash", []string{"", "low", "high", "max"}, "max", "max"},
		{"mistral-5-flash", []string{"", "low", "high", "max"}, "xhigh", "max"},
		{"mistral-5-flash", []string{"", "low", "high", "max"}, "", ""},
		{"mistral-5-nano", []string{"", "low", "high", "max"}, "medium", "high"},
		{"mistral-large-4", []string{"", "low", "medium", "high"}, "medium", "medium"},
		{"mistral-large-latest", []string{"", "low", "medium", "high"}, "max", "high"},
		{"mistral-medium-latest", []string{"", "high"}, "medium", "high"},
		{"mistral-small-latest", []string{"", "high"}, "low", "high"},
		{"magistral-medium-latest", []string{"", "high"}, "medium", "high"},
	}
	client := NewMistral("test-key", "http://example.invalid").(*openaiClient)
	for _, tc := range tests {
		t.Run(tc.model+"/"+tc.requested, func(t *testing.T) {
			m, err := FindModel(ProviderMistral, tc.model)
			if err != nil {
				t.Fatalf("FindModel: %v", err)
			}
			gotAvl := AvailableReasoningLevels(m)
			if !slices.Equal(gotAvl, tc.wantAvl) {
				t.Errorf("AvailableReasoningLevels(%q) = %v, want %v", tc.model, gotAvl, tc.wantAvl)
			}
			req, err := client.buildRequest(Request{
				Model:     tc.model,
				Reasoning: tc.requested,
				Messages:  []Message{{Role: RoleUser, Content: []Content{TextBlock{Text: "hi"}}}},
			})
			if err != nil {
				t.Fatalf("buildRequest: %v", err)
			}
			if req.ReasoningEffort != tc.wantWire {
				t.Errorf("reasoning_effort = %q, want %q", req.ReasoningEffort, tc.wantWire)
			}
		})
	}
}

func TestMistralBuildRequestMapsDeveloperRoleAndOmitsReasoningContent(t *testing.T) {
	client := NewMistralOAuth("tok", "org", "ws", "http://example.invalid").(*openaiClient)
	req, err := client.buildRequest(Request{
		Model:     "mistral-5-flash",
		Reasoning: "medium",
		System:    "base system",
		Messages: []Message{
			{Role: RoleDeveloper, Content: []Content{TextBlock{Text: "[Session time context]"}}},
			{Role: RoleUser, Content: []Content{TextBlock{Text: "check weather"}}},
			{Role: RoleAssistant, Content: []Content{
				ReasoningBlock{Summary: "should call tool"},
				ToolCallBlock{ID: "abc123def", Name: "get_weather", Arguments: json.RawMessage(`{"city":"Paris"}`)},
			}},
			{Role: RoleTool, Content: []Content{
				ToolResultBlock{CallID: "abc123def", Content: []Content{TextBlock{Text: "20C"}}},
			}},
		},
	})
	if err != nil {
		t.Fatalf("buildRequest: %v", err)
	}
	if req.ReasoningEffort != "high" {
		t.Errorf("reasoning_effort = %q, want high", req.ReasoningEffort)
	}
	for i, msg := range req.Messages {
		if msg.Role == "developer" {
			t.Errorf("message[%d] has unsupported role %q for mistral", i, msg.Role)
		}
		if msg.ReasoningContent != "" {
			t.Errorf("message[%d] has unsupported reasoning_content %q for mistral", i, msg.ReasoningContent)
		}
	}
	if len(req.Messages) < 2 || req.Messages[1].Role != "system" {
		t.Fatalf("expected developer message mapped to system, got %+v", req.Messages)
	}
}

func TestMistralStreamDecodesStructuredThinkingAndTextChunks(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		fmt.Fprint(w, strings.Join([]string{
			`data: {"id":"1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}]}`,
			`data: {"id":"1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":[{"type":"thinking","thinking":[{"type":"text","text":"17*23 = 391"}]}]},"finish_reason":null}]}`,
			`data: {"id":"1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":[{"type":"thinking","thinking":[{"type":"text","text":"."}]} ,{"type":"text","text":"391"}]},"finish_reason":null}]}`,
			`data: {"id":"1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"!"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"completion_tokens_details":{"reasoning_tokens":3}}}`,
			`data: [DONE]`,
		}, "\n\n")+"\n\n")
	}))
	defer srv.Close()

	client := NewMistralOAuth("tok", "org", "ws", srv.URL)
	ch, err := client.Stream(context.Background(), Request{
		Model:     "mistral-5-flash",
		Reasoning: "medium",
		Messages:  []Message{{Role: RoleUser, Content: []Content{TextBlock{Text: "17*23?"}}}},
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	var streamed strings.Builder
	var done EventDone
	var usage EventUsage
	for ev := range ch {
		switch e := ev.(type) {
		case EventTextDelta:
			streamed.WriteString(e.Delta)
		case EventUsage:
			usage = e
		case EventDone:
			done = e
		}
	}
	if done.Err != nil {
		t.Fatalf("done.Err = %v", done.Err)
	}
	if streamed.String() != "391!" {
		t.Errorf("streamed text = %q, want %q", streamed.String(), "391!")
	}
	if usage.Usage.InputTokens != 10 || usage.Usage.OutputTokens != 5 || usage.Usage.ReasoningTokens != 3 {
		t.Errorf("usage = %+v, want in=10 out=5 reasoning=3", usage.Usage)
	}
	var gotText, gotReason string
	for _, b := range done.Message.Content {
		switch v := b.(type) {
		case TextBlock:
			gotText += v.Text
		case ReasoningBlock:
			gotReason += v.Summary
		}
	}
	if gotText != "391!" {
		t.Errorf("assembled text = %q, want 391!", gotText)
	}
	if gotReason != "17*23 = 391." {
		t.Errorf("assembled reasoning = %q, want %q", gotReason, "17*23 = 391.")
	}
}
