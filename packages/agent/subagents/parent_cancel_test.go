package subagents

import (
	"context"
	"errors"
	"testing"
)

// Stopping while Prepare lists the stores is not an unverified parent.
func TestParentResolverCancelledPrepare(t *testing.T) {
	f := newParentFixture(t)
	f.session(f.home, "parent", "", f.old)
	resolver := NewParentResolver(f.home, f.cutoff)
	ctx, cancel := context.WithCancel(t.Context())
	p := ResidentPruner{}
	resolver.Bind(ctx, &p)
	cancel()
	if err := p.Prepare("parent"); !errors.Is(err, context.Canceled) || errors.Is(err, ErrPruneParentUnresolved) {
		t.Fatalf("Prepare error = %v", err)
	}
	if resolver.Unresolved != 0 {
		t.Fatalf("counted %d unresolved", resolver.Unresolved)
	}
}
