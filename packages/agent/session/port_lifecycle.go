package session

import "context"

// LifecyclePort is the daemon's side of a session: attachment and end.
type LifecyclePort interface {
	SetAttach(ctx context.Context, state AttachState, reason string)
	Close(ctx context.Context, reason string) error
	Idle() bool
	Done() <-chan struct{}
	// CloseReason returns the first recorded close reason, or empty before close.
	// It is safe to call concurrently and is final after Done closes.
	CloseReason() string
}
