package modes

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mattn/go-runewidth"
	"github.com/stretchr/testify/require"

	"github.com/bnema/zut/packages/agent/internal/sessionpins"
	"github.com/bnema/zut/packages/tui"
)

func testPinStore(t *testing.T, root string) *sessionpins.Store {
	t.Helper()
	store, err := sessionpins.Open(root)
	require.NoError(t, err)
	return store
}

func loadTestPins(t *testing.T, root string) map[string]sessionpins.Pin {
	t.Helper()
	pins, err := testPinStore(t, root).Load()
	require.NoError(t, err)
	return pins
}

func TestFinderAltPKeys(t *testing.T) {
	m := openFinderWithItems(t,
		finderItem{Key: "a", Label: "zut · a", Title: "a"},
		finderItem{Key: "b", Label: "zut · b", Title: "b", Pinned: true, PinReason: "why"})

	// Alt+P on an unpinned row opens the reason field.
	require.Equal(t, finderActionNone, m.HandleKey(tui.Key{Kind: tui.KeyRune, Rune: 'p', Alt: true}).Kind)
	require.Equal(t, finderModePin, m.mode)
	require.Empty(t, m.Query(), "alt+p does not type into the query")
	m.HandleKey(tui.Key{Kind: tui.KeyPaste, Paste: "resume later"})
	lines := m.Render(tui.Dark, 100, 12)
	require.Contains(t, stripANSIBytes(lines[finderQueryRow]), "pin reason: resume later")
	act := m.HandleKey(tui.Key{Kind: tui.KeyEnter})
	require.Equal(t, finderActionPin, act.Kind)
	require.Equal(t, "a", act.Item.Key)
	require.Equal(t, "resume later", act.Title)
	require.Equal(t, finderModeList, m.mode)

	// Esc cancels without an action; enter on an empty field pins.
	m.HandleKey(tui.Key{Kind: tui.KeyRune, Rune: 'P', Alt: true})
	require.Equal(t, finderActionNone, m.HandleKey(tui.Key{Kind: tui.KeyEsc}).Kind)
	require.True(t, m.Active())
	m.HandleKey(tui.Key{Kind: tui.KeyRune, Rune: 'p', Alt: true})
	act = m.HandleKey(tui.Key{Kind: tui.KeyEnter})
	require.Equal(t, finderActionPin, act.Kind)
	require.Empty(t, act.Title)

	// Alt+P on a pinned row unpins it right away.
	m.HandleKey(tui.Key{Kind: tui.KeyDown})
	act = m.HandleKey(tui.Key{Kind: tui.KeyRune, Rune: 'p', Alt: true})
	require.Equal(t, finderActionUnpin, act.Kind)
	require.Equal(t, "b", act.Item.Key)
	require.Equal(t, finderModeList, m.mode)
}

func TestFinderPinnedRowRendersGlyphAndReason(t *testing.T) {
	item := finderItem{Key: "a", Label: "zut · title", Pinned: true, PinReason: "come back"}
	for _, set := range []tui.GlyphSet{tui.NerdGlyphs(), tui.UnicodeGlyphs(), tui.ASCIIGlyphs()} {
		row := item.row(set)
		line := stripANSIBytes(renderPickerRow(tui.Dark, row, false, pickerListColumns([]pickerRow{row}), 60))
		require.Contains(t, line, set.Pin+" zut · title "+set.NoteSep+" come back", set.Mode)
	}
	require.Equal(t, "zut · title", finderItem{Key: "b", Label: "zut · title"}.row(tui.NerdGlyphs()).Label)
}

