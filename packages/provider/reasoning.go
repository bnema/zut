package provider

import "strings"

var reasoningLevelOrder = []string{"", "minimum", "low", "medium", "high", "xhigh", "max"}

// AvailableReasoningLevels returns the distinct reasoning levels supported by
// a model. Optional per-model overrides can remove, remap, or extend protocol
// defaults. The empty string represents off.
func AvailableReasoningLevels(model Model) []string {
	defaults := defaultReasoningLevels(model)
	if !model.Reasoning || len(model.ReasoningLevelMap) == 0 {
		return defaults
	}

	available := map[string]bool{"": containsReasoningLevel(defaults, "")}
	for _, level := range reasoningLevelOrder[1:] {
		if !containsReasoningLevel(defaults, level) {
			if _, overridden := model.ReasoningLevelMap[level]; !overridden {
				continue
			}
		}
		effective := level
		if mapped, overridden := model.ReasoningLevelMap[level]; overridden {
			effective = NormalizeReasoning(mapped)
		}
		if reasoningLevelRank(effective) > 0 {
			available[effective] = true
		}
	}

	levels := []string{}
	for _, level := range reasoningLevelOrder {
		if available[level] {
			levels = append(levels, level)
		}
	}
	return levels
}

func defaultReasoningLevels(model Model) []string {
	if !model.Reasoning {
		return []string{""}
	}

	id := strings.ToLower(model.ID)
	// Opus 5.5/5.6, Sonnet 5.5/5.6 and Fable 5.2 always use adaptive thinking, including at lowest effort.
	switch id {
	case "claude-opus-5-5", "claude-opus-5.5", "claude-opus-5-6", "claude-opus-5.6",
		"claude-sonnet-5-5", "claude-sonnet-5.5", "claude-sonnet-5-6", "claude-sonnet-5.6",
		"claude-fable-5-2", "claude-fable-5.2":
		return []string{"low", "medium", "high", "xhigh", "max"}
	}
	if (model.Provider == "google" || model.Provider == "google-vertex") && strings.Contains(id, "gemini-3") {
		if strings.Contains(id, "-pro") {
			return []string{"", "low", "high"}
		}
		return []string{"", "minimum", "low", "medium", "high"}
	}
	if model.AdaptiveThinkingCompat {
		return []string{"", "high"}
	}
	if model.AdaptiveThinking {
		return []string{"", "low", "medium", "high", "xhigh", "max"}
	}
	if model.API == APIResponses || model.Provider == "openai-codex" || model.Provider == "openai-responses" || model.Provider == "azure-openai-responses" {
		levels := []string{"", "low", "medium", "high", "xhigh"}
		if isGPT56OrGPT6Family(id) {
			levels = append(levels, "max")
		}
		return levels
	}
	if model.Provider == "google" || model.Provider == "google-vertex" {
		if strings.Contains(id, "gemini-2.5") {
			return []string{"", "minimum", "low", "medium", "high", "xhigh"}
		}
		return []string{""}
	}
	if usesReasoningBudget(model) {
		return []string{"", "minimum", "low", "medium", "high", "xhigh"}
	}
	if model.Provider == ProviderMistral {
		switch {
		case strings.HasPrefix(id, "mistral-5-"):
			return []string{"", "low", "high", "max"}
		case strings.HasPrefix(id, "mistral-large-4"), id == "mistral-large-latest":
			return []string{"", "low", "medium", "high"}
		default:
			return []string{"", "high"}
		}
	}
	if model.Provider == "amazon-bedrock" {
		return []string{""}
	}
	return []string{"", "low", "medium", "high"}
}

func containsReasoningLevel(levels []string, target string) bool {
	for _, level := range levels {
		if level == target {
			return true
		}
	}
	return false
}

func hasReasoningLevelOverride(model Model, level string) bool {
	_, ok := model.ReasoningLevelMap[NormalizeReasoning(level)]
	return ok
}

// reasoningEffortForModel applies a model-specific wire effort mapping after
// the requested level has been clamped to one the model exposes. The fallback
// is the conservative protocol mapping for providers without exact metadata.
func reasoningEffortForModel(model Model, requested, clamped, fallback string) string {
	if wire, ok := model.ReasoningEffortMap[NormalizeReasoning(clamped)]; ok {
		return wire
	}
	if hasReasoningLevelOverride(model, requested) {
		return clamped
	}
	return fallback
}

// ClampReasoningForModel maps a configured level to the nearest level exposed
// for the active model. Ties prefer the higher level.
func ClampReasoningForModel(model Model, level string) string {
	normalized := NormalizeReasoning(level)
	available := AvailableReasoningLevels(model)
	if mapped, overridden := model.ReasoningLevelMap[normalized]; overridden {
		target := NormalizeReasoning(mapped)
		if target != "" && containsReasoningLevel(available, target) {
			return target
		}
	}
	for _, candidate := range available {
		if candidate == normalized {
			return candidate
		}
	}
	return nearestReasoningLevel(available, normalized)
}

