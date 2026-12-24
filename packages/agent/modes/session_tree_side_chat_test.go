package modes

import (
	"context"
	"testing"

	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/stretchr/testify/require"
)

// A side chat copies no shared block of its parent and still shows as a branch
// of it, after the message it forked at.
func TestSessionTreePlacesSideChatOfParentWithSharedContext(t *testing.T) {
	for name, reply := range map[string]string{"with its own messages": "side question", "without": ""} {
		t.Run(name, func(t *testing.T) {
			root, cwd := t.TempDir(), "/workspace/side-chat"
			text := func(role provider.Role, s string) provider.Message {
				return treeTestMessage(role, provider.TextBlock{Text: s})
			}
			shared := text(provider.RoleDeveloper, "[Parallel work]")
			shared.Meta = map[string]string{"internal_context": "true", "shared_context_key": "k"}
			require.True(t, core.IsSharedContextMessage(shared))
			parent := newTreeTestSession(t, root, cwd, []provider.Message{
				text(provider.RoleUser, "one"), shared, text(provider.RoleAssistant, "two"), shared,
				text(provider.RoleUser, "three"), text(provider.RoleAssistant, "four"),
			})
			side, err := core.BranchSessionChecked(core.WithoutSharedContext(context.Background()), parent, root, cwd, "test", 5, false, nil, nil)
			require.NoError(t, err)
			if reply != "" {
				session, _, err := core.OpenSession(side)
				require.NoError(t, err)
				require.NoError(t, session.AppendMessage(text(provider.RoleUser, reply)))
				require.NoError(t, session.Close())
			}

			d := newSessionTreeDialog()
			require.True(t, d.OpenSessionFamily(root, cwd, parent))
			var parentRows, sideRows, at int
			for _, item := range d.items {
				require.False(t, item.target.IsDetachedBoundary(), "side chat shown as detached")
				switch item.path {
				case parent:
					parentRows++
				case side:
					sideRows, at = sideRows+1, parentRows
				}
			}
			require.Equal(t, 4, parentRows)
			require.Equal(t, 1, sideRows, "the copied prefix is not repeated")
			// After "three", the fifth message of the parent.
			require.Equal(t, 3, at)
		})
	}
}
