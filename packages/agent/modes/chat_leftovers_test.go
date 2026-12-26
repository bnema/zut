package modes

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/mattn/go-runewidth"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/agent/session/sessiontest"
	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/tui"
)

// Dismissing the fork picker makes the session tree reachable again.
func TestSessionTreeEligibleAfterForkPickerDismissal(t *testing.T) {
	for name, key := range map[string]tui.KeyKind{"esc": tui.KeyEsc, "ctrl+c": tui.KeyCtrlC} {
		t.Run(name, func(t *testing.T) {
			i, _, _, _ := newTreePortInteractive(t, t.TempDir(), "/w", twoTurnTranscript())
			i.cfg.CWD = "/w"
			i.runSlash(context.Background(), "/fork")
			require.False(t, i.canArmSessionTreeEscape())
			require.False(t, i.canOpenSessionTree())

			i.handleKey(context.Background(), tui.Key{Kind: key})

			require.False(t, i.forkDialog.Active())
			require.True(t, i.canArmSessionTreeEscape())
			require.True(t, i.canOpenSessionTree())
		})
	}
}

// A resumed transcript keeps its tail limit whatever key is pressed. The
// Finder preview and the timeline still read the older messages.
func TestResumedTranscriptOlderMessages(t *testing.T) {
	var msgs []provider.Message
	for n := range initialResumeTailLimit {
		msgs = append(msgs, jumpTextMsg(provider.RoleUser, fmt.Sprintf("question-%d.", n)), jumpTextMsg(provider.RoleAssistant, "a"))
	}
	i, _, _, path := newTreePortInteractive(t, t.TempDir(), "/w", msgs)
	i.cfg.Terminal = &alertTestTerminal{}
	i.cfg.Theme, i.view.Theme = tui.Dark, tui.Dark
	require.Equal(t, initialResumeTailLimit, i.view.TailLimit)

	for range 20 {
		for _, key := range []tui.KeyKind{tui.KeyPageUp, tui.KeyUp, tui.KeyPageDown, tui.KeyDown} {
			i.handleKey(context.Background(), tui.Key{Kind: key})
			i.redraw()
		}
	}
	require.Equal(t, initialResumeTailLimit, i.view.TailLimit)
	i.mu.Lock()
	chat := stripANSIBytes(strings.Join(i.cachedChatLocked(100), "\n"))
	timeline := i.timelineDataLocked()
	i.mu.Unlock()
	require.NotContains(t, chat, "question-0.")
	require.Len(t, timeline.Messages, len(msgs))

	i.openSearchReader(finderItem{Key: path}, searchReaderTarget{focus: -1})
	r := i.searchReader
	driveFinderLoop(t, i, func() bool {
		i.mu.Lock()
		defer i.mu.Unlock()
		return !r.building
	})
	require.Contains(t, stripANSIBytes(strings.Join(r.rows, "\n")), "question-0.")
}

// A replaced transcript schedules its repaint: hydrating requests the renderer
// invalidation and the path then signals a redraw.
func TestReplacedTranscriptSchedulesRepaint(t *testing.T) {
	requireRepaint := func(t *testing.T, i *Interactive, scheduler *latestFrameScheduler) {
		t.Helper()
		require.Len(t, scheduler.wake, 1, "no frame was requested")
		req, ok := scheduler.next()
		require.True(t, ok)
		require.True(t, req.invalidate)
		require.False(t, req.clear)
		require.Len(t, i.dirty, 1)
		<-i.dirty
	}
	snapshot := session.Snapshot{Info: session.Info{ID: "s"}, Seq: 1, Messages: twoTurnTranscript()}

	port := sessiontest.NewPort(t)
	port.MockStatePort.EXPECT().Snapshot(mock.Anything).Return(snapshot, nil).Once()
	port.MockStatePort.EXPECT().Subscribe(mock.Anything, uint64(1)).Return(make(chan session.Event), nil).Once()
	i := NewInteractive(InteractiveConfig{Port: port})
	scheduler := newLatestFrameScheduler()
	i.renderScheduler.Store(scheduler)
	require.NoError(t, i.attachPort(t.Context()))
	requireRepaint(t, i, scheduler)

	i.applySessionResult(t.Context(), sessionResult{kind: sessionResultResnapshot, gen: i.sessionGen, snap: snapshot})
	requireRepaint(t, i, scheduler)
}

func TestFormatForkRowFitsDisplayWidth(t *testing.T) {
	for name, preview := range map[string]string{
		"ascii":     strings.Repeat("refactor ", 10),
		"accented":  strings.Repeat("é", 60),
		"wide":      strings.Repeat("日本語🎉", 20),
		"shortWide": "日本語のテキスト",
	} {
		t.Run(name, func(t *testing.T) {
			for _, width := range []int{0, 1, 2, 3, 4, 12, 21, 40} {
				row := formatForkRowPlain(forkTarget{TurnNo: 1, Preview: preview}, width)
				require.True(t, utf8.ValidString(row), "width %d: %q", width, row)
				require.LessOrEqual(t, runewidth.StringWidth(row), width, "width %d: %q", width, row)
			}
		})
	}
}

// The backdrop leaves room for the bottom band and its margin row, so an image
// keeps its escape row wherever it starts around the first visible chat row.
func TestFloatingBackdropKeepsImageAtTopEdge(t *testing.T) {
	const escape = "    \x1b_Ga=T,f=100,c=60;AAAA\x1b\\"
	image := []string{escape, "", "", "    image - image/png - 100x100 - 1 KB"}
	bottom := []string{"status", "editor"}
	const visible = 6 // chat rows above the bottom band
	rows := visible + len(bottom) + rendererBottomMarginRows
	frame := func(chat ...string) []string {
		return append(append(chat, bottom...), "")
	}

	for name, tc := range map[string]struct {
		after []string // chat rows below the image
		want  []string
	}{
		// The tail starts on a reserved row and snaps back to the escape.
		"escape one row above the visible area": {[]string{"a", "b", "c"}, frame(append(append([]string(nil), image...), "a", "b")...)},
		"escape on the first visible row":       {[]string{"a", "b"}, frame(append(append([]string(nil), image...), "a", "b")...)},
		"escape one row below the first":        {[]string{"a"}, frame(append(append([]string{"older 3"}, image...), "a")...)},
	} {
		t.Run(name, func(t *testing.T) {
			chat := append([]string{"older 1", "older 2", "older 3"}, image...)
			require.Equal(t, tc.want, floatingBackdrop(append(chat, tc.after...), bottom, rows))
		})
	}

	// No room for the chat at all.
	require.Equal(t, []string{"status", "editor", ""}, floatingBackdrop(image, bottom, len(bottom)+rendererBottomMarginRows))
	require.Equal(t, []string{"editor", ""}, floatingBackdrop(image, bottom, 2))
}
