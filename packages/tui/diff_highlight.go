package tui

import (
	"strings"
	"unicode/utf8"

	"github.com/bnema/zut/packages/core"
)

// diffRow is what highlightDiff prepared for one diff line.
type diffRow struct {
	code   string // sanitized code, "" if not prepared
	styled string // highlighted code, "" for a plain row
}

// highlightDiff highlights the rows of a context diff one hunk side at a time,
// so that block comments and raw strings keep their state across rows: "-"
// rows come from the old side, "+" and context rows from the new one. The
// result is aligned with lines.
// sourcePath selects the language until a file header names another file.
func (v *View) highlightDiff(lines []string, sourcePath string) []diffRow {
	out := make([]diffRow, len(lines))
	lang := LanguageFromPath(sourcePath)
	var scanner core.DiffScanner
	var oldSide, newSide []int
	deleted := false
	flush := func() {
		// Without "-" rows nothing reads the old side.
		if deleted {
			v.highlightDiffSide(out, lines, oldSide, lang, '-')
		}
		v.highlightDiffSide(out, lines, newSide, lang, 0)
		oldSide, newSide, deleted = oldSide[:0], newSide[:0], false
	}
	for i, l := range lines {
		switch line := scanner.Scan(l); line.Kind {
		case core.DiffContext:
			oldSide, newSide = append(oldSide, i), append(newSide, i)
		case core.DiffDelete:
			oldSide, deleted = append(oldSide, i), true
		case core.DiffAdd:
			newSide = append(newSide, i)
		case core.DiffNote:
		default:
			flush()
			if line.Path != "" {
				lang = LanguageFromPath(line.Path)
			}
		}
	}
	flush()
	return out
}

// highlightDiffSide highlights the rows of one hunk side as a single block and
// stores the lines in out, only for rows marked only unless it is 0. Sides
// past the written-file highlighting limits stay plain.
func (v *View) highlightDiffSide(out []diffRow, lines []string, rows []int, lang string, only byte) {
	if lang == "" || len(rows) == 0 || len(rows) > addedFileHighlightMaxLines {
		return
	}
	code := make([]string, len(rows))
	size := -1 // newlines only separate rows
	for j, i := range rows {
		if out[i].code == "" {
			out[i].code = sanitizeLine(lines[i][1:], codeTabStop)
		}
		code[j] = out[i].code
		if size += len(code[j]) + 1; size > addedFileHighlightMaxBytes {
			return
		}
	}
	// Highlighters trim trailing blank lines, which need no color anyway.
	for len(code) > 0 && code[len(code)-1] == "" {
		code = code[:len(code)-1]
	}
	if len(code) == 0 {
		return
	}
	highlighted := v.Theme.HighlightCode(strings.Join(code, "\n"), lang)
	if len(highlighted) != len(code) {
		return
	}
	for j, line := range highlighted {
		if i := rows[j]; only == 0 || lines[i][0] == only {
			out[i].styled = line
		}
	}
}

// splitStyled cuts a highlighted line where its plain text was wrapped into
// chunks. Each piece reopens the style in effect at its start and closes it at
// its end. It returns nil when the highlighted text is not the chunks' text.
func splitStyled(styled string, chunks []string) []string {
	pieces := make([]string, len(chunks))
	active := ""
	at := 0
	escapes := func() {
		for at < len(styled) && styled[at] == 0x1b {
			end := skipEscapeSequence(styled, at)
			if seq := styled[at:end]; seq == reset || seq == "\x1b[m" {
				active = ""
			} else {
				active += seq
			}
			at = end
		}
	}
	for n, chunk := range chunks {
		open, start := active, at
		escapes()
		for chunk != "" {
			_, size := utf8.DecodeRuneInString(chunk)
			if !strings.HasPrefix(styled[at:], chunk[:size]) {
				return nil
			}
			chunk = chunk[size:]
			at += size
			escapes()
		}
		closing := ""
		if active != "" {
			closing = reset
		}
		pieces[n] = open + styled[start:at] + closing
	}
	if at != len(styled) {
		return nil
	}
	return pieces
}
