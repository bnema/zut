package modes

import (
	"strings"
	"testing"

	"github.com/bnema/zut/packages/agent/session"
	"github.com/mattn/go-runewidth"
	"github.com/stretchr/testify/require"
)

// A warning wraps to the current width, also after a resize, without losing
// text; other notes keep their single row.
func TestWarnNoteWrapsToCurrentWidth(t *testing.T) {
	const head = "sub-agent 01234567 from the previous directory failed: "
	for name, text := range map[string]string{
		"long":       head + "audit the parser and report every place where input is not checked END",
		"multi-line": head + "first line\nsecond line that is long enough to need wrapping at forty columns END",
		"wide":       head + strings.Repeat("界面", 40) + " END",
	} {
		t.Run(name, func(t *testing.T) {
			i := NewInteractive(InteractiveConfig{})
			i.applyNoteLocked(session.Note{Level: "warn", Text: text})
			i.extNotes = append(i.extNotes, "  untouched")
			compact := func(s string) string { return strings.Join(strings.Fields(s), "") }
			for _, cols := range []int{80, 40, 80} {
				var rows []string
				for _, row := range i.cachedChatLocked(cols) {
					rows = append(rows, stripANSIBytes(row))
				}
				require.Contains(t, rows, "  untouched")
				start := -1
				for n, row := range rows {
					if strings.HasPrefix(row, "  sub-agent") {
						start = n
					}
				}
				require.GreaterOrEqual(t, start, 0, rows)
				end := start
				for end < len(rows) && rows[end] != "  untouched" {
					require.True(t, strings.HasPrefix(rows[end], "  "), "continuation rows stay indented: %q", rows[end])
					require.LessOrEqual(t, runewidth.StringWidth(rows[end]), cols, "%d cols: %q", cols, rows[end])
					require.NotContains(t, rows[end], "\n")
					end++
				}
				// Wrapping only adds breaks: no text is clipped.
				require.Equal(t, compact(text), compact(strings.Join(rows[start:end], "")), "%d cols", cols)
				if name == "multi-line" {
					require.Contains(t, strings.Join(rows, "\n"), "\n  second line")
				}
			}
		})
	}
}

// A failure note stays on screen when a later success note replaces the status
// line, and carries no escape sequence from its untrusted text.
func TestFailedNoteSurvivesLaterNote(t *testing.T) {
	i := &Interactive{}
	i.applyNoteLocked(session.Note{Level: "warn", Text: "sub-agent one failed: \x1b[31maudit\x1b]0;owned\a"})
	i.applyNoteLocked(session.Note{Level: "info", Text: "sub-agent two completed"})
	require.Len(t, i.extNotes, 1)
	require.Contains(t, i.extNotes[0], "sub-agent one failed: audit")
	require.NotContains(t, i.extNotes[0], "[31m")
	require.NotContains(t, i.extNotes[0], "owned")
	require.Equal(t, "sub-agent two completed", i.statusOK)
}
