package provider

import "math"

// SubscriptionLimits is an account-wide subscription allowance snapshot
// reported alongside a model response. It describes the whole account, not
// the current session, and is never persisted or summed. Providers report up
// to two rolling windows; each window carries its own duration, so hosts pick
// a window by length rather than by slot.
type SubscriptionLimits struct {
	// Provider is the client identity that reported the snapshot, so a host
	// can drop it after switching providers.
	Provider  string      `json:"provider"`
	Primary   LimitWindow `json:"primary"`
	Secondary LimitWindow `json:"secondary"`
}

// LimitWindow is one rolling allowance window. Known is false when the
// provider did not report the window. The struct stays comparable so hosts
// can detect changes with ==.
type LimitWindow struct {
	Known bool `json:"known,omitempty"`
	// UsedPercent is the used share of the window as 0-100. It may exceed
	// 100 when the provider reports overuse.
	UsedPercent float64 `json:"used_percent,omitempty"`
	// WindowMinutes is the window length, 0 if unknown.
	WindowMinutes int64 `json:"window_minutes,omitempty"`
	// ResetsAtUnix is the window reset time in Unix seconds, 0 if unknown.
	ResetsAtUnix int64 `json:"resets_at_unix,omitempty"`
}

// Rolling window lengths, in minutes.
const (
	FiveHourWindowMinutes = 5 * 60
	WeekWindowMinutes     = 7 * 24 * 60
)

// RemainingPercent returns the unused share of the window as 0-100.
func (w LimitWindow) RemainingPercent() float64 {
	return math.Max(0, math.Min(100, 100-w.UsedPercent))
}

// Window returns the reported window whose length is within 5% of minutes.
func (l SubscriptionLimits) Window(minutes int64) (LimitWindow, bool) {
	for _, w := range []LimitWindow{l.Primary, l.Secondary} {
		if w.Known && approximateWindow(w.WindowMinutes, minutes) {
			return w, true
		}
	}
	return LimitWindow{}, false
}

func approximateWindow(got, want int64) bool {
	return float64(got) >= float64(want)*0.95 && float64(got) <= float64(want)*1.05
}

// limitWindow builds a window from parsed values, or an unknown window when
// the values carry no data: a missing or invalid used share, or a zero share
// with neither a length nor a reset time.
func limitWindow(used float64, usedOK bool, minutes, reset int64) LimitWindow {
	if !usedOK || math.IsNaN(used) || math.IsInf(used, 0) || used < 0 {
		return LimitWindow{}
	}
	if minutes < 0 {
		minutes = 0
	}
	if reset < 0 {
		reset = 0
	}
	if used == 0 && minutes == 0 && reset == 0 {
		return LimitWindow{}
	}
	return LimitWindow{Known: true, UsedPercent: used, WindowMinutes: minutes, ResetsAtUnix: reset}
}

func nonEmptyLimits(l *SubscriptionLimits) *SubscriptionLimits {
	if l == nil || (!l.Primary.Known && !l.Secondary.Known) {
		return nil
	}
	return l
}
