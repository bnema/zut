package session

import "context"

// ShellPort runs user shell commands.
type ShellPort interface {
	RunShell(ctx context.Context, command string) (ShellResult, error)
}
