package session

import (
	"context"

	"github.com/bnema/zut/packages/agent/subagents"
)

// ResidentPort reads and controls sub-agents.
type ResidentPort interface {
	// ResidentList returns recent-first snapshots and the total resident count.
	ResidentList(ctx context.Context, offset, limit int) ([]subagents.ResidentSnapshot, int, error)
	// ResidentHistory returns bounded finalized transcript content; cursor is opaque.
	ResidentHistory(ctx context.Context, childID, olderCursor string, limit int) (subagents.ResidentHistoryPage, error)
	ResidentAction(ctx context.Context, command ResidentCommand) error
}
