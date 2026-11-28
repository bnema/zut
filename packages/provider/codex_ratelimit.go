package provider

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
)

// codexRateLimitsEvent is the Responses stream frame the ChatGPT Codex
// backend sends with the account allowance.
const codexRateLimitsEvent = "codex.rate_limits"

// reportsSubscriptionLimits reports whether this client talks to the ChatGPT
// Codex subscription backend. The Responses client is shared with API-key and
// Copilot providers, whose responses carry no ChatGPT allowance, so only the
// Codex constructor sets the capability; a provider name is not enough.
func (c *codexClient) reportsSubscriptionLimits() bool {
	return c.capabilities.SubscriptionLimits
}

// headerLimits returns the allowance in subscription response headers.
func (c *codexClient) headerLimits(h http.Header) *SubscriptionLimits {
	if !c.reportsSubscriptionLimits() {
		return nil
	}
	return parseCodexHeaderLimits(ProviderOpenAICodex, h)
}

// eventLimits returns the allowance in a subscription codex.rate_limits frame.
func (c *codexClient) eventLimits(data string) *SubscriptionLimits {
	if !c.reportsSubscriptionLimits() {
		return nil
	}
	return parseCodexEventLimits(ProviderOpenAICodex, data)
}

// parseCodexHeaderLimits reads the default Codex allowance from HTTP response
// headers: x-codex-{primary,secondary}-{used-percent,window-minutes,reset-at},
// with used-percent as 0-100 and reset-at as Unix seconds. Other limit
// families (x-<name>-primary-...) describe model-specific meters and are
// ignored. It returns nil when no window was reported.
func parseCodexHeaderLimits(provider string, h http.Header) *SubscriptionLimits {
	window := func(slot string) LimitWindow {
		prefix := "x-codex-" + slot + "-"
		used, err := strconv.ParseFloat(strings.TrimSpace(h.Get(prefix+"used-percent")), 64)
		return limitWindow(used, err == nil, headerInt(h, prefix+"window-minutes"), headerInt(h, prefix+"reset-at"))
	}
	return nonEmptyLimits(&SubscriptionLimits{Provider: provider, Primary: window("primary"), Secondary: window("secondary")})
}

// headerInt parses an integer header, or 0 when it is missing or invalid.
// ParseInt saturates on overflow, so its value is used only without error.
func headerInt(h http.Header, name string) int64 {
	v, err := strconv.ParseInt(strings.TrimSpace(h.Get(name)), 10, 64)
	if err != nil {
		return 0
	}
	return v
}

// parseCodexEventLimits reads a codex.rate_limits stream frame. It returns
// nil for other frames, for model-specific limit families, and when no window
// was reported.
func parseCodexEventLimits(provider, data string) *SubscriptionLimits {
	type eventWindow struct {
		UsedPercent   *float64 `json:"used_percent"`
		WindowMinutes *int64   `json:"window_minutes"`
		ResetAt       *int64   `json:"reset_at"`
	}
	var ev struct {
		Type             string  `json:"type"`
		MeteredLimitName *string `json:"metered_limit_name"`
		LimitName        *string `json:"limit_name"`
		RateLimits       *struct {
			Primary   *eventWindow `json:"primary"`
			Secondary *eventWindow `json:"secondary"`
		} `json:"rate_limits"`
	}
	if json.Unmarshal([]byte(data), &ev) != nil || ev.Type != codexRateLimitsEvent || ev.RateLimits == nil {
		return nil
	}
	name := ev.MeteredLimitName
	if name == nil {
		name = ev.LimitName
	}
	if name != nil {
		if id := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(*name)), "-", "_"); id != "" && id != "codex" {
			return nil
		}
	}
	window := func(w *eventWindow) LimitWindow {
		if w == nil || w.UsedPercent == nil {
			return LimitWindow{}
		}
		var minutes, reset int64
		if w.WindowMinutes != nil {
			minutes = *w.WindowMinutes
		}
		if w.ResetAt != nil {
			reset = *w.ResetAt
		}
		return limitWindow(*w.UsedPercent, true, minutes, reset)
	}
	return nonEmptyLimits(&SubscriptionLimits{Provider: provider, Primary: window(ev.RateLimits.Primary), Secondary: window(ev.RateLimits.Secondary)})
}
