package session

import "context"

// GoalPort controls the autonomous goal.
type GoalPort interface {
	SetGoal(ctx context.Context, command GoalCommand) error
}
