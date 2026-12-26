package modes

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/agent/session/sessiontest"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/tui"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

const (
	typingCols = 80
	typingRows = 30
	// kittyImage starts every inline image placement, unlike the delete
	// sequence, which shares only the APC introducer.
	kittyImage = "\x1b_Ga=T,"
)

// typingSession is a session attached to a kitty-capable terminal, driven
// through handleKey and redraw as the Run loop drives it.
type typingSession struct {
	i    *Interactive
	term *alertTestTerminal
	ctx  context.Context
	seq  uint64
}

// imageTranscript sets up a kitty-capable terminal and returns a transcript
// with an image tool result between before and after exchanges. The image is
// scaled to 60 columns, so its shape decides how many rows it takes.
func imageTranscript(t *testing.T, before, after int, size image.Point) []provider.Message {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TERM", "xterm-direct")
	t.Setenv("TERM_PROGRAM", "vev")
	t.Setenv("KITTY_WINDOW_ID", "1")
	t.Setenv("HERDR_ENV", "")
	t.Setenv("ZUT_INLINE_IMAGES", "")

	var picture bytes.Buffer
	require.NoError(t, png.Encode(&picture, image.NewRGBA(image.Rectangle{Max: size})))

	var messages []provider.Message
	exchange := func(prefix string, count int) {
		for n := range count {
			messages = append(messages,
				portUserMessage(fmt.Sprintf("%s question %d", prefix, n)),
				provider.Message{Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: fmt.Sprintf("%s answer %d", prefix, n)}}})
		}
	}
	exchange("early", before)
	messages = append(messages,
		provider.Message{Role: provider.RoleAssistant, Content: []provider.Content{provider.ToolCallBlock{ID: "c1", Name: "read", Arguments: json.RawMessage(`{"path":"shot.png"}`)}}},
		provider.Message{Role: provider.RoleTool, Content: []provider.Content{provider.ToolResultBlock{CallID: "c1", Content: []provider.Content{provider.ImageBlock{MimeType: "image/png", Data: picture.Bytes()}}}}})
	exchange("late", after)

	return messages
}

// newTypingSession shows an image transcript and a session info block.
func newTypingSession(t *testing.T, before, after int, size image.Point) *typingSession {
	t.Helper()
	messages := imageTranscript(t, before, after, size)

	port := sessiontest.NewPort(t)
	port.MockStatePort.EXPECT().Snapshot(mock.Anything).Return(session.Snapshot{Info: session.Info{ID: "typing", Run: session.RunStateIdle}, Messages: messages, Seq: 1}, nil).Once()
	port.MockStatePort.EXPECT().Subscribe(mock.Anything, uint64(1)).Return(make(chan session.Event), nil).Once()

	s := &typingSession{term: &alertTestTerminal{cols: typingCols, rows: typingRows}, seq: 1}
	s.i = NewInteractive(InteractiveConfig{Port: port, Terminal: s.term, Theme: tui.Dark, CWD: "/work/project"})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s.ctx = ctx
	require.NoError(t, s.i.attachPort(ctx))
	s.i.rend.Resize(typingCols, typingRows)
	s.i.showSessionInfo()
	s.redraw()
	require.Contains(t, s.term.String(), "early question 5", "the first paint fills scrollback")
	return s
}

// fail ends a turn without a final answer: the core announces its one
// continuation, then the daemon publishes the error.
func (s *typingSession) fail() {
	for range 2 {
		s.send(session.Event{Kind: session.EvAgent, Agent: core.EvTurnRecovery{}})
	}
	s.send(session.Event{Kind: session.EvNote, Data: session.NoteEvent{Note: session.Note{Level: "error", Text: core.ErrIncompleteTurn.Error()}}})
	s.redraw()
}

func (s *typingSession) send(ev session.Event) {
	s.seq++
	ev.Seq = s.seq
	s.i.handleSessionEvent(s.ctx, ev)
}

// fadeError lets the error notice finish its solid phase, so that the next
// key dismisses it.
func (s *typingSession) fadeError() {
	time.Sleep(statusErrorSolid)
	synctest.Wait()
	s.redraw()
}

func (s *typingSession) redraw() { s.i.redraw() }

// typeRune delivers one key and returns the bytes of the frame it caused.
func (s *typingSession) typeRune(r rune) string {
	mark := len(s.term.String())
	s.i.handleKey(s.ctx, tui.Key{Kind: tui.KeyRune, Rune: r})
	s.redraw()
	return s.term.String()[mark:]
}

func (s *typingSession) screen() string {
	screen, _, _ := portScreenCursor(s.term.String(), typingRows, typingCols)
	return screen
}

// requireStableViewport checks that frame repainted at most about one screen
// and left scrollback alone.
func requireStableViewport(t *testing.T, frame string) {
	t.Helper()
	require.NotContains(t, frame, tui.SeqClearScrollback, "typing cleared scrollback")
	require.NotContains(t, frame, "early question 5", "typing replayed rows above the viewport")
	require.Less(t, strings.Count(frame, "\r\n"), typingRows, "typing wrote more than one screen")
}

