package modes

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mattn/go-runewidth"
	"github.com/stretchr/testify/require"

	"github.com/bnema/zut/packages/agent/internal/sessionindex"
	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/agent/session/sessionmocks"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/tui"
)

// readerFixture is a port-mode Interactive attached to a session file whose
// transcript has matches at messages 0, 20 and 41 among long filler, so
// windowing is observable. The preview opens that file.
func readerFixture(t *testing.T) (*Interactive, *alertTestTerminal) {
	t.Helper()
	return readerFixtureWith(t, nil)
}

// readerFixtureWith is readerFixture with edit applied to the stored
// transcript.
func readerFixtureWith(t *testing.T, edit func([]provider.Message) []provider.Message) (*Interactive, *alertTestTerminal) {
	t.Helper()
	var msgs []provider.Message
	for n := range 42 {
		text := fmt.Sprintf("filler line %d about nothing", n)
		switch n {
		case 0:
			text = "please refactor the watcher"
		case 20:
			text = "more refactoring of the watcher loop"
		case 41:
			text = "watcher refactored at last"
		case 30:
			text = "unrefactored watcher stays" // not a word prefix
		}
		role := provider.RoleUser
		if n%2 == 1 {
			role = provider.RoleAssistant
		}
		msgs = append(msgs, jumpTextMsg(role, text))
	}
	if edit != nil {
		msgs = edit(msgs)
	}
	i, _, _, _ := newTreePortInteractive(t, t.TempDir(), "/workspace/reader", msgs)
	term := &alertTestTerminal{}
	i.cfg.Theme, i.cfg.Terminal = tui.Dark, term
	i.rend = tui.NewRenderer(term)
	i.rend.Resize(80, 24)
	i.mu.Lock()
	i.cachedChatLocked(80) // populate view.Messages from the port transcript
	i.mu.Unlock()
	return i, term
}

// readerItem is the Finder pick for i's attached session file.
func readerItem(i *Interactive) finderItem {
	return finderItem{Key: i.currentSessionPath(), Label: "reader · test"}
}

// openReader opens the preview of i's session file and applies its
// background build.
func openReader(t *testing.T, i *Interactive, terms []string, focus int) {
	t.Helper()
	i.openSearchReader(readerItem(i), searchReaderTarget{terms: terms, focus: focus})
	waitReader(t, i)
}

func readerCur(i *Interactive) (int, bool) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.searchReader == nil || !i.searchReader.ready || len(i.searchReader.matches) == 0 {
		return -1, false
	}
	return i.searchReader.matches[i.searchReader.cur], true
}

// readerFrame renders the reader the way redraw does.
func readerFrame(i *Interactive) []string {
	i.mu.Lock()
	defer i.mu.Unlock()
	pane := tui.FloatingPaneMaxRect(80, 24)
	return i.searchReader.Render(i.cfg.Theme, pane.ContentWidth(), pane.ContentHeight())
}

func readerVisible(i *Interactive, text string) bool {
	for _, line := range readerFrame(i) {
		if strings.Contains(stripANSIBytes(line), text) {
			return true
		}
	}
	return false
}

func TestSearchReaderOpensOnHitWithHighlights(t *testing.T) {
	i, term := readerFixture(t)
	openReader(t, i, []string{"Refacto", "watch"}, 20)
	cur, ok := readerCur(i)
	require.True(t, ok)
	require.Equal(t, 20, cur)
	require.True(t, readerVisible(i, "more refactoring"), "target row in view")
	require.False(t, readerVisible(i, "please refactor"), "windowed away from the top")

	frame := readerFrame(i)
	pane := tui.FloatingPaneMaxRect(80, 24)
	require.Len(t, frame, pane.ContentHeight(), "never exceeds the pane")
	require.Contains(t, stripANSIBytes(frame[0]), "preview · reader · test · refacto watch · 2/3")
	require.Contains(t, stripANSIBytes(frame[len(frame)-1]), "enter open")

	sel := tui.Dark.SelectionStyle()
	lineBG := strings.TrimSuffix(tui.HighlightLine("x", tui.Dark), "x\x1b[0m")
	var tinted []string
	for _, line := range frame {
		if strings.HasPrefix(line, lineBG) {
			tinted = append(tinted, stripANSIBytes(line))
		}
	}
	require.NotEmpty(t, tinted)
	require.NotContains(t, strings.Join(frame, "\n"), "unrefactored", "message 30 is windowed out here")
	require.Contains(t, strings.Join(tinted, "\n"), "more refactoring")
	require.NotContains(t, strings.Join(tinted, "\n"), "filler", "only the current match is tinted")

	// The composed frame the renderer draws carries the reader styling.
	i.redraw()
	out := term.String()
	require.Contains(t, out, sel+"refacto")
	require.Contains(t, out, lineBG)
	require.Contains(t, stripANSIBytes(out), "refacto watch · 2/3")
	require.Empty(t, i.statusErr)
}

