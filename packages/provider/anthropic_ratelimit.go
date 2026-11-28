package provider

import (
	"math"
	"net/http"
	"strconv"
	"strings"
)

// parseAnthropicUnifiedLimits reads the subscription rate-limit headers the
// Claude Code CLI uses for its usage meter. The windows are reported as
// anthropic-ratelimit-unified-{5h,7d}-{utilization,reset}; utilization is a
// 0-1 fraction and reset is Unix seconds. The 5h window maps to Primary and
// the 7d window to Secondary. It returns nil when the limiter did not run (no
// unified status header) or no window was reported.
func parseAnthropicUnifiedLimits(provider string, h http.Header) *SubscriptionLimits {
	if h.Get("anthropic-ratelimit-unified-status") == "" {
		return nil
	}
	return nonEmptyLimits(&SubscriptionLimits{
		Provider:  provider,
		Primary:   parseAnthropicLimitWindow(h, "5h", FiveHourWindowMinutes),
		Secondary: parseAnthropicLimitWindow(h, "7d", WeekWindowMinutes),
	})
}

func parseAnthropicLimitWindow(h http.Header, window string, minutes int64) LimitWindow {
	prefix := "anthropic-ratelimit-unified-" + window + "-"
	utilization, err := strconv.ParseFloat(strings.TrimSpace(h.Get(prefix+"utilization")), 64)
	var reset int64
	if r, rerr := strconv.ParseFloat(strings.TrimSpace(h.Get(prefix+"reset")), 64); rerr == nil && r > 0 && r < 1<<62 {
		reset = int64(r)
	}
	// Round to four decimals so 0.12 maps to 12, not 12.000000000000002.
	return limitWindow(math.Round(utilization*1e6)/1e4, err == nil, minutes, reset)
}
