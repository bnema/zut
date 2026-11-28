package provider

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func TestParseCopilotModelsAvailability(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		fallback   bool
		want       []string
		invalid    bool
	}{
		{"picker", `{"data":[{"id":"yes","model_picker_enabled":true},{"id":"disabled","model_picker_enabled":true,"policy":{"state":"disabled"}},{"id":"hidden","policy":{"state":"enabled"}},{"id":"no-tools","model_picker_enabled":true,"capabilities":{"supports":{"tool_calls":false}}}]}`, true, []string{"yes"}, false},
		{"individual fallback", `{"data":[{"id":"enabled","policy":{"state":"enabled"}},{"id":"unconfigured","policy":{"state":"unconfigured"}},{"id":"disabled","policy":{"state":"disabled"}}]}`, true, []string{"enabled"}, false},
		{"enterprise no fallback", `{"data":[{"id":"enabled","policy":{"state":"enabled"}}]}`, false, []string{}, false},
		{"empty", `{"data":[]}`, true, []string{}, false},
		{"malformed item", `{"data":[{"id":"yes","model_picker_enabled":true},{"id":7},{"id":"also","model_picker_enabled":true,"capabilities":{"limits":"bad"}}]}`, false, []string{"yes", "also"}, false},
		{"duplicate", `{"data":[{"id":"yes","model_picker_enabled":true},{"id":"yes","model_picker_enabled":true}]}`, false, []string{"yes"}, false},
		{"missing", `{}`, false, nil, true},
		{"null", `{"data":null}`, false, nil, true},
		{"invalid", `{"data":{}}`, false, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			found, err := parseCopilotModels([]byte(tc.body), tc.fallback)
			if (err != nil) != tc.invalid {
				t.Fatalf("error = %v", err)
			}
			if got := found.Available; !tc.invalid && !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestCopilotDiscoveryHTTP(t *testing.T) {
	for _, status := range []int{200, 403, 429} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" || r.URL.Path != "/models" {
					t.Error("incorrect discovery request")
				}
				if r.Header.Get("Authorization") != "Bearer synthetic-session-token" || r.Header.Get("Copilot-Integration-Id") != "vscode-chat" || r.Header.Get("X-GitHub-Api-Version") != "2026-06-01" {
					t.Error("incorrect discovery headers")
				}
				w.WriteHeader(status)
				if status != 200 {
					fmt.Fprint(w, "sensitive-response-body")
					return
				}
				fmt.Fprint(w, `{"data":[{"id":"claude-sonnet-5","model_picker_enabled":true},{"id":"http-new","model_picker_enabled":true,"capabilities":{"limits":{"max_prompt_tokens":1000,"max_output_tokens":100}}}]}`)
			}))
			defer srv.Close()
			pat := seedCopilotTestToken(t, srv.URL)
			got, err := DiscoverCopilotModels(context.Background(), pat)
			if status == 200 {
				if err != nil || !reflect.DeepEqual(got.Available, []string{"claude-sonnet-5", "http-new"}) {
					t.Fatalf("got %v, %v", got.Available, err)
				}
				if len(got.Models) != 1 || got.Models[0].ID != "http-new" || got.Models[0].ContextWindow != 1000 {
					t.Fatalf("models = %+v", got.Models)
				}
			} else if err == nil || strings.Contains(err.Error(), "sensitive-response-body") {
				t.Fatalf("unexpected error %v", err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			if _, err := DiscoverCopilotModels(ctx, pat); err == nil {
				t.Error("cancellation ignored")
			}
		})
	}
}

func TestModelAvailabilityFiltersWithoutDeletingCatalog(t *testing.T) {
	snapshot := SnapshotCatalog()
	t.Cleanup(func() { RestoreCatalog(snapshot) })
	before := len(ModelsForProvider("anthropic"))
	ids := []string{"claude-sonnet-5"}
	SetModelAvailability("github-copilot", ids)
	ids[0] = "mutated"
	models := ModelsForProvider("github-copilot")
	if len(models) != 1 || models[0].ID != "claude-sonnet-5" {
		t.Fatalf("models = %v", models)
	}
	if len(ModelsForProvider("anthropic")) != before {
		t.Error("changed another provider")
	}
	SetModelAvailability("github-copilot", []string{})
	// Hiding a model must not change wire metadata for a session already using it.
	model, err := FindModel("github-copilot", "gpt-5.4")
	if err != nil || model.API != APIResponses {
		t.Fatalf("availability refresh lost routing metadata: %+v, %v", model, err)
	}
	if len(ModelsForProvider("github-copilot")) != 0 {
		t.Error("empty availability did not hide models")
	}
	SetModelAvailability("github-copilot", nil)
	if len(ModelsForProvider("github-copilot")) != 37 {
		t.Error("clearing restriction did not restore catalog")
	}
}

