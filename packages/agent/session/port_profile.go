package session

import "context"

// ProfilePort manages the model profile slots.
type ProfilePort interface {
	ApplyProfile(ctx context.Context, n int) error
	// AssignProfile stores p in slot (1-9); activate, or an active slot,
	// also switches the session to it.
	AssignProfile(ctx context.Context, slot int, p QuickModelShortcut, activate bool) error
	// ClearProfile empties slot; an active slot detaches without a model change.
	ClearProfile(ctx context.Context, slot int) error
}
