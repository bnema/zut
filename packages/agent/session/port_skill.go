package session

import "context"

// SkillPort lists and pins skills.
type SkillPort interface {
	ToggleSkillPin(ctx context.Context, name string, global bool) error
	// SkillList returns the user-visible skills and the cwd's pin
	// preferences. It is read-only and allowed while a turn runs.
	SkillList(ctx context.Context) (SkillList, error)
}
