package modes

import (
	"fmt"
	"time"

	"github.com/bnema/zut/packages/provider"
)

// weeklyLimitLabel formats the remaining seven-day subscription allowance for
// the status bar. It returns "" when the active provider reported no weekly
// window, and "weekly:?" once the reported window has reset, because the
// snapshot no longer describes the current window.
func weeklyLimitLabel(limits *provider.SubscriptionLimits, activeProvider string, now time.Time) string {
	if limits == nil || limits.Provider != activeProvider || !limits.SevenDay.Known {
		return ""
	}
	if reset := limits.SevenDay.ResetsAtUnix; reset > 0 && !now.Before(time.Unix(reset, 0)) {
		return "weekly:?"
	}
	return fmt.Sprintf("weekly:%.0f%%", limits.SevenDay.RemainingPercent())
}
