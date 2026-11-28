package modes

import (
	"fmt"
	"time"

	"github.com/bnema/zut/packages/provider"
)

// weeklyLimitLabel formats the remaining seven-day subscription allowance for
// the status bar. Providers report windows in either slot, so the weekly one
// is found by length. It returns "" when the active provider reported no
// weekly window, and "weekly:?" once the reported window has reset, because
// the snapshot no longer describes the current window.
func weeklyLimitLabel(limits *provider.SubscriptionLimits, activeProvider string, now time.Time) string {
	if limits == nil || limits.Provider != activeProvider {
		return ""
	}
	week, ok := limits.Window(provider.WeekWindowMinutes)
	if !ok {
		return ""
	}
	if reset := week.ResetsAtUnix; reset > 0 && !now.Before(time.Unix(reset, 0)) {
		return "weekly:?"
	}
	return fmt.Sprintf("weekly:%.0f%%", week.RemainingPercent())
}