func TestFinderSessionSourcePinsEmptyQueryOnly(t *testing.T) {
	root := t.TempDir()
	old := writeFinderSession(t, root, "/work/a", "old pinned", "alpha text")
	newer := writeFinderSession(t, root, "/work/b", "newer", "beta deploy")
	newest := writeFinderSession(t, root, "/work/c", "newest", "gamma deploy")
	now := time.Now()
	require.NoError(t, os.Chtimes(old, now.Add(-72*time.Hour), now.Add(-72*time.Hour)))
	require.NoError(t, os.Chtimes(newer, now.Add(-time.Hour), now.Add(-time.Hour)))
	pins := testPinStore(t, root)
	_, err := pins.Set(context.Background(), old, "release blocker")
	require.NoError(t, err)
	src := &finderSessionSource{index: newFinderTestIndex(t, root), now: time.Now, pins: pins}
	ctx := context.Background()

	res, err := src.Search(ctx, finderQuery{})
	require.NoError(t, err)
	require.Equal(t, []string{old, newest, newer}, finderKeys(res.Items), "pinned first on an empty query")
	require.True(t, res.Items[0].Pinned)
	require.Equal(t, "release blocker", res.Items[0].PinReason)

	res, err = src.Search(ctx, finderQuery{Text: "deploy"})
	require.NoError(t, err)
	require.ElementsMatch(t, []string{newer, newest}, finderKeys(res.Items), "a pinned session that does not match is hidden")

	res, err = src.Search(ctx, finderQuery{Text: "blocker"})
	require.NoError(t, err)
	require.Equal(t, []string{old}, finderKeys(res.Items), "the pin reason is searchable")
	require.True(t, res.Items[0].Pinned)
}

func TestFinderPinLocalSession(t *testing.T) {
	root := t.TempDir()
	path := writeFinderSession(t, root, "/work/a", "first", "x")
	other := writeFinderSession(t, root, "/work/a", "second", "y")
	past := time.Now().Add(-48 * time.Hour)
	require.NoError(t, os.Chtimes(path, past, past))
	i := newFinderActionInteractive(t, root, "")
	openSettledFinder(t, i, "", 2)
	require.Equal(t, []string{other, path}, finderKeys(i.finder.items))
	ctx := context.Background()

	i.handleKey(ctx, tui.Key{Kind: tui.KeyDown})
	i.handleKey(ctx, tui.Key{Kind: tui.KeyRune, Rune: 'p', Alt: true})
	i.handleKey(ctx, tui.Key{Kind: tui.KeyPaste, Paste: "keep an eye"})
	i.handleKey(ctx, tui.Key{Kind: tui.KeyEnter})
	require.Empty(t, i.statusErr)
	require.Equal(t, "pinned session: first", i.statusOK)
	driveFinderLoop(t, i, func() bool { return !i.finder.loading })
	require.Equal(t, []string{path, other}, finderKeys(i.finder.items), "pinned session moves to the top")
	require.Equal(t, path, i.finder.items[i.finder.cursor].Key, "cursor follows the pinned session")

	require.Equal(t, "keep an eye", loadTestPins(t, root)[path].Reason)

	i.handleKey(ctx, tui.Key{Kind: tui.KeyRune, Rune: 'p', Alt: true})
	require.Equal(t, "unpinned session: first", i.statusOK)
	driveFinderLoop(t, i, func() bool { return !i.finder.loading })
	require.Equal(t, []string{other, path}, finderKeys(i.finder.items))
	require.Empty(t, loadTestPins(t, root))
}

func TestFinderDeleteDropsPin(t *testing.T) {
	root := t.TempDir()
	path := writeFinderSession(t, root, "/work/a", "doomed", "x")
	_, err := testPinStore(t, root).Set(context.Background(), path, "")
	require.NoError(t, err)
	i := newFinderActionInteractive(t, root, "")
	openSettledFinder(t, i, "", 1)
	ctx := context.Background()
	i.handleKey(ctx, tui.Key{Kind: tui.KeyCtrlD})
	i.handleKey(ctx, tui.Key{Kind: tui.KeyRune, Rune: 'y'})
	driveFinderLoop(t, i, func() bool { return len(i.finder.items) == 0 })
	require.NoFileExists(t, path)
	// Let the background index refresh finish before TempDir cleanup.
	driveFinderLoop(t, i, func() bool {
		docs, err := i.finderIndex.Recent(ctx, "", 0)
		return err == nil && len(docs) == 0 && !i.finderUpdating
	})
	require.Empty(t, loadTestPins(t, root))
}

