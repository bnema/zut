package modes

import (
	"strings"
	"testing"
	"time"

	"github.com/mattn/go-runewidth"
	"github.com/stretchr/testify/require"

	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/tui"
)

func renderFinderFixture(t *testing.T) *finderModel {
	t.Helper()
	m := newFinderModel("/work", newTestFinderSource(t, "Sessions"), newTestFinderSource(t, "Messages"))
	act := m.Open(0)
	finderRunes(m, "refacto")
	act = m.search()
	now := time.Now()
	items := []finderItem{
		{Key: "a", Label: "zut · advisor \x1b[31mwatcher", Detail: "3 days ago", Count: 12, Live: true, Hits: []finderHit{
			{Role: provider.RoleUser, Time: now.Add(-72 * time.Hour), Text: strings.Repeat("padding words ", 20) + "let's do a refactoring of the watcher " + strings.Repeat("tail ", 30)},
			{Role: provider.RoleAssistant, Time: now.Add(-71 * time.Hour)},
		}},
		{Key: "b", Label: "界面 · 日本語のセッション名前がとても長い場合のテスト", Detail: "gordon", Count: 8},
		{Key: "c", Label: "plain", Count: 0},
	}
	require.True(t, m.ApplyResults(act.Gen, act.TabID, finderResults{Items: items, Partial: true}, nil))
	return m
}

func requireExactWidth(t *testing.T, lines []string, width int) {
	t.Helper()
	require.NotEmpty(t, lines)
	for i, line := range lines {
		require.Equal(t, width, runewidth.StringWidth(stripANSIBytes(line)), "line %d: %q", i, stripANSIBytes(line))
	}
}

func TestFinderRenderWidthInvariants(t *testing.T) {
	for _, width := range []int{40, 60, 100, 160} {
		for _, height := range []int{3, 6, 8, 12, 24} {
			m := renderFinderFixture(t)
			lines := m.Render(tui.Dark, width, height)
			requireExactWidth(t, lines, width)
			require.Equal(t, height+1, len(lines), "width %d height %d: header plus height body rows", width, height)
			require.True(t, isFrameHeaderLine(lines[0]))
			require.Equal(t, lines, padDialogFrame(lines), "no extra spacer rows from the pane")
			m.HandleKey(tui.Key{Kind: tui.KeyDown})
			m.HandleKey(tui.Key{Kind: tui.KeyCtrlD})
			requireExactWidth(t, m.Render(tui.Dark, width, height), width)
			m.HandleKey(tui.Key{Kind: tui.KeyEsc})
			m.err = "boom \x1b[2J"
			requireExactWidth(t, m.Render(tui.Dark, width, height), width)
		}
	}
}

func TestFinderRenderHeaderAndList(t *testing.T) {
	m := renderFinderFixture(t)
	lines := m.Render(tui.Dark, 160, 20)
	title, body, removed := floatingDialogBody(lines)
	require.Equal(t, "Find", title)
	require.Equal(t, 1, removed)
	require.Len(t, body, 20)
	require.NotContains(t, stripANSIBytes(strings.Join(body, "")), "╭")
	tabs := stripANSIBytes(lines[finderTabsRow])
	require.Contains(t, tabs, "[Sessions] Messages")
	require.Contains(t, tabs, "20 hits · 3 sessions · partial")
	query := stripANSIBytes(lines[finderQueryRow])
	require.Contains(t, query, "> refacto")
	row := stripANSIBytes(lines[finderQueryRow+2])
	require.Contains(t, row, "▸ zut · advisor")
	require.Contains(t, row, "12 ●")
	require.NotContains(t, strings.Join(lines, "\n"), "\x1b[31mwatcher")
	require.Contains(t, stripANSIBytes(lines[len(lines)-1]), "tab source")

	m.HandleKey(tui.Key{Kind: tui.KeyRune, Rune: 'x'})
	require.Contains(t, stripANSIBytes(m.Render(tui.Dark, 160, 20)[finderTabsRow]), "searching")
}

