package session

import "context"

// CredentialPort makes a session use the credentials now stored.
type CredentialPort interface {
	ReloadCredentials(ctx context.Context) error
}