func TestPinCommandToggles(t *testing.T) {
	root := t.TempDir()
	path := writeFinderSession(t, root, "/work/a", "current", "x")
	i := newFinderActionInteractive(t, root, path)
	load := func() map[string]sessionpins.Pin { return loadTestPins(t, root) }
	ctx := context.Background()

	i.runPinCommand(ctx, "  why it matters ")
	require.Equal(t, "session pinned: why it matters", i.statusOK)
	require.Equal(t, "why it matters", load()[path].Reason)

	i.runPinCommand(ctx, "new reason")
	require.Equal(t, "pin reason updated: new reason", i.statusOK)
	require.Equal(t, "new reason", load()[path].Reason)

	i.runPinCommand(ctx, "")
	require.Equal(t, "session unpinned", i.statusOK)
	require.Empty(t, load())

	i.runPinCommand(ctx, "")
	require.Equal(t, "session pinned", i.statusOK)
	require.Contains(t, load(), path)
}

func TestPinCommandNeedsSavedSession(t *testing.T) {
	root := t.TempDir()
	ctx := context.Background()
	i := newFinderActionInteractive(t, root, "")
	i.runPinCommand(ctx, "x")
	require.Contains(t, i.statusErr, "not saved")

	i = newFinderActionInteractive(t, root, root+"/sessions/missing.jsonl")
	i.runPinCommand(ctx, "x")
	require.Contains(t, i.statusErr, "first message")
}

func TestGlyphsSettingAppliesToFinder(t *testing.T) {
	t.Setenv("TERM", "xterm-256color")
	i := NewInteractive(InteractiveConfig{})
	i.openSettingsDialog()
	found := false
	for _, item := range i.settingsDialog.items {
		for _, child := range item.children {
			if child.key == "glyphs" {
				found = true
				require.Equal(t, tui.GlyphsAuto, child.options[child.choice].value)
			}
		}
	}
	require.True(t, found, "settings dialog offers the glyph mode")

	i.finder = newFinderModel("/work")
	i.applyGlyphsSetting("ascii")
	require.Equal(t, tui.GlyphsASCII, i.cfg.Glyphs)
	require.Equal(t, tui.ASCIIGlyphs(), i.finder.glyphs)

	i.cfg.Glyphs = ""
	t.Setenv("TERM", "linux")
	require.Equal(t, tui.ASCIIGlyphs(), i.glyphs(), "auto uses ASCII on the Linux console")
}

func TestFinderSearchSurvivesCorruptPinsFile(t *testing.T) {
	root := t.TempDir()
	path := writeFinderSession(t, root, "/work/a", "title", "deploy text")
	pins := testPinStore(t, root)
	require.NoError(t, os.WriteFile(filepath.Join(root, "pins.json"), []byte("{"), 0o600))
	src := &finderSessionSource{index: newFinderTestIndex(t, root), now: time.Now, pins: pins}
	for _, q := range []string{"", "deploy"} {
		res, err := src.Search(context.Background(), finderQuery{Text: q})
		require.NoError(t, err, q)
		require.Equal(t, []string{path}, finderKeys(res.Items), q)
	}
	msgs := &finderMessageSource{index: src.index, pins: pins}
	res, err := msgs.Search(context.Background(), finderQuery{Text: "deploy"})
	require.NoError(t, err)
	require.Equal(t, []string{path}, finderKeys(res.Items))
}

func TestFinderUnindexedLiveRowsStayBelowPins(t *testing.T) {
	m := newFinderModel("/work", &finderSessionSource{})
	act := m.Open(0)
	m.pins = map[string]sessionpins.Pin{"/s/live-pinned.jsonl": {Reason: "live why"}}
	m.SetLive([]finderItem{
		{Key: "/s/live.jsonl", Live: true},
		{Key: "/s/live-pinned.jsonl", Live: true},
	})
	require.True(t, m.ApplyResults(act.Gen, act.TabID, finderResults{Items: []finderItem{
		{Key: "/s/pinned.jsonl", Pinned: true},
		{Key: "/s/recent.jsonl"},
	}}, nil))
	require.Equal(t, []string{"/s/pinned.jsonl", "/s/live-pinned.jsonl", "/s/live.jsonl", "/s/recent.jsonl"}, finderKeys(m.items))
	require.True(t, m.items[1].Pinned)
	require.Equal(t, "live why", m.items[1].PinReason)

	// Alt+P on the unindexed pinned live row unpins instead of re-pinning.
	m.cursor = 1
	act = m.HandleKey(tui.Key{Kind: tui.KeyRune, Rune: 'p', Alt: true})
	require.Equal(t, finderActionUnpin, act.Kind)
	require.Equal(t, "/s/live-pinned.jsonl", act.Item.Key)
}

