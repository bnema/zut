package provider

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"strings"
	"sync"
)

// UserModelsFile is the JSON format for user-defined models.
// Place a models.json in $ZUT_HOME to add models that aren't in the
// baked-in catalog or to override catalog entries. Custom providers
// (not in the built-in set) may specify a baseUrl and api format at
// the provider level:
//
//	{
//	  "providers": {
//	    "my-company": {
//	      "baseUrl": "https://llm.mycompany.com/v1",
//	      "api": "openai",
//	      "models": [
//	        {
//	          "id": "company-llm-v2",
//	          "name": "Company LLM v2",
//	          "contextWindow": 128000,
//	          "maxTokens": 32000
//	        }
//	      ]
//	    }
//	  }
//	}
type UserModelsFile struct {
	Providers map[string]UserProvider `json:"providers"`
}

// UserProvider groups models under a provider key.
type UserProvider struct {
	BaseURL string `json:"baseUrl,omitempty"`
	API     string `json:"api,omitempty"`  // "openai" (default), "openai-responses", or "anthropic"
	Auth    string `json:"auth,omitempty"` // "none" disables credentials, including stored keys
	// Discover enables live model listing from the provider-level
	// baseUrl's /models endpoint. Off by default so existing custom
	// providers never gain unexpected network traffic.
	Discover bool        `json:"discover,omitempty"`
	Models   []UserModel `json:"models"`
}

// CustomProviderConfig holds runtime config for a user-defined provider
// that isn't part of the built-in catalog.
type CustomProviderConfig struct {
	BaseURL string
	API     string // "openai", "openai-responses", or "anthropic"
	NoAuth  bool   // explicitly configured for keyless access
	// Discover reports whether live model discovery is enabled. It is
	// only true when a provider-level BaseURL is present.
	Discover bool
}

var (
	customProvidersMu sync.RWMutex
	customProviders   = map[string]CustomProviderConfig{}
)

// CustomProviders returns a snapshot of the user-defined providers loaded
// from models.json. Callers cannot mutate provider-owned registry state.
func CustomProviders() map[string]CustomProviderConfig {
	customProvidersMu.RLock()
	defer customProvidersMu.RUnlock()
	return maps.Clone(customProviders)
}

// UserModel is a single model entry in the user's models.json.
type UserModel struct {
	ID                string            `json:"id"`
	Name              string            `json:"name"`
	Reasoning         bool              `json:"reasoning"`
	ReasoningLevelMap map[string]string `json:"reasoningLevelMap,omitempty"`
	ContextWindow     int               `json:"contextWindow"`
	MaxTokens         int               `json:"maxTokens"`
	PriceInput        float64           `json:"priceInput"`
	PriceOutput       float64           `json:"priceOutput"`
	PriceCacheRead    float64           `json:"priceCacheRead"`
	PriceCacheWrite   float64           `json:"priceCacheWrite"`
	BaseURL           string            `json:"baseUrl,omitempty"`
	Input             []string          `json:"input"` // informational only
	API               string            `json:"api"`   // informational only
}

func normalizeReasoningLevelMap(levelMap map[string]string, modelRef string) (map[string]string, []string) {
	if levelMap == nil {
		return nil, nil
	}
	normalized := make(map[string]string, len(levelMap))
	var warnings []string
	for rawLevel, rawTarget := range levelMap {
		level := NormalizeReasoning(rawLevel)
		if reasoningLevelRank(level) == 0 {
			warnings = append(warnings, fmt.Sprintf("models.json: %s reasoningLevelMap has unknown level %q; entry ignored", modelRef, rawLevel))
			continue
		}
		target := NormalizeReasoning(rawTarget)
		if rawTarget != "" && target == "" {
			// Explicit off aliases remove the level just like an empty value.
			normalized[level] = ""
			continue
		}
		if target != "" && reasoningLevelRank(target) == 0 {
			warnings = append(warnings, fmt.Sprintf("models.json: %s reasoningLevelMap has unknown target %q; entry ignored", modelRef, rawTarget))
			continue
		}
		normalized[level] = target
	}
	return normalized, warnings
}

// LoadUserModels reads a models.json file and returns the models
// converted to the internal Model type. Returns nil on any error
// (missing file, bad JSON, etc.) so the caller can treat it as
// optional without error handling.
func LoadUserModels(path string) []Model {
	models, _ := LoadUserModelsWithWarnings(path)
	return models
}

// LoadUserModelsWithWarnings is like LoadUserModels but also returns
// human-readable warnings about every recoverable issue it found in
// the file (unknown provider id, empty model id, malformed JSON for a
// single provider block, etc.). The caller is responsible for
// surfacing the warnings; the file is never rejected wholesale unless
// the top-level JSON itself fails to parse.
func LoadUserModelsWithWarnings(path string) ([]Model, []string) {
	models, warnings, err := ReadUserModels(path)
	if err != nil {
		warnings = append(warnings, err.Error())
	}
	return models, warnings
}

