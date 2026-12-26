package session

import "context"

// ModelPort selects the model of a session and how it runs.
type ModelPort interface {
	SetModel(ctx context.Context, providerName, model string) error
	SetReasoning(ctx context.Context, level string) error
	SetFastMode(ctx context.Context, enabled bool) error
}
