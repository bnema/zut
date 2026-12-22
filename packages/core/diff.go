package core

import (
	"math"
	"strconv"
	"strings"
)

// DiffLineKind classifies one line of the context diffs that tools emit.
type DiffLineKind int

const (
	DiffText      DiffLineKind = iota // not part of the format, such as a truncation notice
	DiffOldFile                       // "--- " file header
	DiffNewFile                       // "+++ " file header
	DiffHunk                          // "@@ -a,b +c,d @@"
	DiffContext                       // unchanged row
	DiffDelete                        // removed row
	DiffAdd                           // added row
	DiffNote                          // DiffNoNewline, about the row above; counts as no row
	DiffSeparator                     // "..." between legacy or bounded hunks
)

// DiffNoNewline follows a row whose line has no final newline, as in git.
const DiffNoNewline = `\ No newline at end of file`

// DiffLine is one classified diff line.
type DiffLine struct {
	Kind DiffLineKind
	// Path names the file whose hunks follow. It is set on the DiffNewFile
	// line that completes a "--- a/<path>", "+++ b/<path>" header.
	Path string
	// OldStart and NewStart are a hunk header's first line numbers.
	OldStart, NewStart int
}

// DiffScanner classifies a diff line by line. The row counts announced by
// each hunk header decide whether "--- x" is a deleted line or a file header.
// A row that its side has no room for ends the hunk. A header whose ranges
// cannot be read is text, and so are the rows up to the next header, since
// nothing says how many there are. The zero value is ready to use.
type DiffScanner struct {
	oldLeft, newLeft int
	sawHunk, sawRow  bool
	afterRow         bool // the previous line was a row
	oldPath          string
}

// Scan classifies the next line, given without its newline.
func (s *DiffScanner) Scan(line string) DiffLine {
	oldPath, afterRow := s.oldPath, s.afterRow
	s.oldPath, s.afterRow = "", false // Only the next line can use either.
	if afterRow && line == DiffNoNewline {
		return DiffLine{Kind: DiffNote}
	}
	if s.oldLeft > 0 || s.newLeft > 0 {
		kind := diffRowKind(line)
		fits := kind != DiffText && (kind == DiffAdd || s.oldLeft > 0) && (kind == DiffDelete || s.newLeft > 0)
		if fits {
			if kind != DiffAdd {
				s.oldLeft--
			}
			if kind != DiffDelete {
				s.newLeft--
			}
			s.sawRow, s.afterRow = true, true
			return DiffLine{Kind: kind}
		}
		if line == "" {
			return DiffLine{Kind: DiffText}
		}
		s.oldLeft, s.newLeft = 0, 0 // The hunk was cut short.
	}
	if strings.HasPrefix(line, "@@") {
		oldStart, oldCount, newStart, newCount, ok := parseDiffHunk(line)
		if !ok {
			s.sawHunk = true
			return DiffLine{Kind: DiffText}
		}
		s.oldLeft, s.newLeft = oldCount, newCount
		s.sawHunk = true
		return DiffLine{Kind: DiffHunk, OldStart: oldStart, NewStart: newStart}
	}
	if line == "..." {
		return DiffLine{Kind: DiffSeparator}
	}
	// Without hunk headers (old sessions) only leading lines are headers.
	if s.sawHunk || !s.sawRow {
		if name, ok := strings.CutPrefix(line, "--- "); ok {
			if path, ok := strings.CutPrefix(name, "a/"); ok {
				s.oldPath = path
			}
			return DiffLine{Kind: DiffOldFile}
		}
		if name, ok := strings.CutPrefix(line, "+++ "); ok {
			header := DiffLine{Kind: DiffNewFile}
			if path, ok := strings.CutPrefix(name, "b/"); ok && path == oldPath {
				header.Path = path
			}
			return header
		}
	}
	// Every row of a diff with hunk headers is inside a hunk.
	if s.sawHunk {
		return DiffLine{Kind: DiffText}
	}
	kind := diffRowKind(line)
	s.afterRow = kind != DiffText
	s.sawRow = s.sawRow || s.afterRow
	return DiffLine{Kind: kind}
}

func diffRowKind(line string) DiffLineKind {
	if line != "" {
		switch line[0] {
		case ' ':
			return DiffContext
		case '-':
			return DiffDelete
		case '+':
			return DiffAdd
		}
	}
	return DiffText
}

// parseDiffHunk reads "@@ -a[,b] +c[,d] @@". An omitted count is 1, and a
// start of 0 is git's form for an empty side at the top of a file. ok is
// false for a range that is not two non-negative numbers whose sum fits an
// int, so that line numbers counted from it cannot overflow.
func parseDiffHunk(line string) (oldStart, oldCount, newStart, newCount int, ok bool) {
	fields := strings.Fields(strings.TrimPrefix(line, "@@"))
	if len(fields) < 2 {
		return 0, 0, 0, 0, false
	}
	side := func(field, sign string) (start, count int, ok bool) {
		field, ok = strings.CutPrefix(field, sign)
		first, rest, counted := strings.Cut(field, ",")
		start, err := strconv.Atoi(first)
		ok = ok && err == nil && start >= 0
		count = 1
		if counted {
			count, err = strconv.Atoi(rest)
			ok = ok && err == nil && count >= 0
		}
		return start, count, ok && count <= math.MaxInt-start
	}
	oldStart, oldCount, oldOK := side(fields[0], "-")
	newStart, newCount, newOK := side(fields[1], "+")
	return oldStart, oldCount, newStart, newCount, oldOK && newOK
}