func TestSearchReaderNextPrevWrapAndRewindow(t *testing.T) {
	i, _ := readerFixture(t)
	openReader(t, i, []string{"refacto"}, 41)
	readerFrame(i)
	require.True(t, readerVisible(i, "refactored at last"))
	key := func(kind tui.KeyKind) { i.handleKey(context.Background(), tui.Key{Kind: kind}) }

	key(tui.KeyCtrlN)
	cur, _ := readerCur(i)
	require.Equal(t, 0, cur, "next wraps to the first match")
	require.True(t, readerVisible(i, "please refactor"))
	require.Contains(t, stripANSIBytes(readerFrame(i)[0]), "1/3")

	key(tui.KeyCtrlP)
	cur, _ = readerCur(i)
	require.Equal(t, 41, cur, "prev wraps to the last match")
	require.True(t, readerVisible(i, "refactored at last"))
	key(tui.KeyCtrlP)
	cur, _ = readerCur(i)
	require.Equal(t, 20, cur)
	require.True(t, readerVisible(i, "more refactoring"))
}

func TestSearchReaderScrollKeys(t *testing.T) {
	i, _ := readerFixture(t)
	openReader(t, i, []string{"refacto"}, 20)
	readerFrame(i)
	top := func() int { i.mu.Lock(); defer i.mu.Unlock(); return i.searchReader.top }
	key := func(kind tui.KeyKind) { i.handleKey(context.Background(), tui.Key{Kind: kind}); readerFrame(i) }
	start := top()
	key(tui.KeyDown)
	require.Equal(t, start+1, top())
	key(tui.KeyUp)
	require.Equal(t, start, top())
	page := i.searchReader.page
	key(tui.KeyPageDown)
	require.Equal(t, start+page, top())
	key(tui.KeyPageUp)
	require.Equal(t, start, top())
	key(tui.KeyHome)
	require.Equal(t, 0, top())
	require.True(t, readerVisible(i, "please refactor"))
	key(tui.KeyEnd)
	require.Equal(t, len(i.searchReader.rows)-page, top())
	require.True(t, readerVisible(i, "refactored at last"))
	// Typing is ignored: the reader is modal.
	key(tui.KeyRune)
	require.True(t, i.ed.IsEmpty())
}

func TestSearchReaderEscClosesWithoutArmingOrCancelling(t *testing.T) {
	i, _ := readerFixture(t)
	now := time.Unix(500, 0)
	i.clock = func() time.Time { return now }
	require.True(t, i.canArmSessionTreeEscape(), "fixture must be double-Esc eligible")
	openReader(t, i, []string{"watcher"}, 0)
	require.True(t, i.sessionTreeEscapeBlocked())
	require.False(t, i.handleKey(context.Background(), tui.Key{Kind: tui.KeyEsc}))
	_, ok := readerCur(i)
	require.False(t, ok)
	require.False(t, i.doubleEscape.armed, "Esc that closes the reader must not arm double-Esc")

	// A running turn: the mock has no Abort expectation, so a cancel fails.
	openReader(t, i, []string{"watcher"}, 0)
	i.mu.Lock()
	i.portInfo.Run = session.RunStateRunning
	i.mu.Unlock()
	require.False(t, i.handleKey(context.Background(), tui.Key{Kind: tui.KeyEsc}))
	_, ok = readerCur(i)
	require.False(t, ok)
}

func TestSearchReaderKeptOnResnapshot(t *testing.T) {
	i, _ := readerFixture(t)
	openReader(t, i, []string{"watcher"}, 0)
	i.mu.Lock()
	i.hydrateLocked(session.Snapshot{Messages: []provider.Message{jumpTextMsg(provider.RoleUser, "x")}})
	i.mu.Unlock()
	_, ok := readerCur(i)
	require.True(t, ok, "the preview reads its own file, not the live transcript")
}

