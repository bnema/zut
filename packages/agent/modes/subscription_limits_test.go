package modes

import (
	"testing"
	"time"

	"github.com/bnema/zut/packages/provider"
)

func TestWeeklyLimitLabel(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	week := func(used float64, reset int64) *provider.SubscriptionLimits {
		return &provider.SubscriptionLimits{Provider: "anthropic", Secondary: provider.LimitWindow{Known: true, UsedPercent: used, WindowMinutes: provider.WeekWindowMinutes, ResetsAtUnix: reset}}
	}
	fiveHour := provider.LimitWindow{Known: true, UsedPercent: 80, WindowMinutes: provider.FiveHourWindowMinutes}
	tests := []struct {
		name   string
		limits *provider.SubscriptionLimits
		active string
		want   string
	}{
		{name: "none", active: "anthropic", want: ""},
		{name: "remaining", limits: week(31, now.Unix()+60), active: "anthropic", want: "weekly:69%"},
		{name: "unknown reset", limits: week(100, 0), active: "anthropic", want: "weekly:0%"},
		{name: "overuse", limits: week(140, 0), active: "anthropic", want: "weekly:0%"},
		{name: "reset passed", limits: week(90, now.Unix()), active: "anthropic", want: "weekly:?"},
		{name: "other provider", limits: week(31, 0), active: "openai-codex", want: ""},
		{name: "no weekly window", limits: &provider.SubscriptionLimits{Provider: "anthropic", Primary: fiveHour}, active: "anthropic", want: ""},
		{
			name:   "weekly window in the primary slot",
			limits: &provider.SubscriptionLimits{Provider: "openai-codex", Primary: provider.LimitWindow{Known: true, UsedPercent: 25, WindowMinutes: 10080}, Secondary: fiveHour},
			active: "openai-codex", want: "weekly:75%",
		},
		{
			name:   "unknown window length",
			limits: &provider.SubscriptionLimits{Provider: "openai-codex", Primary: provider.LimitWindow{Known: true, UsedPercent: 25}},
			active: "openai-codex", want: "",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := weeklyLimitLabel(test.limits, test.active, now); got != test.want {
				t.Fatalf("label = %q, want %q", got, test.want)
			}
		})
	}
}
