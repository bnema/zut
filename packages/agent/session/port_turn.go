package session

import "context"

// TurnPort drives the turns of a session.
type TurnPort interface {
	Submit(ctx context.Context, in Input) error
	Abort(ctx context.Context) error
	Compact(ctx context.Context) error
	// PredictNextPrompt returns the user's likely next message, or "" when
	// the session is not idle or the model has no confident guess. It is a
	// side request: no events, persistence, or usage accounting.
	PredictNextPrompt(ctx context.Context) (string, error)
}
