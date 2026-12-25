package tui

import (
	"bytes"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const resizeImage = "\x1b_Ga=T;payload\x1b\\"

// resizeChat is an image far above the screen followed by numbered rows.
func resizeChat(rows int) []string {
	chat := []string{"top", resizeImage, "", "", "caption"}
	for n := range rows {
		chat = append(chat, fmt.Sprintf("row %02d", n))
	}
	return chat
}

// rowsWritten returns the numbered rows in out, in order.
func rowsWritten(out string) []string {
	return regexp.MustCompile(`row \d\d`).FindAllString(out, -1)
}

// historyTerm models a terminal with scrollback for the sequences DrawLog and
// DrawFloating write. A shorter screen drops the rows under the cursor, then
// pushes rows into scrollback. A taller one takes rows back when pulls is set.
type historyTerm struct {
	history, screen []string
	row             int
	pulls           bool
}

var termSequence = regexp.MustCompile("\x1b_G[^\x1b]*\x1b\\\\|\x1b\\[([0-9;?]*)([A-Za-z])|\r|\n|[^\x1b\r\n]+")

func (h *historyTerm) Write(p []byte) (int, error) {
	for _, m := range termSequence.FindAllStringSubmatch(string(p), -1) {
		n := 1
		_, _ = fmt.Sscanf(m[1], "%d", &n)
		switch {
		case m[0] == "\n" && h.row == len(h.screen)-1:
			h.history = append(h.history, h.screen[0])
			h.screen = append(h.screen[1:], "")
		case m[0] == "\n":
			h.row++
		case m[2] == "A":
			h.row = max(0, h.row-n)
		case m[2] == "B":
			h.row = min(len(h.screen)-1, h.row+n)
		case m[2] == "H":
			h.row = min(len(h.screen), n) - 1
		case m[2] == "K":
			h.screen[h.row] = ""
		case m[0] == SeqClearToEnd:
			clear(h.screen[h.row:])
		case m[0] == SeqClearScreenNoHome:
			// The worst case: the erased screen goes to scrollback.
			h.history = append(h.history, h.screen...)
			h.screen = make([]string, len(h.screen))
		case m[0] == SeqClearScrollback:
			h.history = nil
		case m[0][0] >= ' ':
			h.screen[h.row] += m[0]
		}
	}
	return len(p), nil
}

func (h *historyTerm) resize(rows int) {
	for len(h.screen) > rows {
		if h.row < len(h.screen)-1 {
			h.screen = h.screen[:len(h.screen)-1]
			continue
		}
		h.history = append(h.history, h.screen[0])
		h.screen = slices.Clone(h.screen[1:])
		h.row--
	}
	for len(h.screen) < rows {
		if h.pulls && len(h.history) > 0 {
			last := len(h.history) - 1
			h.screen = append([]string{h.history[last]}, h.screen...)
			h.history = h.history[:last]
			h.row++
			continue
		}
		h.screen = append(h.screen, "")
	}
}

func (h *historyTerm) text() string {
	return strings.Join(h.history, "\n") + "\n" + strings.Join(h.screen, "\n")
}

// requireRows checks that rows 0 to last all appear, first in order.
func requireRows(t *testing.T, h *historyTerm, last int) {
	t.Helper()
	next := 0
	for _, row := range rowsWritten(h.text()) {
		if row == fmt.Sprintf("row %02d", next) {
			next++
		}
	}
	require.Equal(t, last+1, next, "row %02d is lost:\n%s", next, h.text())
}

// TestDrawLogHeightChangeKeepsOffscreenImages covers a terminal that changed
// only its height, up to twice before the renderer hears of it. No image is
// sent, a few rows may be repeated and none is lost.
func TestDrawLogHeightChangeKeepsOffscreenImages(t *testing.T) {
	t.Setenv("TERM_PROGRAM", "")
	bottom := []string{"input", "status", "status"}
	for _, pulls := range []bool{false, true} {
		for first := 1; first <= 16; first++ {
			for second := 1; second <= 16; second++ {
				var buf bytes.Buffer
				term := &historyTerm{screen: make([]string, 10), pulls: pulls}
				r := NewRenderer(io.MultiWriter(term, &buf))
				r.Resize(50, 10)
				chat := resizeChat(30)
				r.DrawLog(chat, bottom, 0, 0)
				buf.Reset()

				term.resize(first)
				term.resize(second)
				r.Resized(50, second)
				r.DrawLog(chat, bottom, 0, 0)

				name := fmt.Sprintf("10 to %d to %d rows, pulls %v", first, second, pulls)
				for _, seq := range []string{resizeImage, SeqClearScrollback, SeqDeleteKittyImages} {
					require.NotContains(t, buf.String(), seq, name)
				}
				requireRows(t, term, 29)
				require.LessOrEqual(t, len(rowsWritten(term.text())), 30+16+len(bottom), name)

				buf.Reset()
				r.DrawLog(append(chat, "row 30"), bottom, 0, 0)
				require.LessOrEqual(t, len(rowsWritten(buf.String())), 1, "%s: the next frame is an ordinary diff", name)
				// A smaller screen shows no chat row to scroll up.
				if second > len(bottom)+1 {
					requireRows(t, term, 30)
					require.Equal(t, "input", term.screen[term.row], name)
				}
			}
		}
	}
}

// TestDrawLogResizeReplays covers the resizes that still paint the transcript
// again: they leave scrollback without stale or repeated rows.
func TestDrawLogResizeReplays(t *testing.T) {
	for _, tc := range []struct {
		name, program string
		chat          []string
		cols, rows    int
	}{
		{name: "new width", chat: resizeChat(30), cols: 60, rows: 10},
		{name: "new height without images", chat: resizeChat(30)[5:], cols: 50, rows: 6},
		{name: "new height in VS Code", program: "vscode", chat: resizeChat(30), cols: 50, rows: 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TERM_PROGRAM", tc.program)
			var buf bytes.Buffer
			r := NewRenderer(&buf)
			r.Resize(50, 10)
			r.DrawLog(tc.chat, []string{"input"}, 0, 0)
			buf.Reset()

			r.Resize(tc.cols, tc.rows)
			r.DrawLog(tc.chat, []string{"input"}, 0, 0)
			got := buf.String()

			require.Contains(t, got, SeqClearScrollback)
			require.Len(t, rowsWritten(got), 30)
			require.Equal(t, slices.Contains(tc.chat, resizeImage), strings.Contains(got, resizeImage))
		})
	}
}

