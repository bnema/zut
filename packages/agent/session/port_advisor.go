package session

import "context"

// AdvisorPort configures the advisor.
type AdvisorPort interface {
	// SetAdvisor changes the persisted advisor configuration and refreshes
	// the session tools so the advisor tool follows the enabled state.
	SetAdvisor(ctx context.Context, change AdvisorChange) (AdvisorStatus, error)
}
