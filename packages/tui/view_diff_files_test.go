package tui

import (
	"slices"
	"strings"
	"testing"

	"github.com/bnema/zut/packages/provider"
)

const twoFileDiff = "--- a/q.sql\n+++ b/q.sql\n@@ -10,2 +10,2 @@\n--- foo\n+++ foo\n x\n@@ -30 +30 @@\n-y\n+z\n" +
	"--- a/pkg/m.go\n+++ b/pkg/m.go\n@@ -1 +1 @@\n-var a = 1\n+var a = 2\n"

func diffRows(rows []string) []string {
	out := make([]string, len(rows))
	for i, row := range rows {
		out[i] = strings.TrimSpace(stripANSI(row))
	}
	return out
}

func TestRenderMultiFileDiff(t *testing.T) {
	v := &View{Theme: Dark}
	rows := v.renderUnifiedDiff(twoFileDiff, 80, "src")
	want := []string{"q.sql", "10 - -- foo", "10 + ++ foo", "11   x", "⋮", "30 - y", "30 + z", "pkg/m.go", "1 - var a = 1", "1 + var a = 2"}
	if got := diffRows(rows); !slices.Equal(got, want) {
		t.Fatalf("rows = %q", got)
	}
	if rows[0] != "    "+Dark.FGColor(Dark.Muted, "q.sql") {
		t.Fatalf("path row not muted: %q", rows[0])
	}
	// Each file is highlighted by its own path, not by the call's.
	if wantRow := v.renderDiffRow("+var a = 2", 80, Dark.Tool, 1, '+', diffRow{styled: Dark.HighlightCode("var a = 2", "go")[0]})[0]; rows[len(rows)-1] != wantRow {
		t.Fatalf("row = %q, want %q", rows[len(rows)-1], wantRow)
	}
	if !looksLikeUnifiedDiff(twoFileDiff) {
		t.Fatal("rejected multi-file diff")
	}
	if got := stripANSI(codeChangeStats(Dark, modeDiff, twoFileDiff)); got != "+3 -3" {
		t.Fatalf("stats = %q", got)
	}
}

func TestRenderCutMultiFileDiff(t *testing.T) {
	const head = "--- a/x\n+++ b/x\n@@ -1 +1 @@\n-a\n+b\n"
	const notice = "\n... [truncated at 9 bytes]"
	v := &View{Theme: Dark}
	for _, cut := range []string{"-", "--", "---", "--- a/y", "--- a/y\n++", "--- a/y\n+++ b/y", "--- a/y\n+++ b/y\n@@ -1", "...", `\`, `\ No new`} {
		text := head + cut + notice
		if !looksLikeUnifiedDiff(text) {
			t.Errorf("%q: rejected", cut)
		}
		if got := stripANSI(codeChangeStats(Dark, modeDiff, text)); got != "+1 -1" {
			t.Errorf("%q: stats = %q", cut, got)
		}
		if got := diffRows(v.renderUnifiedDiff(text, 80, "")); !slices.Equal(got[:3], []string{"x", "1 - a", "1 + b"}) {
			t.Errorf("%q: rows = %q", cut, got)
		}
	}
}

// Output bounds may cut a diff at any byte.
func TestEveryCutOfADiffStaysADiff(t *testing.T) {
	const diff = "--- a/x.go\n+++ b/x.go\n@@ -1 +1 @@\n-a\n\\ No newline at end of file\n+b\n" +
		"--- a/y.go\n+++ b/y.go\n@@ -1,2 +1,2 @@\n c\n-d\n+e\n"
	v := &View{Theme: Dark}
	for n := strings.Index(diff, "-a") + 1; n <= len(diff); n++ {
		for _, text := range []string{diff[:n], diff[:n] + "\n... [truncated at 9 bytes]"} {
			if !looksLikeUnifiedDiff(text) {
				t.Errorf("rejected %q", text)
			}
			v.renderUnifiedDiff(text, 80, "")
			v.renderToolText("applied:\n"+text, 80, Dark.ToolOut, "", 1)
		}
	}
}

func TestMarkdownContinuationIsNotADiff(t *testing.T) {
	for _, text := range []string{"- item\n\\ continuation", "- item\n@\nmore", "- item\n\\ No\nmore", "- item\n\n\\ No"} {
		if looksLikeUnifiedDiff(text) {
			t.Errorf("accepted %q", text)
		}
	}
}

func FuzzLooksLikeUnifiedDiff(f *testing.F) {
	f.Add(twoFileDiff)
	f.Add("@@ -1,9 +1 @@\n-a\n\\ No new\n... [truncated at 9 bytes]")
	f.Fuzz(func(t *testing.T, text string) {
		looksLikeUnifiedDiff(text)
		(&View{Theme: Dark}).renderUnifiedDiff(text, 30, "a.go")
	})
}

func TestDiffPathRowFitsNarrowWidth(t *testing.T) {
	v := &View{Theme: Dark}
	diff := "--- a/very/long/directory/界界界界/name.go\n+++ b/very/long/directory/界界界界/name.go\n@@ -1 +1 @@\n-a\n+b\n"
	for _, width := range []int{1, 7, 20} {
		row := v.renderUnifiedDiff(diff, width, "")[0]
		if got := visibleWidth(row); got > max(width, 5) {
			t.Fatalf("width %d: row is %d cells: %q", width, got, stripANSI(row))
		}
	}
	// The file name survives the cut.
	if got := stripANSI(v.renderUnifiedDiff(diff, 20, "")[0]); !strings.HasSuffix(got, "name.go") || !strings.Contains(got, "...") {
		t.Fatalf("row = %q", got)
	}
}

func TestPrefixedDiffKeepsFileBoundaries(t *testing.T) {
	v := &View{Theme: Dark}
	got := diffRows(v.renderToolText("applied:\n"+twoFileDiff, 80, Dark.ToolOut, "", 1))
	for _, want := range []string{"q.sql", "pkg/m.go", "10 - -- foo", "1 + var a = 2"} {
		if !slices.Contains(got, want) {
			t.Fatalf("missing %q in %q", want, got)
		}
	}
}

func TestCodemodeStepShowsFileBoundaries(t *testing.T) {
	v := &View{Theme: Dark}
	activity := &provider.ToolActivity{Steps: []provider.ToolStep{{Name: "ast", Target: "old($A)", Files: 2, Added: 3, Removed: 3, Diff: twoFileDiff}}}
	got := diffRows(v.codemodeSteps(activity, 80, true))
	if !strings.Contains(got[0], "+3 -3") || !slices.Contains(got, "q.sql") || !slices.Contains(got, "pkg/m.go") || !slices.Contains(got, "1 + var a = 2") {
		t.Fatalf("rows = %q", got)
	}
}