func TestFinderRenderPreviewHighlights(t *testing.T) {
	m := renderFinderFixture(t)
	lines := m.Render(tui.Dark, 160, 20)
	joined := stripANSIBytes(strings.Join(lines, "\n"))
	require.Contains(t, joined, "you · "+formatHitTime(m.items[0].Hits[0].Time))
	require.Contains(t, joined, "agent · "+formatHitTime(m.items[0].Hits[1].Time))
	require.Regexp(t, `you · \d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}`, joined)
	require.Contains(t, joined, "refactoring")
	snippet := ""
	for _, line := range lines {
		if strings.Contains(stripANSIBytes(line), "refactoring") {
			snippet = line
		}
	}
	require.Contains(t, snippet, tui.Dark.SelectionStyle()+"refacto")
	_, matched := tui.HighlightTerms(snippet, []string{"zzz"}, tui.Dark)
	require.False(t, matched)
	require.Contains(t, joined, " …") // empty snippet placeholder
}

func TestFinderRenderLayouts(t *testing.T) {
	m := renderFinderFixture(t)
	wide := m.Render(tui.Dark, 120, 20)
	require.Contains(t, stripANSIBytes(wide[finderQueryRow+1]), "┬")
	require.Contains(t, stripANSIBytes(wide[finderQueryRow+2]), "you ·")

	stacked := m.Render(tui.Dark, 80, 20)
	require.NotContains(t, stripANSIBytes(strings.Join(stacked, "")), "┬")
	listRow, previewRow := -1, -1
	for i, line := range stacked {
		plain := stripANSIBytes(line)
		if strings.Contains(plain, "▸ zut") {
			listRow = i
		}
		if strings.Contains(plain, "you ·") {
			previewRow = i
		}
	}
	require.Greater(t, previewRow, listRow)
	require.GreaterOrEqual(t, listRow, 0)

	short := stripANSIBytes(strings.Join(m.Render(tui.Dark, 160, 6), "\n"))
	require.Contains(t, short, "▸ zut")
	require.NotContains(t, short, "tab source", "footer dropped when short")

	narrow := m.Render(tui.Dark, 40, 20)
	joined := stripANSIBytes(strings.Join(narrow, "\n"))
	require.NotContains(t, joined, "you ·")
	require.Contains(t, joined, "refacto")
}

func TestFinderRenderDeleteConfirmFooter(t *testing.T) {
	m := renderFinderFixture(t)
	m.HandleKey(tui.Key{Kind: tui.KeyCtrlD})
	lines := m.Render(tui.Dark, 100, 20)
	footer := stripANSIBytes(lines[len(lines)-1])
	require.Contains(t, footer, "delete zut · advisor")
	require.Contains(t, footer, "y confirm · any key cancel")
	require.NotContains(t, footer, "tab source")
}

func TestFinderRenderScrollsToCursor(t *testing.T) {
	m := newFinderModel("/work", newTestFinderSource(t, "Sessions"))
	act := m.Open(0)
	var items []finderItem
	for i := range 30 {
		items = append(items, finderItem{Key: string(rune('A' + i)), Label: "item " + string(rune('A'+i))})
	}
	m.ApplyResults(act.Gen, act.TabID, finderResults{Items: items}, nil)
	for range 25 {
		m.HandleKey(tui.Key{Kind: tui.KeyDown})
	}
	joined := stripANSIBytes(strings.Join(m.Render(tui.Dark, 120, 12), "\n"))
	require.Contains(t, joined, "▸ item Z")
	require.NotContains(t, joined, "item A")
}

func TestFinderApplySnippets(t *testing.T) {
	m := renderFinderFixture(t)
	require.False(t, m.ApplySnippets(m.ResultsVersion()-1, "a", map[int]string{1: "x"}))
	require.False(t, m.ApplySnippets(m.ResultsVersion(), "missing", map[int]string{0: "x"}))
	require.True(t, m.ApplySnippets(m.ResultsVersion(), "a", map[int]string{1: "agent text", 9: "ignored"}))
	require.Equal(t, "agent text", m.items[0].Hits[1].Text)
}