// TestDrawLogAfterFloatingPane covers a closed dialog: the pane is gone, and so
// is every copy of it, no row is lost and off-screen images are only sent when
// the rows in scrollback are out of date.
func TestDrawLogAfterFloatingPane(t *testing.T) {
	pane := FloatingPaneFrame{Background: []string{resizeImage}, Lines: []string{"dialog"}, Rect: FloatingPaneRect{X: 2, Y: 1, Width: 10, Height: 1}}
	for _, tc := range []struct {
		name, program string
		behind        func(r *Renderer, term *historyTerm)
		before, after int
		noImage       bool // in the transcript
		replays       bool
	}{
		{name: "unchanged", before: 30, after: 30},
		{name: "without images", before: 30, after: 30, noImage: true},
		{name: "grown", before: 30, after: 45},
		{name: "replaced", behind: func(r *Renderer, _ *historyTerm) { r.Invalidate() }, before: 90, after: 30, replays: true},
		{name: "new height", behind: func(r *Renderer, term *historyTerm) { term.resize(6); r.Resize(50, 6) }, before: 30, after: 30, replays: true},
		{name: "height changed and back", behind: func(r *Renderer, term *historyTerm) { term.resize(5); term.resize(10); r.Resized(50, 10) }, before: 30, after: 30, replays: true},
		{name: "VS Code", program: "vscode", before: 30, after: 30, replays: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TERM_PROGRAM", tc.program)
			var buf bytes.Buffer
			term := &historyTerm{screen: make([]string, 10), pulls: true}
			r := NewRenderer(io.MultiWriter(term, &buf))
			r.Resize(50, 10)
			chat := func(rows int) []string {
				if tc.noImage {
					return resizeChat(rows)[5:]
				}
				return resizeChat(rows)
			}
			r.DrawLog(chat(tc.before), []string{"input"}, 0, 0)
			for range 3 {
				r.DrawFloating(pane, -1, 0)
			}
			if tc.behind != nil {
				tc.behind(r, term)
				r.DrawFloating(pane, -1, 0)
			}
			require.Contains(t, term.text(), "dialog")
			buf.Reset()

			r.DrawLog(chat(tc.after), []string{"input"}, 0, 0)

			require.Equal(t, tc.replays, strings.Contains(buf.String(), resizeImage))
			require.NotContains(t, term.text(), "dialog")
			requireRows(t, term, tc.after-1)
			require.Len(t, rowsWritten(term.text()), tc.after, "no row is repeated")
		})
	}
}

// TestDrawLogAfterFloatingPaneDeletesBackdropImage covers an image that was on
// screen behind a dialog and is no longer in the transcript.
func TestDrawLogAfterFloatingPaneDeletesBackdropImage(t *testing.T) {
	t.Setenv("TERM_PROGRAM", "")
	var buf bytes.Buffer
	r := NewRenderer(&buf)
	r.Resize(50, 10)
	r.DrawLog(resizeChat(30), []string{"input"}, 0, 0)
	r.DrawFloating(FloatingPaneFrame{Background: []string{resizeImage}, Lines: []string{"dialog"}, Rect: FloatingPaneRect{Width: 10, Height: 1}}, -1, 0)
	buf.Reset()

	r.DrawLog(resizeChat(30), []string{"input"}, 0, 0)
	require.Contains(t, buf.String(), SeqDeleteKittyImages)
	require.NotContains(t, buf.String(), resizeImage)
}

func TestReplayHookReportsImagesSentAgain(t *testing.T) {
	t.Setenv("TERM_PROGRAM", "")
	var buf bytes.Buffer
	var replays []Replay
	r := NewRenderer(&buf)
	r.OnReplay(func(replay Replay) { replays = append(replays, replay) })
	draw := func() { r.DrawLog(resizeChat(30), []string{"input"}, 0, 0) }

	r.Resize(50, 10)
	draw()
	r.Resize(50, 6) // no image is sent
	draw()
	r.Resize(60, 6)
	draw()
	r.Clear()
	draw()

	var causes []string
	for _, replay := range replays {
		causes = append(causes, replay.Cause)
		require.Equal(t, 1, replay.Images)
		require.Greater(t, replay.Bytes, len(resizeImage))
	}
	require.Equal(t, []string{"first paint", "resize", "clear"}, causes)
}
