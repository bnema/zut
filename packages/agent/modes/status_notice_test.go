package modes

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bnema/zut/packages/tui"
	"github.com/mattn/go-runewidth"
	"github.com/stretchr/testify/require"
)

// newNoticeInteractive builds a redraw-ready session on a cols×rows screen.
// HOME points at an empty directory so cwd rendering does not depend on the
// developer's home.
func newNoticeInteractive(t *testing.T, cols, rows int, configure func(*InteractiveConfig)) (*Interactive, *alertTestTerminal) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	term := &alertTestTerminal{cols: cols, rows: rows}
	cfg := InteractiveConfig{Terminal: term, Theme: tui.Dark, Model: "claude-test", Provider: "anthropic", CWD: "/work/project"}
	if configure != nil {
		configure(&cfg)
	}
	i := NewInteractive(cfg)
	i.rend = tui.NewRenderer(term)
	i.rend.Resize(cols, rows)
	return i, term
}

func screenRows(t *testing.T, term *alertTestTerminal) (rows []string, cursorRow, cursorCol int) {
	t.Helper()
	cols, height := term.Size()
	screen, cursorRow, cursorCol := portScreenCursor(term.String(), height, cols)
	return strings.Split(strings.TrimSuffix(screen, "\n"), "\n"), cursorRow, cursorCol
}

func rowOf(t *testing.T, rows []string, substr string) int {
	t.Helper()
	for n, line := range rows {
		if strings.Contains(line, substr) {
			return n
		}
	}
	t.Fatalf("screen lacks %q:\n%s", substr, strings.Join(rows, "\n"))
	return -1
}

func noticeColor(t *testing.T, term *alertTestTerminal, text string) string {
	t.Helper()
	switch out := term.String(); {
	case strings.LastIndex(out, tui.Dark.FGColor(tui.Dark.Muted, "  ✖ "+text)) > strings.LastIndex(out, tui.Dark.FGColor(tui.Dark.Error, "  ✖ "+text)):
		return "muted"
	case strings.Contains(out, tui.Dark.FGColor(tui.Dark.Error, "  ✖ "+text)):
		return "error"
	}
	t.Fatalf("notice %q never painted", text)
	return ""
}

// TestErrorNoticeLifecycle drives the real clock in a bubble: an error stays
// solid for statusErrorSolid after its first paint, the scheduled repaint
// mutes it, a mouse event keeps it, and the next key dismisses it before
// dispatch so the key still reaches the editor.
func TestErrorNoticeLifecycle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		i, term := newNoticeInteractive(t, 80, 24, nil)
		i.mu.Lock()
		i.statusErr = "model refresh: offline"
		i.mu.Unlock()
		i.redraw()
		require.Equal(t, "error", noticeColor(t, term, "model refresh: offline"))

		time.Sleep(statusErrorSolid - time.Millisecond)
		i.handleKey(context.Background(), tui.Key{Kind: tui.KeyRune, Rune: 'a'})
		i.mu.Lock()
		require.Equal(t, "model refresh: offline", i.statusErr, "a solid error survives a key")
		i.mu.Unlock()

		time.Sleep(time.Millisecond)
		synctest.Wait()
		select {
		case <-i.dirty:
		default:
			t.Fatal("the end of the solid phase must schedule a repaint")
		}
		i.redraw()
		require.Equal(t, "muted", noticeColor(t, term, "model refresh: offline"))

		i.handleKey(context.Background(), tui.Key{Kind: tui.KeyMouseWheelUp})
		i.mu.Lock()
		require.Equal(t, "model refresh: offline", i.statusErr, "mouse events do not dismiss")
		i.mu.Unlock()

		i.handleKey(context.Background(), tui.Key{Kind: tui.KeyRune, Rune: 'b'})
		i.mu.Lock()
		defer i.mu.Unlock()
		require.Empty(t, i.statusErr, "the next key dismisses a faded error")
		require.Equal(t, "ab", i.ed.Value(), "dismissal does not swallow keys")
	})
}

