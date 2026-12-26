package modes

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/agent/session/sessiontest"
	"github.com/bnema/zut/packages/tui"
)

// /jump is gone: it is not suggested and reaches the session like any other
// unknown command.
func TestJumpCommandIsUnknown(t *testing.T) {
	require.False(t, isKnownSlashCommand("/jump"))
	require.Empty(t, newSlashSuggester().matches("/jump"))

	port := sessiontest.NewPort(t)
	port.MockExtensionPort.EXPECT().InvokeExtensionCommand(mock.Anything, "jump", "").
		Return(errors.New("zut daemon: unknown extension command: jump")).Once()
	i := newQueuePortInteractive(t, port, session.Snapshot{Info: session.Info{Run: session.RunStateIdle}}, InteractiveConfig{})

	i.runSlash(context.Background(), "/jump")

	waitStatusErr(t, i, "unknown command /jump \u2014 type /help to see the list")
}

// The main chat leaves scrolling to the terminal, so PgUp/PgDn change neither
// the draft nor the prompt history position.
func TestMainChatPageKeysLeaveEditorAndHistory(t *testing.T) {
	i := NewInteractive(InteractiveConfig{Theme: tui.Dark, Terminal: &alertTestTerminal{}})
	i.ed.SetValue("recalled prompt")
	i.inputHistoryIndex = 0

	for _, kind := range []tui.KeyKind{tui.KeyPageUp, tui.KeyPageDown} {
		require.False(t, i.handleKey(context.Background(), tui.Key{Kind: kind}))
		require.Equal(t, "recalled prompt", i.ed.Value())
		require.Equal(t, 0, i.inputHistoryIndex)
	}
}

// The backdrop behind a floating pane shows the chat tail.
func TestVisibleChatTail(t *testing.T) {
	require.Equal(t, []string{"a"}, visibleChatTail([]string{"a"}, 2))
	require.Equal(t, []string{"b", "c"}, visibleChatTail([]string{"a", "b", "c"}, 2))
}
