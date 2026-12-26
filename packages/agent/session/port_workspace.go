package session

import "context"

// WorkspacePort sets where a session works and whether it is confined.
type WorkspacePort interface {
	ChangeCWD(ctx context.Context, path string) error
	SetJail(ctx context.Context, enabled bool) error
}
