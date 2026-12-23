package modes

import (
	"strings"
	"testing"

	"github.com/bnema/zut/packages/tui"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func archiveReport(summary string) string {
	return "[auto-subagents update]\n- aaaaaaaa-1111-2222-3333-444444444444: completed — Sample\n  final: first line\n" + summary
}

func TestChatArchiveReportsFollowToolExpansion(t *testing.T) {
	t.Setenv("ZUT_TOOL_ARG_WIDTH", "120")
	path, live := writeArchiveSession(t, []string{archiveReport("zebra detail"), "old answer"}, "kept tail text")
	i := newArchiveInteractive(t)
	hydrateArchive(i, path, live)
	waitArchive(t, i, 0)

	collapsed := archiveChat(i)
	require.Contains(t, collapsed, "subagent report aaaaaaaa · Sample")
	require.Contains(t, collapsed, "ctrl+o: details")
	require.NotContains(t, collapsed, "zebra")

	i.toggleToolExpansion()
	expanded := archiveChat(i)
	require.Contains(t, expanded, "zebra detail")
	require.NotContains(t, expanded, "ctrl+o: details")
	require.Less(t, strings.Index(expanded, "zebra detail"), strings.Index(expanded, "old answer"))
	require.Less(t, strings.Index(expanded, "old answer"), strings.Index(expanded, "kept tail text"))

	// Anchors move with the expanded rows.
	i.mu.Lock()
	hist := i.chatArchive.hist
	i.mu.Unlock()
	arch := renderArchivedRows(tui.View{Theme: tui.Dark, ExpandAll: true}, hist, 0, 100)
	require.Contains(t, stripANSIBytes(arch.rows[messageRow(arch.anchors, 1)]), "old answer")

	i.toggleToolExpansion()
	assert.Equal(t, collapsed, archiveChat(i))
}

// The preview has no ctrl+o, so it shows reports in full.
func TestSearchReaderShowsReportsInFull(t *testing.T) {
	t.Setenv("ZUT_TOOL_ARG_WIDTH", "120")
	path, live := writeArchiveSession(t,
		[]string{archiveReport("zebra in the archive"), "old answer"},
		archiveReport("zebra in the live rows"))
	i := newArchiveInteractive(t)
	hydrateArchive(i, path, live)
	waitArchive(t, i, 0)
	i.openSearchReader(archiveItem(i), searchReaderTarget{terms: []string{"zebra"}, focus: -1})
	waitReader(t, i)

	text := readerText(i)
	assert.Contains(t, text, "zebra in the archive")
	assert.Contains(t, text, "zebra in the live rows")
	assert.NotContains(t, text, "ctrl+o: details")

	i.mu.Lock()
	defer i.mu.Unlock()
	r := i.searchReader
	require.Len(t, r.matches, 2)
	for _, match := range r.matches {
		row := messageRow(r.anchors, match)
		require.Less(t, row, len(r.rows))
		assert.Contains(t, stripANSIBytes(r.rows[row]), "subagent report")
	}
	assert.False(t, r.view.ExpandAll, "tool blocks in the preview stay collapsed")
}