func TestSearchReaderNoMatchOpensOnLastMessage(t *testing.T) {
	i, _ := readerFixture(t)
	i.openSearchReader(readerItem(i), searchReaderTarget{terms: []string{"zzzmissing"}, focus: -1})
	waitReader(t, i)
	requireReaderReady(t, i)
	i.mu.Lock()
	matches := i.searchReader.matches
	i.mu.Unlock()
	require.Empty(t, matches)
	require.Contains(t, readerNote(i), "no match")
	require.Empty(t, i.statusErr, "preview notes stay in the preview")
	require.Empty(t, i.statusOK)
	require.True(t, readerVisible(i, "watcher refactored at last"), "opens on the last message")
	frame := readerFrame(i)
	require.NotContains(t, stripANSIBytes(frame[0]), "/")
	require.Contains(t, stripANSIBytes(frame[1]), "no match")

	// A resize keeps the view on the last message.
	i.mu.Lock()
	i.searchReader.top = 0
	i.renderSearchReaderLocked(tui.Dark, 40, 20)
	i.mu.Unlock()
	driveFinderLoop(t, i, func() bool {
		i.mu.Lock()
		defer i.mu.Unlock()
		return i.searchReader.width == 40 && !i.searchReader.building
	})
	i.mu.Lock()
	lines := i.renderSearchReaderLocked(tui.Dark, 40, 20)
	i.mu.Unlock()
	require.Contains(t, stripANSIBytes(strings.Join(lines, "\n")), "at last")
}

// requireReaderReady fails unless a preview finished its first build.
func requireReaderReady(t *testing.T, i *Interactive) {
	t.Helper()
	i.mu.Lock()
	defer i.mu.Unlock()
	require.NotNil(t, i.searchReader)
	require.True(t, i.searchReader.ready)
}

func TestSearchReaderRejectsUnmanagedPath(t *testing.T) {
	i, _ := readerFixture(t)
	// A valid session file outside the sessions root, as from a stale index.
	stray := newTreeTestSession(t, t.TempDir(), "/elsewhere", []provider.Message{jumpTextMsg(provider.RoleUser, "secret")})
	i.openSearchReader(finderItem{Key: stray}, searchReaderTarget{terms: []string{"secret"}, focus: -1})
	waitReader(t, i)
	require.Nil(t, i.searchReader)
	require.Contains(t, i.statusErr, "preview: cannot read session")
}

func TestSearchReaderLivePickMustOwnFile(t *testing.T) {
	i, _ := readerFixture(t)
	dir := t.TempDir() // outside the sessions root, like a daemon --session file
	sess, err := core.NewSession(dir, "/elsewhere", "test", "model", "test")
	require.NoError(t, err)
	require.NoError(t, sess.AppendMessage(jumpTextMsg(provider.RoleUser, "live needle")))
	require.NoError(t, sess.AddDaemonID("live-1"))
	require.NoError(t, sess.Close())

	open := func(id string) {
		i.openSearchReader(finderItem{Key: sess.Path, Live: true, LiveID: id}, searchReaderTarget{terms: []string{"needle"}, focus: -1})
		waitReader(t, i)
	}
	open("live-1")
	requireReaderReady(t, i)
	require.True(t, readerVisible(i, "live needle"))

	i.mu.Lock()
	i.closeSearchReaderLocked()
	i.mu.Unlock()
	open("other")
	require.Nil(t, i.searchReader, "a file of another session is not previewed")
	require.Contains(t, i.statusErr, "does not belong to the running session")

	// A live pick must still be a regular file.
	i.statusErr = ""
	i.openSearchReader(finderItem{Key: dir, Live: true}, searchReaderTarget{focus: -1})
	waitReader(t, i)
	require.Nil(t, i.searchReader)
	require.Contains(t, i.statusErr, "not a regular file")
}

func TestSearchReaderRepeatedAltEnterDoesNotOpen(t *testing.T) {
	i, _ := readerFixture(t)
	openReader(t, i, []string{"refacto"}, 20)
	before := i.SessionID()
	// The client mock fails the test on any resume call.
	for _, k := range []tui.Key{{Kind: tui.KeyEnter, Alt: true}, {Kind: tui.KeyRune, Rune: '\r', Alt: true}} {
		i.handleSearchReaderKey(k)
		requireReaderReady(t, i)
	}
	require.Equal(t, before, i.SessionID())
}