func TestFinderCursorPos(t *testing.T) {
	m := newFinderModel("/work", newTestFinderSource(t, "Sessions"))
	row, col := m.CursorPos()
	require.Equal(t, -1, row)
	require.Equal(t, -1, col)
	m.Open(0)
	finderRunes(m, "界a")
	m.HandleKey(tui.Key{Kind: tui.KeyLeft})
	row, col = m.CursorPos()
	require.Equal(t, finderQueryRow, row)
	require.Equal(t, 5, col)
	line := stripANSIBytes(m.Render(tui.Dark, 60, 10)[row])
	require.Equal(t, " > 界", runewidth.Truncate(line, col, ""))
}

func TestFinderHitHeaderColorsApartFromSnippet(t *testing.T) {
	th := tui.Dark
	hit := finderHit{Role: provider.RoleUser, Time: time.Date(2026, 10, 29, 14, 32, 5, 0, time.Local)}
	header := renderHitHeader(th, hit, 60)
	require.Equal(t, " you · 2026-10-29 14:32:05", strings.TrimRight(stripANSIBytes(header), " "))
	require.True(t, strings.HasPrefix(header, th.FGColor(th.User, " you")), "role uses the chat role color")
	dim := strings.TrimSuffix(th.FGColor(th.DimColor(th.Muted, 40), "x"), "x\x1b[0m")
	require.Contains(t, header, dim+" · 2026-10-29 14:32:05", "time is dimmed")
	snippet := renderHitSnippet(th, "plain text", nil, 60)
	fg := strings.TrimSuffix(th.FGColor(th.FG, "x"), "x\x1b[0m")
	require.True(t, strings.HasPrefix(snippet, fg+" plain text"), "snippet uses the text color")
	require.NotEqual(t, fg, dim)
	require.Equal(t, "unknown", formatHitTime(time.Time{}))
}

func TestFormatAge(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		ago  time.Duration
		want string
	}{
		{10 * time.Second, "now"},
		{12 * time.Minute, "12m ago"},
		{4 * time.Hour, "4h ago"},
		{3 * 24 * time.Hour, "3d ago"},
		{20 * 24 * time.Hour, "2w ago"},
		{150 * 24 * time.Hour, "5mo ago"},
		{400 * 24 * time.Hour, "1y ago"},
	} {
		require.Equal(t, tc.want, formatAge(now.Add(-tc.ago)), tc.ago)
	}
	require.Equal(t, "?", formatAge(time.Time{}))
}

func TestFinderListColumnsAlignAndKeepDetail(t *testing.T) {
	m := newFinderModel("/work", newTestFinderSource(t, "Sessions"))
	act := m.Open(0)
	items := []finderItem{
		{Key: "a", Label: "zut · short", Detail: "3d ago", Count: 110},
		{Key: "b", Label: "long-project-name · " + strings.Repeat("very long title ", 10), Detail: "12h ago", Count: 6},
	}
	require.True(t, m.ApplyResults(act.Gen, act.TabID, finderResults{Items: items}, nil))
	g := tui.NerdGlyphs()
	cols := pickerListColumns([]pickerRow{m.items[0].row(g), m.items[1].row(g)})
	rows := []string{
		renderPickerRow(tui.Dark, m.items[0].row(g), false, cols, 60),
		renderPickerRow(tui.Dark, m.items[1].row(g), false, cols, 60),
	}
	plain := []string{stripANSIBytes(rows[0]), stripANSIBytes(rows[1])}
	require.True(t, strings.HasSuffix(plain[0], "   3d ago  110   "), plain[0])
	require.True(t, strings.HasSuffix(plain[1], "  12h ago    6   "), plain[1])
	require.Contains(t, plain[1], "…", "only the label is truncated")
	require.Equal(t, 60, runewidth.StringWidth(plain[0]))
	require.Equal(t, 60, runewidth.StringWidth(plain[1]))
	require.True(t, strings.HasPrefix(rows[0], "  "+tui.Dark.FGColor(tui.Dark.Accent, "zut")), "project uses the accent color")
}
