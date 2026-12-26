package session

import "context"

// StatePort reads a session and follows its events.
// Subscribe replays events after afterSeq, or returns ErrSeqTooOld.
// Slow subscribers receive a final detached/slow_consumer AttachEvent and close.
type StatePort interface {
	Info() Info
	Snapshot(ctx context.Context) (Snapshot, error)
	Subscribe(ctx context.Context, afterSeq uint64) (<-chan Event, error)
}
