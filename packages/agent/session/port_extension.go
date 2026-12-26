package session

import (
	"context"

	"github.com/bnema/zut/packages/agent/extproto"
)

// ExtensionPort reaches the extensions of a session.
// ExtensionPanelInput uses the existing PanelKeyFromHost wire key.
type ExtensionPort interface {
	ReloadExtensions(ctx context.Context) error
	InvokeExtensionCommand(ctx context.Context, name, args string) error
	ExtensionPanelInput(ctx context.Context, ext, panelID string, key extproto.PanelKeyFromHost) error
}
