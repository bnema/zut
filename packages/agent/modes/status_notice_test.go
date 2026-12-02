package modes

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/bnema/zut/packages/tui"
	"github.com/stretchr/testify/require"
)

func newNoticeInteractive(now *time.Time) (*Interactive, *alertTestTerminal) {
	term := &alertTestTerminal{}
	i := NewInteractive(InteractiveConfig{Terminal: term, Model: "claude-test", Provider: "anthropic", CWD: "/tmp/project"})
	i.clock = func() time.Time { return *now }
	i.rend = tui.NewRenderer(term)
	i.rend.Resize(term.Size())
	return i, term
}

func TestErrorFadesThenWaitsForNextKey(t *testing.T) {
	now := time.Unix(1_000, 0)
	i, _ := newNoticeInteractive(&now)
	i.mu.Lock()
	i.statusErr = "model refresh: offline"
	i.observeStatusLocked(now)
	require.False(t, i.statusErrorFadedLocked(now), "fresh error must be solid")
	require.False(t, i.dismissFadedErrorLocked(now), "a solid error must survive a key")
	later := now.Add(statusErrorSolid)
	require.True(t, i.statusErrorFadedLocked(later))
	require.Equal(t, "model refresh: offline", i.statusErr, "a faded error stays until the user acts")
	i.mu.Unlock()

	now = later.Add(time.Hour)
	i.handleKey(context.Background(), tui.Key{Kind: tui.KeyRune, Rune: 'x'})
	i.mu.Lock()
	defer i.mu.Unlock()
	require.Empty(t, i.statusErr, "the next key must dismiss a faded error")
}

func TestNewErrorRestartsSolidPhase(t *testing.T) {
	now := time.Unix(1_000, 0)
	i, _ := newNoticeInteractive(&now)
	i.mu.Lock()
	defer i.mu.Unlock()
	i.statusErr = "first"
	i.observeStatusLocked(now)
	later := now.Add(statusErrorSolid)
	i.statusErr = "second"
	i.observeStatusLocked(later)
	require.False(t, i.statusErrorFadedLocked(later), "a newer error must start solid")
	require.False(t, i.dismissFadedErrorLocked(later))
	require.Equal(t, "second", i.statusErr)
}

func TestLongErrorKeepsFullTextInChat(t *testing.T) {
	now := time.Unix(1_000, 0)
	i, _ := newNoticeInteractive(&now)
	tail := "request id req_0123456789 closing detail"
	long := strings.Repeat("provider returned 400 invalid_request_error ", 12) + tail
	i.mu.Lock()
	defer i.mu.Unlock()
	i.statusErr = long
	chat := strings.Join(i.buildChatLocked(80), " ")
	require.Contains(t, strings.Join(strings.Fields(stripANSIBytes(chat)), " "), tail, "a capped notice keeps its full text in the chat")

	i.statusErr = "short failure"
	require.NotContains(t, strings.Join(i.buildChatLocked(80), "\n"), "short failure", "short errors stay in the notice slot only")
}

func TestDismissedLongErrorStaysReadable(t *testing.T) {
	now := time.Unix(1_000, 0)
	i, _ := newNoticeInteractive(&now)
	tail := "request id req_0123456789 closing detail"
	i.mu.Lock()
	i.statusErr = strings.Repeat("provider returned 400 invalid_request_error ", 12) + tail
	i.observeStatusLocked(now)
	i.mu.Unlock()

	now = now.Add(statusErrorSolid)
	i.handleKey(context.Background(), tui.Key{Kind: tui.KeyRune, Rune: 'x'})
	i.mu.Lock()
	defer i.mu.Unlock()
	require.Empty(t, i.statusErr, "the key dismissed the faded notice")
	chat := strings.Join(strings.Fields(stripANSIBytes(strings.Join(i.buildChatLocked(80), " "))), " ")
	require.Contains(t, chat, tail, "the full long error stays in the chat after dismissal")
}

func TestNoticesRenderAboveInputNotInChat(t *testing.T) {
	now := time.Unix(1_000, 0)
	i, term := newNoticeInteractive(&now)
	i.mu.Lock()
	i.statusOK = "saved settings"
	i.statusErr = "theme reload: bad json"
	i.busy = true
	i.lastCtxInput = 9_000
	chat := strings.Join(i.buildChatLocked(80), "\n")
	i.mu.Unlock()
	require.NotContains(t, chat, "saved settings", "OK notices left the chat")
	require.NotContains(t, chat, "theme reload", "errors left the chat")

	i.redraw()
	screen := strings.Split(portScreen(term.String()), "\n")
	row := func(substr string) int {
		for n, line := range screen {
			if strings.Contains(line, substr) {
				return n
			}
		}
		t.Fatalf("screen lacks %q:\n%s", substr, strings.Join(screen, "\n"))
		return -1
	}
	activity, ok, errRow := row("Preparing request"), row("✓ saved settings"), row("✖ theme reload: bad json")
	session, location := row("anthropic/claude-test"), row("/tmp/project")
	require.Contains(t, screen[activity], "ctx 9.0k", "meters share the activity row")
	require.Less(t, activity, ok, "activity leads the slot above the input")
	require.Less(t, ok, errRow, "the error sits closest to the input")
	require.Less(t, errRow, session, "notices render above the input, session info below")
	require.Less(t, session, location)
}