const copilotModelsFixture = `{"data":[
	{"id":"new-claude","name":"New Claude","model_picker_enabled":true,"supported_endpoints":["/v1/messages","/chat/completions"],
	 "capabilities":{"limits":{"max_context_window_tokens":500000,"max_prompt_tokens":400000,"max_output_tokens":64000},
	 "supports":{"tool_calls":true,"adaptive_thinking":true,"reasoning_effort":["low","medium","high"]}}},
	{"id":"new-gpt","name":"New GPT","model_picker_enabled":true,"supported_endpoints":["/responses"],
	 "capabilities":{"limits":{"max_prompt_tokens":300000,"max_output_tokens":100000},
	 "supports":{"tool_calls":true,"reasoning_effort":["low","medium","high","xhigh"]}}},
	{"id":"new-chat","model_picker_enabled":true,"supported_endpoints":["/chat/completions"],
	 "capabilities":{"limits":{"max_context_window_tokens":128000,"max_output_tokens":16000},"supports":{"tool_calls":true}}},
	{"id":"claude-next","model_picker_enabled":true,"supported_endpoints":["/v1/messages"],
	 "capabilities":{"limits":{"max_context_window_tokens":200000,"max_output_tokens":32000},
	 "supports":{"tool_calls":true,"reasoning_effort":["low","high"]}}},
	{"id":"claude-legacy-4.5","model_picker_enabled":true,"supported_endpoints":["/v1/messages"],
	 "capabilities":{"limits":{"max_context_window_tokens":200000,"max_output_tokens":32000},
	 "supports":{"tool_calls":true,"adaptive_thinking":true,"max_thinking_budget":32000}}},
	{"id":"gpt-guess","model_picker_enabled":true,
	 "capabilities":{"limits":{"max_context_window_tokens":200000,"max_output_tokens":32000},"supports":{"tool_calls":true}}},
	{"id":"no-limits","model_picker_enabled":true,"capabilities":{"supports":{"tool_calls":true}}},
	{"id":"claude-sonnet-5","name":"Renamed","model_picker_enabled":true,"supported_endpoints":["/chat/completions"],
	 "capabilities":{"limits":{"max_context_window_tokens":1000,"max_output_tokens":100},"supports":{"tool_calls":true}}}
]}`

