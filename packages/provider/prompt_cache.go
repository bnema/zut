package provider

import "time"

// DefaultPromptCacheLifetime is how long a prompt prefix is assumed to stay
// cached after its last use. Providers with automatic caching rarely document
// an exact lifetime; five minutes is the shortest one in common use.
const DefaultPromptCacheLifetime = 5 * time.Minute

// PromptCacheLifetimer lets a client report how long the prefix of a request
// sent with the given Request.CacheTTL stays cached.
type PromptCacheLifetimer interface {
	PromptCacheLifetime(cacheTTL string) time.Duration
}

// PromptCacheLifetime returns the cache lifetime c reports, or
// DefaultPromptCacheLifetime for clients that do not report one.
func PromptCacheLifetime(c Client, cacheTTL string) time.Duration {
	if l, ok := c.(PromptCacheLifetimer); ok {
		return l.PromptCacheLifetime(cacheTTL)
	}
	return DefaultPromptCacheLifetime
}

// extendedCacheTTL reports whether a request asking for cacheTTL is sent with
// the 1h lifetime.
func (c *anthropicClient) extendedCacheTTL(cacheTTL string) bool {
	return cacheTTL == PromptCacheTTL1h && c.claudeSubscription()
}

// PromptCacheLifetime is one hour only for requests that carry the 1h TTL.
func (c *anthropicClient) PromptCacheLifetime(cacheTTL string) time.Duration {
	if c.extendedCacheTTL(cacheTTL) {
		return time.Hour
	}
	return DefaultPromptCacheLifetime
}

// PromptCacheLifetime delegates to the wrapped client.
func (c *RefreshingClient) PromptCacheLifetime(cacheTTL string) time.Duration {
	c.mu.Lock()
	inner := c.inner
	c.mu.Unlock()
	return PromptCacheLifetime(inner, cacheTTL)
}

// PromptCacheLifetime delegates to the wrapped client.
func (r *renamedClient) PromptCacheLifetime(cacheTTL string) time.Duration {
	return PromptCacheLifetime(r.inner, cacheTTL)
}