// ReadUserModels is LoadUserModelsWithWarnings with the failures that leave the
// file's content unknown, a read or parse error, returned apart. The custom
// provider registry is then left as it was; an absent file clears it.
func ReadUserModels(path string) ([]Model, []string, error) {
	var warnings []string
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		setCustomProviders(map[string]CustomProviderConfig{})
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("models.json: %w", err)
	}
	var file UserModelsFile
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, nil, fmt.Errorf("models.json: parse error: %w (file ignored)", err)
	}

	var out []Model
	// A fresh registry drops removed entries and is published in one step.
	registry := map[string]CustomProviderConfig{}
	for providerName, prov := range file.Providers {
		if providerName == "" {
			warnings = append(warnings, "models.json: empty provider key skipped")
			continue
		}
		// Normalize legacy transport aliases to their provider names.
		normalized := providerName
		switch providerName {
		case "openai-responses":
			normalized = "openai"
		case "anthropic-messages":
			normalized = "anthropic"
		case "moonshot", "moonshot-ai", "kimi-code":
			normalized = "kimi"
		case "deepseek-chat", "deepseek-ai":
			normalized = "deepseek"
		}

		// Register custom providers that carry endpoint metadata either at
		// the provider level or on any model. Model-level baseUrl-only
		// configs still need a custom provider entry so Resolve/NewClient
		// accept the provider name and choose a wire format.
		hasModelBaseURL := false
		for _, um := range prov.Models {
			if um.BaseURL != "" {
				hasModelBaseURL = true
				break
			}
		}
		// Discovery needs one endpoint to list from, so it is tied to the
		// provider-level baseUrl rather than per-model overrides.
		discover := prov.Discover
		if discover && strings.TrimSpace(prov.BaseURL) == "" {
			warnings = append(warnings, fmt.Sprintf("models.json: provider %q sets discover without a provider-level baseUrl; discovery disabled", providerName))
			discover = false
		}
		if prov.Auth != "" && prov.BaseURL == "" && !hasModelBaseURL {
			warnings = append(warnings, fmt.Sprintf("models.json: provider %q sets auth without a baseUrl; ignored", providerName))
		}
		if prov.BaseURL != "" || prov.API != "" || hasModelBaseURL {
			auth := strings.ToLower(strings.TrimSpace(prov.Auth))
			if auth != "" && auth != "none" {
				warnings = append(warnings, fmt.Sprintf("models.json: provider %q has unknown auth %q; using credentials when available", providerName, prov.Auth))
			}
			if prov.BaseURL == "" && !hasModelBaseURL {
				auth = ""
			}
			if auth == "none" && isBuiltinProviderID(normalized) {
				// Built-in providers keep their normal credential flow; a
				// models.json override must not weaken it.
				warnings = append(warnings, fmt.Sprintf("models.json: provider %q is a built-in provider; auth \"none\" ignored", providerName))
				auth = ""
			}
			api := strings.ToLower(strings.TrimSpace(prov.API))
			if api == "" {
				api = "openai"
			}
			// Normalize common aliases for the wire format.
			switch api {
			case "openai-completions", "openai-chat", "chat", "openai":
				api = "openai"
			case "openai-responses", "responses":
				api = APIResponses
			case "anthropic-messages", "messages", "anthropic":
				api = "anthropic"
			default:
				warnings = append(warnings, fmt.Sprintf("models.json: provider %q has unknown api %q; defaulting to openai", providerName, prov.API))
				api = "openai"
			}
			registry[normalized] = CustomProviderConfig{
				BaseURL:  prov.BaseURL,
				API:      api,
				NoAuth:   auth == "none",
				Discover: discover,
			}
		}

		for i, um := range prov.Models {
			if um.ID == "" {
				warnings = append(warnings, fmt.Sprintf("models.json: provider %q entry #%d has empty id; skipped", providerName, i))
				continue
			}
			if um.ContextWindow < 0 || um.MaxTokens < 0 {
				warnings = append(warnings, fmt.Sprintf("models.json: %s/%s has negative contextWindow/maxTokens; clamped to 0", normalized, um.ID))
				if um.ContextWindow < 0 {
					um.ContextWindow = 0
				}
				if um.MaxTokens < 0 {
					um.MaxTokens = 0
				}
			}
			levelMap, levelWarnings := normalizeReasoningLevelMap(um.ReasoningLevelMap, normalized+"/"+um.ID)
			warnings = append(warnings, levelWarnings...)
			if !um.Reasoning && len(levelMap) > 0 {
				warnings = append(warnings, fmt.Sprintf("models.json: %s reasoningLevelMap ignored because reasoning is false", normalized+"/"+um.ID))
				levelMap = nil
			}

			// Propagate provider-level BaseURL to models without their own.
			modelBaseURL := um.BaseURL
			if modelBaseURL == "" {
				modelBaseURL = prov.BaseURL
			}
			modelAPI := ""
			if cfg, ok := registry[normalized]; ok && (prov.API != "" || !isBuiltinProviderID(normalized)) {
				// A built-in provider without an explicit api keeps its own
				// protocol routing; the openai default is for custom providers.
				modelAPI = cfg.API
			}
			m := Model{
				Provider:          normalized,
				ID:                um.ID,
				DisplayName:       um.Name,
				API:               modelAPI,
				ContextWindow:     um.ContextWindow,
				MaxOutput:         um.MaxTokens,
				Reasoning:         um.Reasoning,
				ReasoningLevelMap: levelMap,
				PriceInput:        um.PriceInput,
				PriceOutput:       um.PriceOutput,
				PriceCacheRead:    um.PriceCacheRead,
				PriceCacheWrite:   um.PriceCacheWrite,
				BaseURL:           modelBaseURL,
				Source:            "user",
			}
			if m.DisplayName == "" {
				m.DisplayName = m.ID
			}
			out = append(out, m)
		}
	}
	setCustomProviders(registry)
	return out, warnings, nil
}

func setCustomProviders(registry map[string]CustomProviderConfig) {
	customProvidersMu.Lock()
	defer customProvidersMu.Unlock()
	customProviders = registry
}

// SetUserModels replaces the durable user-model overlay. User models take
// precedence over the baked-in, live-discovered, and managed catalogs. Keeping
// the overlay separate means a later live refresh cannot discard it.
func SetUserModels(models []Model) {
	activeMu.Lock()
	defer activeMu.Unlock()
	userModels = cloneModels(models)
}