// TestErrorRaisedByDismissingKeyStartsSolid checks the dismissal order: the
// key that clears a faded error may raise a new one, which must stay.
func TestErrorRaisedByDismissingKeyStartsSolid(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		i, term := newNoticeInteractive(t, 80, 24, nil)
		i.mu.Lock()
		i.statusErr = "first failure"
		i.portInfo.SessionsDisabled = true
		i.mu.Unlock()
		i.redraw()
		time.Sleep(statusErrorSolid)

		i.handleKey(context.Background(), tui.Key{Kind: tui.KeyCtrlF})
		i.mu.Lock()
		require.Equal(t, "sessions are disabled by --no-session", i.statusErr)
		i.mu.Unlock()
		synctest.Wait() // let background invalidations settle before painting
		i.redraw()
		require.Equal(t, "error", noticeColor(t, term, "sessions are disabled by --no-session"))
	})
}

// TestCoveredErrorWaitsForPaint keeps an error's clock stopped while a
// floating pane hides the notice slot.
func TestCoveredErrorWaitsForPaint(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		i, term := newNoticeInteractive(t, 80, 24, nil)
		i.mu.Lock()
		i.statusErr = "settings: read-only config"
		i.mu.Unlock()
		i.openSettingsDialog()
		i.redraw()
		time.Sleep(time.Hour)
		i.mu.Lock()
		require.False(t, i.statusErrorFadedLocked(i.noticeNow()), "an unseen error does not fade")
		require.False(t, i.dismissFadedErrorLocked(i.noticeNow()))
		i.mu.Unlock()

		i.settingsDialog.Close()
		i.redraw()
		require.Equal(t, "error", noticeColor(t, term, "settings: read-only config"))
		time.Sleep(statusErrorSolid)
		i.mu.Lock()
		defer i.mu.Unlock()
		require.True(t, i.statusErrorFadedLocked(i.noticeNow()))
	})
}

// TestLongErrorStaysReadableInChat checks that a capped notice keeps the
// complete text, exactly once, in the chat while current and after dismissal,
// reflowed to the current width.
func TestLongErrorStaysReadableInChat(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		i, _ := newNoticeInteractive(t, 80, 24, nil)
		long := "BEGIN " + strings.Repeat("provider returned 400 invalid_request_error ", 12) + "END"
		flat := func(rows []string) string {
			return strings.Join(strings.Fields(stripANSIBytes(strings.Join(rows, " "))), " ")
		}
		want := "✖ " + strings.Join(strings.Fields(long), " ")
		i.mu.Lock()
		i.statusErr = long
		i.mu.Unlock()
		i.redraw()
		i.mu.Lock()
		require.Equal(t, 1, strings.Count(flat(i.buildChatLocked(80)), want), "the full error is in the chat while current")
		i.mu.Unlock()

		time.Sleep(statusErrorSolid)
		i.handleKey(context.Background(), tui.Key{Kind: tui.KeyRune, Rune: 'x'})
		i.mu.Lock()
		defer i.mu.Unlock()
		require.Empty(t, i.statusErr)
		for _, cols := range []int{80, 30} {
			chat := i.buildChatLocked(cols)
			require.Equal(t, 1, strings.Count(flat(chat), want), "the full error stays after dismissal at %d cols", cols)
			for _, row := range chat {
				if plain := stripANSIBytes(row); strings.Contains(plain, "invalid_request_error") {
					require.LessOrEqual(t, runewidth.StringWidth(plain), cols, "retained rows reflow at %d cols: %q", cols, plain)
				}
			}
		}

		i.statusErr = "short failure"
		require.NotContains(t, strings.Join(i.buildChatLocked(80), "\n"), "short failure", "short errors stay in the notice slot only")
	})
}

