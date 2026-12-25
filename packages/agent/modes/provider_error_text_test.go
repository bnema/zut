package modes

import (
	"strings"
	"testing"

	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/agent/session/sessionmocks"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/tui"
	"github.com/stretchr/testify/require"
)

// StopLength also covers a full context window, not only the output limit.
func TestLengthStopMessageCoversBothLimits(t *testing.T) {
	i := newQueuePortInteractive(t, sessionmocks.NewMockPort(t), session.Snapshot{Info: session.Info{Run: session.RunStateIdle}}, InteractiveConfig{Terminal: &alertTestTerminal{}})
	i.handleEvent(core.EvTurnEnd{Stop: provider.StopLength})
	i.mu.Lock()
	defer i.mu.Unlock()
	require.NotEmpty(t, i.statusErr)
	require.NotContains(t, i.statusErr, "output-token")
}

func TestRescueDialogStripsFormatCharacters(t *testing.T) {
	for _, details := range []bool{false, true} {
		d := newRescueDialog()
		d.Open("", nil, "anthropic", "model", "declined \u202eevil \u2066text\x1b[31m", "prompt")
		if details {
			d.HandleKey(tui.Key{Kind: tui.KeyTab})
		}
		out := strings.Join(d.Render(tui.Theme{}, 80, 24), "\n")
		require.Contains(t, out, "declined evil text")
		require.NotContains(t, out, "\u202e")
		require.NotContains(t, out, "\u2066")
	}
}
