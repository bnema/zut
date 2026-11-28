package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// CopilotDiscovery is the account-specific result of Copilot's /models
// endpoint. Available lists the selectable tool-capable model IDs. Models
// holds catalog entries built from the advertised metadata for available
// models that report usable token limits.
type CopilotDiscovery struct {
	Available []string
	Models    []Model
}

// DiscoverCopilotModels lists the account's selectable tool-capable models.
// It does not enable model policies or persist account-specific data.
func DiscoverCopilotModels(ctx context.Context, pat string) (CopilotDiscovery, error) {
	token, err := copilotCache.get(ctx, pat)
	if err != nil {
		return CopilotDiscovery{}, err
	}
	baseURL := token.baseURL
	if baseURL == "" {
		baseURL = copilotDefaultBaseURL
	}
	client := &http.Client{Transport: &copilotRefreshTransport{inner: sharedTransport(), pat: pat}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/models", nil)
	if err != nil {
		return CopilotDiscovery{}, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-GitHub-Api-Version", "2026-06-01")
	resp, err := client.Do(req)
	if err != nil {
		return CopilotDiscovery{}, fmt.Errorf("copilot model discovery: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return CopilotDiscovery{}, fmt.Errorf("copilot model discovery: HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return CopilotDiscovery{}, fmt.Errorf("copilot model discovery: %w", err)
	}
	// The fallback is deliberately restricted to the individual endpoint.
	individual := baseURL == copilotDefaultBaseURL
	return parseCopilotModels(body, individual)
}

// copilotRemoteModel is one /models entry. Every field is optional so that a
// missing or renamed field degrades to the ID-only availability rule.
type copilotRemoteModel struct {
	ID                 string   `json:"id"`
	Name               string   `json:"name"`
	Picker             bool     `json:"model_picker_enabled"`
	SupportedEndpoints []string `json:"supported_endpoints"`
	Policy             struct {
		State string `json:"state"`
	} `json:"policy"`
	Capabilities struct {
		Limits struct {
			MaxContextWindowTokens int `json:"max_context_window_tokens"`
			MaxPromptTokens        int `json:"max_prompt_tokens"`
			MaxOutputTokens        int `json:"max_output_tokens"`
		} `json:"limits"`
		Supports struct {
			ToolCalls         *bool    `json:"tool_calls"`
			ReasoningEffort   []string `json:"reasoning_effort"`
			AdaptiveThinking  bool     `json:"adaptive_thinking"`
			MaxThinkingBudget int      `json:"max_thinking_budget"`
		} `json:"supports"`
	} `json:"capabilities"`
}

func parseCopilotModels(body []byte, allowPolicyFallback bool) (CopilotDiscovery, error) {
	var catalog struct {
		Data []json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &catalog); err != nil || catalog.Data == nil {
		return CopilotDiscovery{}, fmt.Errorf("copilot model discovery: invalid models response")
	}
	picker := make([]copilotRemoteModel, 0)
	enabled := make([]copilotRemoteModel, 0)
	seen := make(map[string]bool)
	for _, raw := range catalog.Data {
		var m copilotRemoteModel
		// Decode per item: one malformed entry must not hide the others.
		if err := json.Unmarshal(raw, &m); err != nil {
			continue
		}
		if m.ID == "" || seen[m.ID] || (m.Capabilities.Supports.ToolCalls != nil && !*m.Capabilities.Supports.ToolCalls) {
			continue
		}
		seen[m.ID] = true
		if m.Picker && m.Policy.State != "disabled" {
			picker = append(picker, m)
		}
		if m.Policy.State == "enabled" {
			enabled = append(enabled, m)
		}
	}
	selected := picker
	if len(picker) == 0 && allowPolicyFallback {
		selected = enabled
	}
	out := CopilotDiscovery{Available: make([]string, 0, len(selected))}
	for _, m := range selected {
		out.Available = append(out.Available, m.ID)
		if model, ok := copilotModelFromRemote(m); ok {
			out.Models = append(out.Models, model)
		}
	}
	return out, nil
}

// copilotModelFromRemote builds a catalog entry from advertised metadata. It
// reports false when the entry lacks the token limits needed for a usable
// model; such IDs stay available but only static catalog entries show them.
func copilotModelFromRemote(m copilotRemoteModel) (Model, bool) {
	limits := m.Capabilities.Limits
	contextWindow := limits.MaxContextWindowTokens
	if contextWindow <= 0 {
		contextWindow = limits.MaxPromptTokens
	}
	if contextWindow <= 0 || limits.MaxOutputTokens <= 0 {
		return Model{}, false
	}
	supports := m.Capabilities.Supports
	name := strings.TrimSpace(m.Name)
	if name == "" {
		name = m.ID
	}
	model := Model{
		Provider:      ProviderGitHubCopilot,
		ID:            m.ID,
		DisplayName:   name,
		API:           copilotAdvertisedAPI(m.SupportedEndpoints),
		ContextWindow: contextWindow,
		MaxOutput:     limits.MaxOutputTokens,
		Reasoning:     len(supports.ReasoningEffort) > 0 || supports.AdaptiveThinking || supports.MaxThinkingBudget > 0,
		BaseURL:       copilotDefaultBaseURL,
		Source:        "live",
	}
	if model.API == "" {
		model.API = copilotModelAPI(model.ID)
	}
	if model.API == APIAnthropicMessages {
		model.AdaptiveThinking = supports.AdaptiveThinking
	}
	// Chat Completions requests omit reasoning_effort, so configureCopilotModel
	// removes every level there. Responses and adaptive Messages take efforts.
	if len(supports.ReasoningEffort) > 0 && (model.API == APIResponses || model.AdaptiveThinking) {
		model.ReasoningLevelMap, model.ReasoningEffortMap = modelsDevReasoningMaps(true, []modelsDevReasoningOption{{Type: "effort", Values: supports.ReasoningEffort}})
	}
	configureCopilotModel(&model)
	return model, true
}

// copilotAdvertisedAPI picks the wire API from the endpoints a model lists,
// preferring native Messages, then Responses, then Chat Completions.
func copilotAdvertisedAPI(endpoints []string) string {
	has := func(want string) bool {
		for _, endpoint := range endpoints {
			if endpoint == want {
				return true
			}
		}
		return false
	}
	switch {
	case has("/v1/messages"):
		return APIAnthropicMessages
	case has("/responses"):
		return APIResponses
	case has("/chat/completions"):
		return APICompletions
	}
	return ""
}
