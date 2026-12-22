package core

import (
	"math"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestDiffScannerRejectsBadRanges(t *testing.T) {
	huge := strconv.Itoa(math.MaxInt)
	for _, header := range []string{
		"@@ -1,-1 +1 @@", "@@ -1,x +1 @@", "@@ -1, +1 @@", "@@ -1 +1,99999999999999999999 @@",
		"@@ -99999999999999999999 +1 @@", "@@ -" + huge + " +1 @@", "@@ -1 +2," + huge + " @@",
	} {
		var scanner DiffScanner
		if got := scanner.Scan(header); got.Kind != DiffText {
			t.Errorf("%q: kind = %v", header, got.Kind)
		}
	}
	var scanner DiffScanner
	if got := scanner.Scan("@@ -" + strconv.Itoa(math.MaxInt-1) + " +1 @@"); got.Kind != DiffHunk {
		t.Errorf("largest range: kind = %v", got.Kind)
	}
}

func FuzzDiffScanner(f *testing.F) {
	f.Add("--- a/x\n+++ b/x\n@@ -1 +1 @@\n-a\n" + DiffNoNewline + "\n+b")
	f.Add("@@ -9223372036854775807,2 +-1 @@\n x\n...")
	f.Fuzz(func(t *testing.T, text string) {
		var scanner DiffScanner
		for _, line := range strings.Split(text, "\n") {
			got := scanner.Scan(line)
			if got.OldStart < 0 || got.NewStart < 0 || scanner.oldLeft < 0 || scanner.newLeft < 0 {
				t.Fatalf("%q: %+v, %+v", line, got, scanner)
			}
		}
	})
}

func TestDiffScanner(t *testing.T) {
	for _, tc := range []struct {
		name  string
		diff  string
		kinds []DiffLineKind
		paths string
	}{
		{"two files", "--- a/x.go\n+++ b/x.go\n@@ -1 +1 @@\n-a\n+b\n--- a/d/y.py\n+++ b/d/y.py\n@@ -1,1 +1,1 @@\n-c\n+d",
			[]DiffLineKind{DiffOldFile, DiffNewFile, DiffHunk, DiffDelete, DiffAdd, DiffOldFile, DiffNewFile, DiffHunk, DiffDelete, DiffAdd}, "x.go,d/y.py"},
		{"marker lookalikes are rows", "@@ -1,2 +1,2 @@\n--- foo\n+++ foo\n x",
			[]DiffLineKind{DiffHunk, DiffDelete, DiffAdd, DiffContext}, ""},
		{"note counts as no row", "@@ -1 +1 @@\n-a\n\\ No newline at end of file\n+b\n\\ No newline at end of file",
			[]DiffLineKind{DiffHunk, DiffDelete, DiffNote, DiffAdd, DiffNote}, ""},
		{"legacy header", "--- x\n+++ x\n@@ -1 +1 @@\n-a\n+b",
			[]DiffLineKind{DiffOldFile, DiffNewFile, DiffHunk, DiffDelete, DiffAdd}, ""},
		{"headerless legacy body", "--- x\n+++ x\n-a\n...\n--- sql\n+++ i",
			[]DiffLineKind{DiffOldFile, DiffNewFile, DiffDelete, DiffSeparator, DiffDelete, DiffAdd}, ""},
		{"cut after a hunk", "@@ -1 +1 @@\n-a\n+b\n--\n... [truncated at 9 bytes]",
			[]DiffLineKind{DiffHunk, DiffDelete, DiffAdd, DiffText, DiffText}, ""},
		{"backslash text is not a note", "\\ x\n\\begin{x}\n- item",
			[]DiffLineKind{DiffText, DiffText, DiffDelete}, ""},
		{"continuation after a list item is not a note", "- item\n\\ continuation",
			[]DiffLineKind{DiffDelete, DiffText}, ""},
		{"a note must follow a row", "@@ -1 +1 @@\n-a\n+b\n\n\\ No newline at end of file",
			[]DiffLineKind{DiffHunk, DiffDelete, DiffAdd, DiffText, DiffText}, ""},
		{"an exhausted side ends the hunk", "@@ -1,0 +1,2 @@\n+a\n-b\n+c\n--- a/y\n+++ b/y",
			[]DiffLineKind{DiffHunk, DiffAdd, DiffText, DiffText, DiffOldFile, DiffNewFile}, "y"},
		{"context needs both sides", "@@ -1,0 +1,2 @@\n x", []DiffLineKind{DiffHunk, DiffText}, ""},
		{"rows after a bad header are not counted", "@@ -1,-1 +1 @@\n-a\n--- a/y\n+++ b/y\n@@ -1 +1 @@\n-c",
			[]DiffLineKind{DiffText, DiffText, DiffOldFile, DiffNewFile, DiffHunk, DiffDelete}, "y"},
		{"cut hunk header", "@@ -4\n@@ -a +1 @@", []DiffLineKind{DiffText, DiffText}, ""},
	} {
		var scanner DiffScanner
		var kinds []DiffLineKind
		var paths []string
		for _, line := range strings.Split(tc.diff, "\n") {
			got := scanner.Scan(line)
			kinds = append(kinds, got.Kind)
			if got.Path != "" {
				paths = append(paths, got.Path)
			}
		}
		if !slices.Equal(kinds, tc.kinds) || strings.Join(paths, ",") != tc.paths {
			t.Errorf("%s: kinds = %v paths = %q", tc.name, kinds, paths)
		}
	}
}
