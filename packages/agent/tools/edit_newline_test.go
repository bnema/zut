package tools

import (
	"strings"
	"testing"
)

// The expected diffs match "git diff --no-index", except that hunk headers
// always carry both counts.
func TestUnifiedDiffMarksMissingFinalNewline(t *testing.T) {
	for _, tc := range []struct{ before, after, want string }{
		{"x\n", "x\ny", "@@ -1,1 +1,2 @@\n x\n+y\n\\ No newline at end of file\n"},
		{"x", "x\n", "@@ -1,1 +1,1 @@\n-x\n\\ No newline at end of file\n+x\n"},
		{"x\n", "x", "@@ -1,1 +1,1 @@\n-x\n+x\n\\ No newline at end of file\n"},
		{"x", "x\ny", "@@ -1,1 +1,2 @@\n-x\n\\ No newline at end of file\n+x\n+y\n\\ No newline at end of file\n"},
		{"a\nz", "b\nz", "@@ -1,2 +1,2 @@\n-a\n+b\n z\n\\ No newline at end of file\n"},
		{"a", "b", "@@ -1,1 +1,1 @@\n-a\n\\ No newline at end of file\n+b\n\\ No newline at end of file\n"},
		{"", "x", "@@ -0,0 +1,1 @@\n+x\n\\ No newline at end of file\n"},
		{"x", "", "@@ -1,1 +0,0 @@\n-x\n\\ No newline at end of file\n"},
		{"x\n", "", "@@ -1,1 +0,0 @@\n-x\n"},
		{"", "\n", "@@ -0,0 +1,1 @@\n+\n"},
		{"x\n", "x\n\n", "@@ -1,1 +1,2 @@\n x\n+\n"},
		{"a\nx\nx", "a\nx\n", "@@ -1,3 +1,2 @@\n a\n x\n-x\n\\ No newline at end of file\n"},
	} {
		got := unifiedDiff("", tc.before, tc.after)
		if got != tc.want {
			t.Errorf("%q to %q: got %q, want %q", tc.before, tc.after, got, tc.want)
		}
		rows := map[byte]int{}
		for _, line := range strings.Split(got, "\n") {
			if line != "" {
				rows[line[0]]++
			}
		}
		if added, removed := countLineChanges(tc.before, tc.after); added != rows['+'] || removed != rows['-'] {
			t.Errorf("%q to %q: counts = +%d -%d for %q", tc.before, tc.after, added, removed, got)
		}
	}
}

// Past the comparison bound the whole middle is replaced, but a shared ending
// stays context.
func TestUnifiedDiffFinalNewlineBeyondComparisonBound(t *testing.T) {
	a := strings.Repeat("a\n", 2100) + "end"
	b := strings.Repeat("b\n", 2100) + "end"
	const tail = "+b\n end\n\\ No newline at end of file\n"
	if got := unifiedDiff("", a, b); !strings.HasSuffix(got, tail) {
		t.Fatalf("diff ends with %q", got[max(0, len(got)-80):])
	}
	if added, removed := countLineChanges(a, b+"\n"); added != 2101 || removed != 2101 {
		t.Fatalf("counts = +%d -%d", added, removed)
	}
}
