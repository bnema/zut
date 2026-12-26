package session

import "context"

// TitlePort names a session.
type TitlePort interface {
	SetTitle(ctx context.Context, title string) error
}