// TestShrinkErasesRemovedRows covers a shrink whose only visible differences
// are rows past the new end.
func TestShrinkErasesRemovedRows(t *testing.T) {
	t.Setenv("TERM_PROGRAM", "")
	var out bytes.Buffer
	r := tui.NewRenderer(&out)
	r.Resize(40, 10)
	r.DrawLog([]string{"chat"}, []string{"input", "", "below"}, 0, 0)
	r.DrawLog([]string{"chat"}, []string{"input"}, 0, 0)
	screen, row, _ := portScreenCursor(out.String(), 10, 40)
	require.Equal(t, []string{"chat", "input"}, strings.Fields(screen))
	require.Equal(t, 1, row)
}

var (
	tallImage = image.Pt(100, 100) // 20 rows, the maximum
	wideImage = image.Pt(400, 100) // fits on screen with the notices
)

func TestTypingDismissingErrorKeepsViewportWithImageAbove(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newTypingSession(t, 20, 20, tallImage)
		s.fail()
		s.fadeError()
		require.Contains(t, s.screen(), core.ErrIncompleteTurn.Error())

		first := s.typeRune('a')
		requireStableViewport(t, first)
		require.NotContains(t, first, tui.SeqDeleteKittyImages, "deleted an image that only scrollback shows")
		require.NotContains(t, first, kittyImage, "repainted an image above the viewport")
		screen := s.screen()
		require.NotContains(t, screen, core.ErrIncompleteTurn.Error(), "the faded error is dismissed")
		require.Contains(t, screen, "late answer 19")
		require.Equal(t, 2, strings.Count(screen, "Continuing: no final answer received."), "screen:\n%s", screen)

		second := s.typeRune('b')
		requireStableViewport(t, second)
		require.Less(t, strings.Count(second, "\r\n"), 4, "an ordinary key repaints only the input")
		require.Contains(t, s.screen(), "ab")
	})
}

// TestTypingDismissingErrorWithImageInView covers an image on screen when a
// note row lands under it and the next key shrinks the bottom band.
func TestTypingDismissingErrorWithImageInView(t *testing.T) {
	setup := func(t *testing.T, size image.Point) *typingSession {
		s := newTypingSession(t, 20, 0, size)
		s.fail()
		s.fadeError()
		s.send(session.Event{Kind: session.EvAgent, Agent: core.EvTurnRecovery{}})
		s.redraw()
		require.Contains(t, s.screen(), "image - image/png", "the image is in view")
		return s
	}

	// Each case runs in its own bubble.
	bubble := func(name string, run func(*testing.T)) {
		t.Run(name, func(t *testing.T) { synctest.Test(t, run) })
	}

	bubble("whole image is repainted", func(t *testing.T) {
		s := setup(t, wideImage)
		first := s.typeRune('a')
		requireStableViewport(t, first)
		require.Equal(t, 1, strings.Count(first, kittyImage), "the visible image is painted once")
		require.Greater(t, strings.Index(first, kittyImage), strings.LastIndex(first, tui.SeqDeleteKittyImages), "the image is painted after the delete")

		second := s.typeRune('b')
		requireStableViewport(t, second)
		require.NotContains(t, second, tui.SeqDeleteKittyImages)
		require.NotContains(t, second, kittyImage)
	})

	bubble("image cut by the top edge is left alone", func(t *testing.T) {
		s := setup(t, tallImage)
		first := s.typeRune('a')
		requireStableViewport(t, first)
		require.NotContains(t, first, tui.SeqDeleteKittyImages, "deleted the visible image")
		require.Less(t, strings.Count(first, "\r\n"), 8, "only the band is rewritten")
		screen := s.screen()
		require.NotContains(t, screen, core.ErrIncompleteTurn.Error())
		require.Contains(t, screen, "image - image/png")
		require.Contains(t, screen, "▌ a")

		requireStableViewport(t, s.typeRune('b'))
		screen, cursorRow, cursorCol := portScreenCursor(s.term.String(), typingRows, typingCols)
		rows := strings.Split(screen, "\n")
		require.Contains(t, rows[cursorRow], "▌ ab", "the cursor stays on the input:\n%s", screen)
		require.Equal(t, 4, cursorCol)
	})
}

// TestTypingSlashPopupKeepsViewport covers the suggestion popup, which
// shrinks while the query narrows and closes when nothing matches.
func TestTypingSlashPopupKeepsViewport(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newTypingSession(t, 20, 20, tallImage)

		// The unfiltered popup is taller than the screen: opening it scrolls its
		// own rows, and narrowing it shrinks a band that starts above the screen.
		opened := s.typeRune('/')
		require.NotContains(t, opened, tui.SeqClearScrollback)
		require.NotContains(t, opened, "early question 5")
		require.Contains(t, s.screen(), "/exit")
		requireStableViewport(t, s.typeRune('h')) // narrows the popup
		requireStableViewport(t, s.typeRune('q')) // closes it
		screen := s.screen()
		require.NotContains(t, screen, "/help", "the popup is gone:\n%s", screen)
		require.NotContains(t, screen, "navigate", "the popup is gone:\n%s", screen)
		require.Contains(t, screen, "/hq")
		require.Contains(t, screen, "late answer 19")
	})
}
