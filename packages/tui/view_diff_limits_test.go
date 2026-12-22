package tui

import (
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestHighlightCacheStaysWithinItsByteBudget(t *testing.T) {
	entry := func(c *highlightResultCache, src string) {
		c.store("s", "go", src, []string{strings.Repeat("o", 40)})
	}
	size := len((&highlightResultCache{}).key("s", "go", "a")) + 40
	c := &highlightResultCache{max: 512, maxBytes: 2 * size}
	has := func(src string) bool { _, ok := c.lookup("s", "go", src); return ok }
	entry(c, "a")
	entry(c, "b")
	entry(c, "b") // A replaced entry is not counted twice.
	if !has("a") || !has("b") || c.bytes != 2*size {
		t.Fatalf("bytes = %d, want %d", c.bytes, 2*size)
	}
	entry(c, "c")
	if has("a") || !has("b") || !has("c") || c.bytes != 2*size {
		t.Fatalf("oldest entry not evicted: bytes = %d", c.bytes)
	}
	// An entry over the budget is not stored and evicts nothing.
	entry(c, strings.Repeat("x", 2*size))
	if len(c.data) != 2 || len(c.order) != 2 || c.bytes != 2*size {
		t.Fatalf("entries = %d, bytes = %d", len(c.data), c.bytes)
	}
	// The count limit releases bytes too.
	c = &highlightResultCache{max: 2, maxBytes: 100 * size}
	entry(c, "a")
	entry(c, "b")
	entry(c, "c")
	if c.bytes != len(c.order)*size || len(c.data) != len(c.order) {
		t.Fatalf("entries = %d, bytes = %d", len(c.data), c.bytes)
	}
}

// Both sides of the largest highlighted hunk fit the budget, even in true
// color, so laying it out again does not highlight them again. The size is
// scaled up from a sample: highlighting the largest hunk is slow under -race.
func TestLargestDiffHunkFitsHighlightCache(t *testing.T) {
	previous := highlightCache
	highlightCache = newHighlightCache()
	t.Cleanup(func() { highlightCache = previous })
	const n = 100
	line := strings.Repeat("1+", 40) // one color change per byte
	diff := "@@ -1," + strconv.Itoa(n) + " +1," + strconv.Itoa(n) + " @@\n" +
		strings.Repeat("-"+line+"\n", n) + strings.Repeat("+"+line+"\n", n-1) + "+y\n"
	th := Dark
	th.Terminal.Depth = ColorDepthTrueColor
	(&View{Theme: th}).highlightDiff(strings.Split(diff, "\n"), "a.go")
	if len(highlightCache.data) != 2 {
		t.Fatalf("entries = %d, want one per side", len(highlightCache.data))
	}
	source := 2 * n * (len(line) + 1)
	if largest := highlightCache.bytes * 2 * addedFileHighlightMaxBytes / source; largest > highlightCacheBytes {
		t.Fatalf("largest hunk takes %d bytes, budget is %d", largest, highlightCacheBytes)
	} else {
		t.Logf("largest hunk takes about %d MiB", largest>>20)
	}
}

func TestSplitStyledRejectsMismatch(t *testing.T) {
	const red = "\x1b[31m"
	if got := splitStyled(red+"abcd"+reset, []string{"ab", "cd"}); !slices.Equal(got, []string{red + "ab" + reset, red + "cd" + reset}) {
		t.Fatalf("pieces = %q", got)
	}
	v := &View{Theme: Dark}
	want := v.renderDiffRow("+abcd", 80, Dark.Tool, 1, '+', diffRow{})
	for _, styled := range []string{red + "abXd" + reset, red + "abc" + reset, red + "abcdTAIL" + reset} {
		if got := splitStyled(styled, []string{"ab", "cd"}); got != nil {
			t.Errorf("%q: pieces = %q", styled, got)
		}
		if got := v.renderDiffRow("+abcd", 80, Dark.Tool, 1, '+', diffRow{styled: styled}); !slices.Equal(got, want) {
			t.Errorf("%q: row = %q, want plain", styled, got)
		}
	}
}

func TestDiffSideLimits(t *testing.T) {
	v := &View{Theme: Dark}
	highlighted := func(rows []string) bool {
		return v.highlightDiff(append([]string{"@@ -0,0 +1," + strconv.Itoa(len(rows)) + " @@"}, rows...), "a.go")[1].styled != ""
	}
	rows := slices.Repeat([]string{"+x"}, addedFileHighlightMaxLines)
	if !highlighted(rows) {
		t.Error("plain at the line limit")
	}
	// Trailing blank rows count, as in written files.
	if highlighted(append(rows, "+")) {
		t.Error("highlighted past the line limit")
	}
	// Two rows and the one newline between them.
	long := "+" + strings.Repeat("x", addedFileHighlightMaxBytes-2)
	if !highlighted([]string{long, "+y"}) {
		t.Error("plain at the byte limit")
	}
	if highlighted([]string{long, "+yz"}) {
		t.Error("highlighted past the byte limit")
	}
}