func nearestReasoningLevel(available []string, requested string) string {
	if len(available) == 0 {
		return ""
	}
	if requested == "" || len(available) == 1 {
		return available[0]
	}
	requestedRank := reasoningLevelRank(requested)
	if requestedRank == 0 {
		return available[0]
	}
	best, bestDistance := available[0], len(reasoningLevelOrder)
	for _, candidate := range available {
		if candidate == "" {
			continue
		}
		distance := reasoningLevelRank(candidate) - requestedRank
		if distance < 0 {
			distance = -distance
		}
		if distance <= bestDistance {
			best, bestDistance = candidate, distance
		}
	}
	return best
}

func reasoningLevelRank(level string) int {
	for rank, candidate := range reasoningLevelOrder {
		if candidate == level {
			return rank
		}
	}
	return 0
}

func usesReasoningBudget(model Model) bool {
	switch model.Provider {
	case "anthropic", "fireworks", "kimi", "minimax", "minimax-cn", "vercel-ai-gateway":
		return true
	}
	return model.API == APIAnthropicMessages || model.API == "anthropic" // "anthropic" is the legacy user-model API value
}

// NormalizeReasoning canonicalizes zut's user-facing reasoning levels.
// Empty string means reasoning is disabled. "maximum" remains
// an alias for xhigh; "max" is the separate opt-in tier above it.
func NormalizeReasoning(level string) string {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "", "off", "none", "no", "false", "disabled":
		return ""
	case "min", "minimal", "minimum":
		return "minimum"
	case "low":
		return "low"
	case "med", "medium":
		return "medium"
	case "hi", "high":
		return "high"
	case "xhigh", "maximum":
		return "xhigh"
	case "max":
		return "max"
	default:
		return strings.ToLower(strings.TrimSpace(level))
	}
}

// ReasoningBudget returns zut's approximate token budget for reasoning-capable
// providers that accept explicit budgets.
func ReasoningBudget(level string) int {
	switch NormalizeReasoning(level) {
	case "minimum":
		return 1024
	case "low":
		return 2048
	case "medium":
		return 8192
	case "high":
		return 16384
	case "xhigh", "max":
		return 32768
	default:
		return 0
	}
}

// AnthropicAdaptiveEffort maps zut's user-facing reasoning levels onto the
// effort enum used by adaptive-thinking models. These models reject explicit
// thinking budgets; reasoning depth is controlled by output_config.effort.
func AnthropicAdaptiveEffort(level string) string {
	switch NormalizeReasoning(level) {
	case "minimum", "low":
		return "low"
	case "medium":
		return "medium"
	case "high":
		return "high"
	case "xhigh":
		return "xhigh"
	case "max":
		return "max"
	default:
		return ""
	}
}

// MistralReasoningEffort maps zut's clamped reasoning level onto the
// reasoning_effort enum accepted by Mistral's chat-completions API.
func MistralReasoningEffort(level string) string {
	switch NormalizeReasoning(level) {
	case "minimum", "low":
		return "low"
	case "medium":
		return "medium"
	case "high":
		return "high"
	case "xhigh", "max":
		return "max"
	default:
		return ""
	}
}

// OpenAIReasoningEffort maps zut's thinking setting onto the effort enum
// accepted by generic OpenAI-compatible chat-completions endpoints.
func OpenAIReasoningEffort(level string) string {
	switch NormalizeReasoning(level) {
	case "minimum", "low":
		// Many compatible endpoints only accept low/medium/high.
		return "low"
	case "medium":
		return "medium"
	case "high", "xhigh", "max":
		return "high"
	default:
		return ""
	}
}

// OpenAICompatAnthropicEffort maps zut's thinking setting when an adaptive
// Anthropic model is served over an OpenAI-compatible chat-completions wire.
// Adaptive models accept native xhigh and max effort values.
func OpenAICompatAnthropicEffort(level string) string {
	switch NormalizeReasoning(level) {
	case "minimum", "low":
		return "low"
	case "medium":
		return "medium"
	case "high":
		return "high"
	case "xhigh":
		return "xhigh"
	case "max":
		return "max"
	default:
		return ""
	}
}

// isGPT56OrGPT6Family reports whether id belongs to the GPT-5.6 or GPT-6.x
// families (for example gpt-6-astra or gpt-6.1-sol), which share native max
// reasoning and explicit prompt-cache support.
func isGPT56OrGPT6Family(id string) bool {
	id = strings.ToLower(strings.TrimSpace(id))
	return strings.HasPrefix(id, "gpt-5.6-") || strings.HasPrefix(id, "gpt-6-") || strings.HasPrefix(id, "gpt-6.")
}

// OpenAICodexReasoningEffort maps zut levels onto the Responses API effort
// enum. GPT-5.6 and GPT-6 support native max; other models clamp to xhigh.
func OpenAICodexReasoningEffort(level, model string) string {
	switch NormalizeReasoning(level) {
	case "minimum", "low":
		return "low"
	case "medium":
		return "medium"
	case "high":
		return "high"
	case "xhigh":
		return "xhigh"
	case "max":
		if isGPT56OrGPT6Family(model) {
			return "max"
		}
		return "xhigh"
	default:
		return ""
	}
}

// IsReasoningLevel reports whether level is a canonical zut reasoning level
// as returned by NormalizeReasoning, including "" for off.
func IsReasoningLevel(level string) bool {
	return containsReasoningLevel(reasoningLevelOrder, level)
}
