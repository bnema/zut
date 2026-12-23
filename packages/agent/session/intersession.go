package session

import (
	"context"
	"errors"
)

// SessionsQuery is reserved for the intersession cluster implementation.
func (c *Controller) SessionsQuery(ctx context.Context) (Tree, error) {
	return Tree{}, errors.New("unimplemented")
}
