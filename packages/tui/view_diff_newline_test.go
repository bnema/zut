package tui

import (
	"slices"
	"strings"
	"testing"
)

const newlineDiff = "@@ -1,1 +1,1 @@\n-x\n\\ No newline at end of file\n+x\n"

func TestRenderMissingNewlineNote(t *testing.T) {
	const note = `\ No newline at end of file`
	v := &View{Theme: Dark}
	muted := "    " + Dark.FGColor(Dark.Muted, note)
	want := []string{"1 - x", note, "1 + x"}
	rows := v.renderUnifiedDiff(newlineDiff, 80, "a.go")
	if got := diffRows(rows); !slices.Equal(got, want) || rows[1] != muted {
		t.Fatalf("rows = %q", rows)
	}
	// The loop for diffs that follow other text styles it the same way.
	mixed := v.renderToolText("applied:\n--- a/a.go\n+++ b/a.go\n"+newlineDiff, 80, Dark.ToolOut, "", 1)
	if !slices.Contains(mixed, muted) {
		t.Fatalf("rows = %q", mixed)
	}
	if got := stripANSI(codeChangeStats(Dark, modeDiff, newlineDiff)); got != "+1 -1" {
		t.Fatalf("stats = %q", got)
	}

	narrow := v.renderUnifiedDiff(newlineDiff, 16, "a.go")
	for _, row := range narrow {
		if visibleWidth(row) > 16 {
			t.Fatalf("row too wide: %q", stripANSI(row))
		}
	}
	if len(narrow) <= 3 || !strings.Contains(strings.Join(diffRows(narrow), " "), note) {
		t.Fatalf("note not wrapped: %q", diffRows(narrow))
	}
}