func TestParseCopilotModelsBuildsCatalogEntries(t *testing.T) {
	found, err := parseCopilotModels([]byte(copilotModelsFixture), true)
	if err != nil {
		t.Fatal(err)
	}
	wantAvailable := []string{"new-claude", "new-gpt", "new-chat", "claude-next", "claude-legacy-4.5", "gpt-guess", "no-limits", "claude-sonnet-5"}
	if !reflect.DeepEqual(found.Available, wantAvailable) {
		t.Fatalf("available = %v", found.Available)
	}
	byID := map[string]Model{}
	for _, m := range found.Models {
		byID[m.ID] = m
	}
	if _, ok := byID["no-limits"]; ok {
		t.Error("model without limits was built")
	}
	claude := byID["new-claude"]
	// The smaller prompt limit bounds the window used for compaction.
	if claude.API != APIAnthropicMessages || claude.DisplayName != "New Claude" || claude.ContextWindow != 400000 || claude.MaxOutput != 64000 || !claude.Reasoning || !claude.AdaptiveThinking || claude.Provider != ProviderGitHubCopilot || claude.BaseURL != copilotDefaultBaseURL {
		t.Fatalf("claude = %+v", claude)
	}
	if got := AvailableReasoningLevels(claude); !reflect.DeepEqual(got, []string{"", "low", "medium", "high"}) {
		t.Errorf("claude levels = %v", got)
	}
	gpt := byID["new-gpt"]
	if gpt.API != APIResponses || gpt.ContextWindow != 300000 || !gpt.Reasoning {
		t.Fatalf("gpt = %+v", gpt)
	}
	if got := AvailableReasoningLevels(gpt); !reflect.DeepEqual(got, []string{"", "low", "medium", "high", "xhigh"}) {
		t.Errorf("gpt levels = %v", got)
	}
	chat := byID["new-chat"]
	if chat.API != APICompletions || chat.DisplayName != "new-chat" || chat.Reasoning {
		t.Fatalf("chat = %+v", chat)
	}
	// Newer Claude IDs are adaptive even without the flag and keep the
	// advertised efforts.
	next := byID["claude-next"]
	if !next.AdaptiveThinking {
		t.Fatalf("claude-next = %+v", next)
	}
	if got := AvailableReasoningLevels(next); !reflect.DeepEqual(got, []string{"", "low", "high"}) {
		t.Errorf("claude-next levels = %v", got)
	}
	if legacy := byID["claude-legacy-4.5"]; legacy.AdaptiveThinking || !legacy.Reasoning {
		t.Errorf("legacy Claude = %+v", legacy)
	}
	// Without advertised endpoints the ID heuristic picks the API.
	if guess := byID["gpt-guess"]; guess.API != APIResponses {
		t.Errorf("gpt-guess API = %q", guess.API)
	}
}

func TestSetAccountModelsAddsOnlyMissingModels(t *testing.T) {
	snapshot := SnapshotCatalog()
	t.Cleanup(func() { RestoreCatalog(snapshot) })
	static, err := FindModel(ProviderGitHubCopilot, "claude-sonnet-5")
	if err != nil {
		t.Fatal(err)
	}
	found, err := parseCopilotModels([]byte(copilotModelsFixture), true)
	if err != nil {
		t.Fatal(err)
	}
	SetAccountModels(ProviderGitHubCopilot, found.Available, found.Models)

	ids := map[string]bool{}
	for _, m := range ModelsForProvider(ProviderGitHubCopilot) {
		ids[m.ID] = true
	}
	want := map[string]bool{"new-claude": true, "new-gpt": true, "new-chat": true, "claude-next": true, "claude-legacy-4.5": true, "gpt-guess": true, "claude-sonnet-5": true}
	if !reflect.DeepEqual(ids, want) {
		t.Fatalf("visible = %v", ids)
	}
	kept, err := FindModel(ProviderGitHubCopilot, "claude-sonnet-5")
	if err != nil || !reflect.DeepEqual(kept, static) {
		t.Fatalf("static entry replaced: %+v", kept)
	}

	// User models stay the highest-precedence overlay over discovered IDs.
	SetUserModels([]Model{{Provider: ProviderGitHubCopilot, ID: "new-gpt", DisplayName: "Mine", ContextWindow: 1234, MaxOutput: 100}})
	if m, err := FindModel(ProviderGitHubCopilot, "new-gpt"); err != nil || m.DisplayName != "Mine" {
		t.Fatalf("user override lost: %+v, %v", m, err)
	}
	SetUserModels(nil)
	// Another provider's update leaves Copilot additions alone.
	SetAccountModels("other-provider", nil, nil)
	if _, err := FindModel(ProviderGitHubCopilot, "new-gpt"); err != nil {
		t.Fatal("unrelated provider cleared Copilot additions")
	}

	SetAccountModels(ProviderGitHubCopilot, nil, nil)
	if _, err := FindModel(ProviderGitHubCopilot, "new-gpt"); err == nil {
		t.Error("clearing kept discovered models")
	}
	if len(ModelsForProvider(ProviderGitHubCopilot)) != len(snapshotCopilotStatic(t)) {
		t.Error("clearing did not restore the static catalog")
	}
}

func snapshotCopilotStatic(t *testing.T) []Model {
	t.Helper()
	var out []Model
	for _, m := range Catalog {
		if m.Provider == ProviderGitHubCopilot {
			out = append(out, m)
		}
	}
	return out
}