func TestSearchReaderUnreadableFileReportsError(t *testing.T) {
	i, _ := readerFixture(t)
	item := finderItem{Key: filepath.Join(t.TempDir(), "missing.jsonl")}
	i.openSearchReader(item, searchReaderTarget{terms: []string{"x"}, focus: -1})
	waitReader(t, i)
	require.Nil(t, i.searchReader)
	require.Contains(t, i.statusErr, "preview: cannot read session")
}

func TestSearchReaderNarrowPaneFitsHeight(t *testing.T) {
	i, _ := readerFixtureWith(t, func(msgs []provider.Message) []provider.Message {
		return append(msgs, jumpTextMsg(provider.RoleUser, "refactor 日本語のテキスト 🎉🎉 wide"))
	})
	openReader(t, i, []string{"refacto"}, 42)
	i.mu.Lock()
	defer i.mu.Unlock()
	for _, h := range []int{1, 2, 3, 5, 9} {
		lines := i.searchReader.Render(tui.Dark, 12, h)
		require.Len(t, lines, h)
		for _, line := range lines {
			require.LessOrEqual(t, runewidth.StringWidth(stripANSIBytes(line)), 12, "%q", stripANSIBytes(line))
		}
	}
}

func TestSearchReaderHighlightsOnlyWordPrefixes(t *testing.T) {
	i, _ := readerFixtureWith(t, func(msgs []provider.Message) []provider.Message {
		return append(msgs, jumpTextMsg(provider.RoleUser, "refactor it but keep unrefactored parts"))
	})
	openReader(t, i, []string{"refacto"}, 42)
	sel := tui.Dark.SelectionStyle()
	found := false
	for _, line := range readerFrame(i) {
		plain := stripANSIBytes(line)
		if !strings.Contains(plain, "unrefactored") {
			continue
		}
		found = true
		require.Contains(t, line, sel+"refacto", "the word-start match is highlighted")
		require.Equal(t, 1, strings.Count(line, sel), "the substring inside unrefactored is not")
	}
	require.True(t, found)
}

func TestSearchReaderRebuildsOnWidthChange(t *testing.T) {
	i, _ := readerFixture(t)
	openReader(t, i, []string{"refacto"}, 20)
	i.mu.Lock()
	before := i.searchReader.width
	i.searchReader.top = 0 // scrolled away
	lines := i.renderSearchReaderLocked(tui.Dark, 40, 20)
	building := i.searchReader.building
	i.mu.Unlock()
	require.Len(t, lines, 20, "old rows show while rebuilding")
	require.True(t, building)
	runLoopCall(t, i)
	i.mu.Lock()
	require.Equal(t, 40, i.searchReader.width)
	require.NotEqual(t, before, i.searchReader.width)
	lines = i.renderSearchReaderLocked(tui.Dark, 40, 20)
	i.mu.Unlock()
	joined := stripANSIBytes(strings.Join(lines, "\n"))
	require.Contains(t, joined, "more", "recentered on the current match")
}

func TestSearchReaderShowsLoadingUntilBuilt(t *testing.T) {
	i, _ := readerFixture(t)
	i.openSearchReader(readerItem(i), searchReaderTarget{terms: []string{"refacto"}, focus: 20})
	frame := readerFrame(i)
	require.Contains(t, stripANSIBytes(strings.Join(frame, "\n")), "loading…")
	waitReader(t, i)
	require.True(t, readerVisible(i, "more refactoring"))
}

func TestSearchReaderSkipsCompactionSummaryMatches(t *testing.T) {
	summary := jumpTextMsg(provider.RoleUser, "summary: refactoring the watcher")
	summary.Meta = map[string]string{"compaction": "true"}
	i, _ := readerFixtureWith(t, func(msgs []provider.Message) []provider.Message {
		return append([]provider.Message{summary}, msgs...)
	})
	openReader(t, i, []string{"refacto"}, 0)
	i.mu.Lock()
	r := i.searchReader
	rows := anchorRows(r.anchors, len(r.rows), 0)
	matches := append([]int(nil), r.matches...)
	i.mu.Unlock()
	require.Positive(t, rows, "fixture: the summary renders as its separator")
	require.NotContains(t, matches, 0, "a collapsed summary is not a match")
	require.Len(t, matches, 3)
}

