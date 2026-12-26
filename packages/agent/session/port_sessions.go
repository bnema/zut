package session

import "context"

// SessionsPort shows the open sessions around this one.
type SessionsPort interface {
	SessionsQuery(ctx context.Context) (Tree, error)
}
