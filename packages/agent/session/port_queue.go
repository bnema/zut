package session

import "context"

// QueuePort edits the inputs waiting for a turn.
type QueuePort interface {
	CancelQueued(ctx context.Context, id string) error
	SlideBackQueued(ctx context.Context) (Input, error)
	ClearQueuedUser(ctx context.Context) error
}
