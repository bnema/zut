package session

import (
	"testing"

	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/stretchr/testify/require"
)

func TestExternalUsageKeepsContextUsed(t *testing.T) {
	c, ctx := newTestController(t)
	var contextUsed int
	var usage provider.Usage
	require.NoError(t, c.call(ctx, func() {
		c.applyAgentEvent(core.EvUsage{Usage: provider.Usage{InputTokens: 300, CacheReadTokens: 200}})
		c.applyAgentEvent(core.EvUsage{Usage: provider.Usage{InputTokens: 40, CostUSD: 0.25}, External: true})
		contextUsed = c.turn.projection.ContextUsed
		usage = c.turn.projection.Usage
	}))
	require.Equal(t, 500, contextUsed)
	require.Equal(t, 340, usage.InputTokens)
	require.Equal(t, 0.25, usage.CostUSD)
}

func TestUsageLimitsFollowTheLiveAgent(t *testing.T) {
	c, ctx := newTestController(t)
	limits := provider.SubscriptionLimits{Provider: "anthropic", Secondary: provider.LimitWindow{Known: true, UsedPercent: 40, WindowMinutes: provider.WeekWindowMinutes}}
	var first, kept, replaced *provider.SubscriptionLimits
	var published bool
	require.NoError(t, c.call(ctx, func() {
		before := c.turn.projection
		c.applyAgentEvent(core.EvUsage{Limits: &limits})
		published = projectionChanged(before, c.turn.projection)
		c.updateInfo()
		first = c.Info().Limits
		// A later response without headers keeps the last snapshot.
		c.applyAgentEvent(core.EvUsage{Usage: provider.Usage{InputTokens: 1}})
		c.updateInfo()
		kept = c.Info().Limits
		// A model swap, credential reload, or rescue replaces the agent and
		// may change the account.
		c.replaceAgent(core.NewAgent(nil, "m", "", core.Registry{}))
		c.updateInfo()
		replaced = c.Info().Limits
	}))
	require.True(t, published, "a limits-only change must publish Info")
	require.Equal(t, &limits, first)
	require.Equal(t, &limits, kept)
	require.Nil(t, replaced)
}

func TestGoalCountsExternalUsageOnce(t *testing.T) {
	var s goalState
	s.run = &goalRun{}
	s.observe(core.EvUsage{Usage: provider.Usage{InputTokens: 10, OutputTokens: 5}})
	s.observe(core.EvUsage{Usage: provider.Usage{InputTokens: 40, OutputTokens: 2}, External: true})
	require.Equal(t, uint64(57), s.run.tokens)
}