// TestStatusFrameOrder renders real frames for every input style and checks
// the slot order and the caret position.
func TestStatusFrameOrder(t *testing.T) {
	for _, style := range []string{tui.InputStylePlain, tui.InputStyleLines, tui.InputStyleBlock} {
		t.Run(style, func(t *testing.T) {
			i, term := newNoticeInteractive(t, 80, 24, func(cfg *InteractiveConfig) { cfg.TUIInputStyle = style })
			i.mu.Lock()
			i.statusOK = "saved settings"
			i.statusErr = "theme reload: bad json"
			i.busy = true
			i.lastCtxInput = 9_000
			i.ed.SetValue("draftsentinel")
			chat := strings.Join(i.buildChatLocked(80), "\n")
			i.mu.Unlock()
			require.NotContains(t, chat, "saved settings", "OK notices are not in the chat")
			require.NotContains(t, chat, "theme reload", "errors are not in the chat")

			i.redraw()
			rows, cursorRow, cursorCol := screenRows(t, term)
			activity, ok, errRow := rowOf(t, rows, "Preparing request"), rowOf(t, rows, "✓ saved settings"), rowOf(t, rows, "✖ theme reload: bad json")
			editor, session, location := rowOf(t, rows, "draftsentinel"), rowOf(t, rows, "anthropic/claude-test"), rowOf(t, rows, "/work/project")
			require.Contains(t, rows[activity], "ctx 9.0k", "meters share the activity row")
			for _, pair := range [][2]int{{activity, ok}, {ok, errRow}, {errRow, editor}, {editor, session}, {session, location}} {
				require.Less(t, pair[0], pair[1], "slot order:\n%s", strings.Join(rows, "\n"))
			}
			require.Equal(t, editor, cursorRow, "the caret sits on the input row")
			before, _, _ := strings.Cut(rows[editor], "draftsentinel")
			require.Equal(t, runewidth.StringWidth(before+"draftsentinel"), cursorCol, "row %q", rows[editor])
		})
	}
}

// TestShortTerminalKeepsInputVisible drops below-input rows first when the
// band does not fit.
func TestShortTerminalKeepsInputVisible(t *testing.T) {
	i, term := newNoticeInteractive(t, 40, 8, func(cfg *InteractiveConfig) { cfg.TUIInputStyle = tui.InputStyleBlock })
	i.mu.Lock()
	i.busy = true
	i.statusErr = "model refresh: offline"
	i.ed.SetValue("draftsentinel")
	i.mu.Unlock()
	i.redraw()
	rows, cursorRow, _ := screenRows(t, term)
	require.Equal(t, rowOf(t, rows, "draftsentinel"), cursorRow, "the caret stays on the visible input:\n%s", strings.Join(rows, "\n"))
}

// TestReplacedLongErrorStaysInChat keeps a capped error's full text when a
// newer status replaces it before it fades, and drops it on a session switch.
func TestReplacedLongErrorStaysInChat(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		i, _ := newNoticeInteractive(t, 80, 24, nil)
		long := "BEGIN " + strings.Repeat("provider returned 400 invalid_request_error ", 12) + "END"
		i.mu.Lock()
		i.statusErr = long
		i.mu.Unlock()
		i.redraw()

		i.mu.Lock()
		i.statusErr = "short failure"
		i.mu.Unlock()
		i.redraw()
		i.mu.Lock()
		require.Contains(t, stripANSIBytes(strings.Join(i.buildChatLocked(80), "\n")), "END", "a replaced capped error stays in the chat")
		i.mu.Unlock()

		require.NoError(t, i.SwitchSession(context.Background(), "next", targetPort(t, "next")))
		i.mu.Lock()
		defer i.mu.Unlock()
		require.Empty(t, i.retainedErrors)
		require.Empty(t, i.statusErrMsg)
		require.False(t, i.statusErrOverflow)
	})
}

// TestOffscreenNoticeDoesNotStartClock keeps the error clock stopped while a
// tall draft pushes the notice above the viewport.
func TestOffscreenNoticeDoesNotStartClock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		i, _ := newNoticeInteractive(t, 40, 6, func(cfg *InteractiveConfig) { cfg.TUIInputStyle = tui.InputStyleBlock })
		i.mu.Lock()
		i.statusErr = "model refresh: offline"
		i.ed.SetValue("one\ntwo\nthree")
		i.mu.Unlock()
		i.redraw()
		time.Sleep(time.Hour)
		i.mu.Lock()
		defer i.mu.Unlock()
		require.False(t, i.statusErrorFadedLocked(i.noticeNow()), "an off-screen error does not fade")
	})
}

// TestVisibleNoticeOnFullBandStartsClock starts the clock when the notice is
// on screen even though the band uses every row.
func TestVisibleNoticeOnFullBandStartsClock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		i, term := newNoticeInteractive(t, 40, 5, nil)
		i.mu.Lock()
		i.statusErr = "model refresh: offline"
		i.mu.Unlock()
		i.redraw()
		rows, _, _ := screenRows(t, term)
		rowOf(t, rows, "model refresh: offline")
		time.Sleep(statusErrorSolid)
		i.mu.Lock()
		defer i.mu.Unlock()
		require.True(t, i.statusErrorFadedLocked(i.noticeNow()), "a visible error starts its clock")
	})
}
