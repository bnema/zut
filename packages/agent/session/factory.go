package session

import "context"

// Factory constructs daemon session handles.
type Factory interface {
	Create(context.Context, CreateSpec) (Handle, error)
}