func TestSearchReaderStripsInlineImages(t *testing.T) {
	png := []byte("\x89PNG\r\n\x1a\n")
	i, _ := readerFixtureWith(t, func(msgs []provider.Message) []provider.Message {
		return append(msgs, provider.Message{Role: provider.RoleUser, Content: []provider.Content{
			provider.TextBlock{Text: "refactor this screenshot"},
			provider.ImageBlock{MimeType: "image/png", Data: png},
		}})
	})
	i.mu.Lock()
	i.view.ImageProto = tui.ImageProtocolKitty
	i.mu.Unlock()
	openReader(t, i, []string{"refacto"}, 42)
	i.mu.Lock()
	require.Equal(t, tui.ImageProtocolNone, i.searchReader.view.ImageProto)
	rows := append([]string(nil), i.searchReader.rows...)
	i.mu.Unlock()
	for _, row := range append(rows, readerFrame(i)...) {
		require.NotContains(t, row, "\x1b_G")
		require.NotContains(t, row, "\x1b]1337")
	}
}

func TestSearchReaderCompactedHitWithoutOtherMatch(t *testing.T) {
	i, _ := readerFixture(t)
	hit := &sessionindex.HitRef{Fingerprint: 12345, MsgSeq: 1, TotalMsgs: 100}
	i.openSearchReader(readerItem(i), searchReaderTarget{terms: []string{"zzznomatch"}, focus: -1, hit: hit})
	waitReader(t, i)
	_, ok := readerCur(i)
	require.False(t, ok)
	requireReaderReady(t, i)
	require.Contains(t, readerNote(i), "match is no longer in the session history")
	require.True(t, readerVisible(i, "watcher refactored at last"), "without other matches, opens on the end")
}

func TestSearchReaderConfirmationTakesOverKeysAndScreen(t *testing.T) {
	i, term := readerFixture(t)
	openReader(t, i, []string{"refacto"}, 20)
	resp := make(chan core.ConfirmDecision, 1)
	i.confirmDialog.Enqueue(&confirmRequest{toolName: "bash", preview: "rm -rf build", resp: resp})
	require.True(t, i.confirmDialog.Focused())

	i.redraw()
	out := stripANSIBytes(term.String())
	require.Contains(t, out, "rm -rf build", "the confirmation that owns the keys is what is shown")

	// "/" does not blur the shown confirmation behind the reader, and
	// nothing reaches the hidden editor.
	i.handleKey(context.Background(), tui.Key{Kind: tui.KeyRune, Rune: '/'})
	require.True(t, i.confirmDialog.Focused())
	require.True(t, i.ed.IsEmpty())
	i.redraw()
	require.Contains(t, stripANSIBytes(term.String()), "rm -rf build")

	// Esc answers the visible confirmation, not the hidden reader.
	i.handleKey(context.Background(), tui.Key{Kind: tui.KeyEsc})
	select {
	case d := <-resp:
		require.False(t, d.Allow)
	default:
		t.Fatal("esc did not reach the shown confirmation")
	}
	_, ok := readerCur(i)
	require.True(t, ok, "the reader is still open behind it")
}

func TestSearchReaderClosedBySessionChanges(t *testing.T) {
	for _, kind := range []sessionResultKind{sessionResultSwitch, sessionResultSuccessor} {
		t.Run(fmt.Sprintf("session result %d", kind), func(t *testing.T) {
			i, _ := readerFixture(t)
			openReader(t, i, []string{"watcher"}, 0)
			next := sessionmocks.NewMockPort(t)
			res := sessionResult{kind: kind, gen: i.sessionGen, id: "next", port: next, events: make(chan session.Event), cancel: func() {},
				snap: session.Snapshot{Info: session.Info{ID: "next"}, Messages: []provider.Message{jumpTextMsg(provider.RoleUser, "x")}}}
			i.applySessionResult(context.Background(), res)
			_, ok := readerCur(i)
			require.False(t, ok)
		})
	}
	t.Run("session result error keeps it", func(t *testing.T) {
		i, _ := readerFixture(t)
		openReader(t, i, []string{"watcher"}, 0)
		i.applySessionResult(context.Background(), sessionResult{kind: sessionResultSwitch, gen: i.sessionGen, err: context.Canceled})
		_, ok := readerCur(i)
		require.True(t, ok, "a failed switch leaves the transcript, and the reader, in place")
	})
	t.Run("SwitchSession", func(t *testing.T) {
		i, _ := readerFixture(t)
		openReader(t, i, []string{"watcher"}, 0)
		require.NoError(t, i.SwitchSession(context.Background(), "other", targetPort(t, "other")))
		_, ok := readerCur(i)
		require.False(t, ok)
	})

}
