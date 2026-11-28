package provider

import (
	"math"
	"net/http"
	"strconv"
	"strings"
)

// SubscriptionLimits is an account-wide subscription allowance snapshot
// reported alongside a model response. It describes the whole account, not
// the current session, and is never persisted or summed.
type SubscriptionLimits struct {
	// Provider is the client identity that reported the snapshot, so a host
	// can drop it after switching providers.
	Provider string      `json:"provider"`
	FiveHour LimitWindow `json:"five_hour"`
	SevenDay LimitWindow `json:"seven_day"`
}

// LimitWindow is one rolling allowance window. Known is false when the
// provider did not report the window. The struct stays comparable so hosts
// can detect changes with ==.
type LimitWindow struct {
	Known bool `json:"known,omitempty"`
	// Utilization is the used share of the window, from 0 to 1.
	Utilization float64 `json:"utilization,omitempty"`
	// ResetsAtUnix is the window reset time in Unix seconds, 0 if unknown.
	ResetsAtUnix int64 `json:"resets_at_unix,omitempty"`
}

// RemainingPercent returns the unused share of the window as 0-100.
func (w LimitWindow) RemainingPercent() float64 {
	return math.Max(0, math.Min(100, 100-w.Utilization*100))
}

// parseAnthropicUnifiedLimits reads the subscription rate-limit headers the
// Claude Code CLI uses for its usage meter. The windows are reported as
// anthropic-ratelimit-unified-{5h,7d}-{utilization,reset}; utilization is a
// 0-1 fraction and reset is Unix seconds. It returns nil when the limiter did
// not run (no unified status header) or no window was reported.
func parseAnthropicUnifiedLimits(provider string, h http.Header) *SubscriptionLimits {
	if h.Get("anthropic-ratelimit-unified-status") == "" {
		return nil
	}
	limits := &SubscriptionLimits{
		Provider: provider,
		FiveHour: parseAnthropicLimitWindow(h, "5h"),
		SevenDay: parseAnthropicLimitWindow(h, "7d"),
	}
	if !limits.FiveHour.Known && !limits.SevenDay.Known {
		return nil
	}
	return limits
}

func parseAnthropicLimitWindow(h http.Header, window string) LimitWindow {
	prefix := "anthropic-ratelimit-unified-" + window + "-"
	raw := strings.TrimSpace(h.Get(prefix + "utilization"))
	if raw == "" {
		return LimitWindow{}
	}
	utilization, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(utilization) || math.IsInf(utilization, 0) || utilization < 0 {
		return LimitWindow{}
	}
	out := LimitWindow{Known: true, Utilization: math.Min(utilization, 1)}
	if reset, err := strconv.ParseFloat(strings.TrimSpace(h.Get(prefix+"reset")), 64); err == nil && reset > 0 && !math.IsInf(reset, 0) {
		out.ResetsAtUnix = int64(reset)
	}
	return out
}