func TestFinderReasonMatchesLongReasonWithoutHidingTitle(t *testing.T) {
	root := t.TempDir()
	pinned := writeFinderSession(t, root, "/work/gordon", "api cleanup", "x")
	_, err := testPinStore(t, root).Set(context.Background(), pinned, "resume after the release is cut next week")
	require.NoError(t, err)
	src := &finderSessionSource{index: newFinderTestIndex(t, root), now: time.Now, pins: testPinStore(t, root)}
	for _, q := range []string{"api", "gordon", "resume", "release cut", "WEEK"} {
		res, err := src.Search(context.Background(), finderQuery{Text: q})
		require.NoError(t, err, q)
		require.Equal(t, []string{pinned}, finderKeys(res.Items), q)
		require.True(t, res.Items[0].Pinned, q)
	}
	res, err := src.Search(context.Background(), finderQuery{Text: "release banana"})
	require.NoError(t, err)
	require.Empty(t, res.Items, "every query word must be in the reason")
}

func TestFinderTitleCandidatesIncludeOldPins(t *testing.T) {
	root := t.TempDir()
	old := writeFinderSession(t, root, "/work/a", "old", "x")
	past := time.Now().Add(-1000 * time.Hour)
	require.NoError(t, os.Chtimes(old, past, past))
	for n := 0; n < finderRecentLimit; n++ {
		writeFinderSession(t, root, "/work/b", "recent", "y")
	}
	_, err := testPinStore(t, root).Set(context.Background(), old, "needle")
	require.NoError(t, err)
	src := &finderSessionSource{index: newFinderTestIndex(t, root), now: time.Now, pins: testPinStore(t, root)}
	res, err := src.Search(context.Background(), finderQuery{Text: "needle"})
	require.NoError(t, err)
	require.Equal(t, []string{old}, finderKeys(res.Items))

	res, err = src.Search(context.Background(), finderQuery{})
	require.NoError(t, err)
	require.Equal(t, old, res.Items[0].Key, "old pin first on an empty query")
	require.Len(t, res.Items, finderSessionLimit+1, "recent rows stay capped")
}

func TestPinCommandReportsCorruptPinsFile(t *testing.T) {
	root := t.TempDir()
	path := writeFinderSession(t, root, "/work/a", "current", "x")
	require.NoError(t, os.WriteFile(filepath.Join(root, "pins.json"), []byte("{"), 0o600))
	i := newFinderActionInteractive(t, root, path)
	i.runPinCommand(context.Background(), "x")
	require.Contains(t, i.statusErr, "parse pins")
}

func TestFinderPinReasonStaysVisibleWithLongTitle(t *testing.T) {
	item := finderItem{Key: "a", Label: "zut · " + strings.Repeat("long title ", 6), Detail: "2w ago", Pinned: true, PinReason: "resume after the release"}
	row := item.row(tui.NerdGlyphs())
	line := stripANSIBytes(renderPickerRow(tui.Dark, row, false, pickerListColumns([]pickerRow{row}), 60))
	require.Equal(t, 60, runewidth.StringWidth(line))
	require.Contains(t, line, "· resume", "the reason keeps part of the row")
	require.Contains(t, line, "2w ago")

	// Rows without KeepNote still drop the note first.
	plain := pickerRow{Label: row.Label, Note: row.Note, Detail: row.Detail}
	line = stripANSIBytes(renderPickerRow(tui.Dark, plain, false, pickerListColumns([]pickerRow{plain}), 60))
	require.NotContains(t, line, "resume")
}
