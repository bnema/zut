package modes

import (
	"testing"
	"time"

	"github.com/bnema/zut/packages/provider"
)

func TestWeeklyLimitLabel(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	week := func(util float64, reset int64) *provider.SubscriptionLimits {
		return &provider.SubscriptionLimits{Provider: "anthropic", SevenDay: provider.LimitWindow{Known: true, Utilization: util, ResetsAtUnix: reset}}
	}
	tests := []struct {
		name   string
		limits *provider.SubscriptionLimits
		active string
		want   string
	}{
		{name: "none", active: "anthropic", want: ""},
		{name: "remaining", limits: week(0.31, now.Unix()+60), active: "anthropic", want: "weekly:69%"},
		{name: "unknown reset", limits: week(1, 0), active: "anthropic", want: "weekly:0%"},
		{name: "reset passed", limits: week(0.9, now.Unix()), active: "anthropic", want: "weekly:?"},
		{name: "other provider", limits: week(0.31, 0), active: "openai-codex", want: ""},
		{name: "no weekly window", limits: &provider.SubscriptionLimits{Provider: "anthropic", FiveHour: provider.LimitWindow{Known: true}}, active: "anthropic", want: ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := weeklyLimitLabel(test.limits, test.active, now); got != test.want {
				t.Fatalf("label = %q, want %q", got, test.want)
			}
		})
	}
}
