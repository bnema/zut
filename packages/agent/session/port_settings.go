package session

import "context"

// SettingsPort changes runtime settings.
type SettingsPort interface {
	ApplySettings(ctx context.Context, patch SettingsPatch) error
}
