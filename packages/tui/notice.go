package tui

import "strings"

// NoticeKind distinguishes confirmations from errors in the notice slot.
type NoticeKind int

const (
	NoticeOK NoticeKind = iota
	NoticeError
)

// MaxNoticeRows caps the notice slot so a long provider error cannot push the
// input off screen. A capped notice ends with an ellipsis and reports the
// overflow so the caller can keep the full text readable elsewhere.
const MaxNoticeRows = 4

// Notice is a transient message rendered directly above the input.
type Notice struct {
	Kind  NoticeKind
	Text  string
	Faded bool // past its solid phase: drawn muted
}

const (
	okMarker    = "✓ "
	errorMarker = "✖ "
)

// LayoutNotice word-wraps the notice under a "✓ " or "✖ " marker, sanitizes
// it for the terminal, and caps it at MaxNoticeRows. overflow reports that
// rows were hidden.
func LayoutNotice(th Theme, n Notice, cols int) (rows []string, overflow bool) {
	if n.Text == "" {
		return nil, false
	}
	marker, color := okMarker, th.Tool
	if n.Kind == NoticeError {
		marker, color = errorMarker, th.Error
	}
	if n.Faded {
		color = th.Muted
	}
	plain, overflow := markedRows(n.Text, chromePad, marker, cols, MaxNoticeRows)
	return colorRows(th, color, plain), overflow
}

// ErrorRows renders a complete error under a "✖ " marker, wrapped to cols,
// for surfaces that must show every line (the scrolling chat).
func ErrorRows(th Theme, text string, cols int) []string {
	plain, _ := markedRows(text, "", errorMarker, cols, 0)
	return colorRows(th, th.Error, plain)
}

func colorRows(th Theme, color TerminalColor, plain []string) []string {
	out := make([]string, len(plain))
	for idx, line := range plain {
		out[idx] = th.FGColor(color, line)
	}
	return out
}

// markedRows wraps sanitized text to cols cells: the first row starts with
// inset+marker, continuation rows align under the text. With limit > 0 it
// stops after limit rows, appends " …" to the last one, and reports overflow;
// layout work stays bounded by the visible rows, not the payload size.
func markedRows(text, inset, marker string, cols, limit int) (rows []string, overflow bool) {
	reserve := 0
	if limit > 0 {
		reserve = 2 // room for the overflow ellipsis
	}
	if cols > 0 && cols-visibleWidth(inset+marker)-reserve < 2 {
		// Too narrow for the prefix and a wide rune: drop the prefix so
		// the text keeps the space.
		inset, marker = "", ""
	}
	wrapWidth := cols - visibleWidth(inset+marker) - reserve
	if cols <= 0 {
		wrapWidth = 0 // no width known: one row per paragraph
	} else if wrapWidth < 1 {
		wrapWidth = 1
	}
	if limit > 0 {
		// A row never holds fewer than one rune once wrapping is greedy, so
		// this prefix always yields more than limit rows when the full text
		// does. Cutting it may report overflow for space-padded text that
		// would have fit; callers then show the full text once more.
		budget, seen := (limit+1)*(max(wrapWidth, cols)+1)*2, 0
		for idx := range text {
			if seen == budget {
				text, overflow = text[:idx], true
				break
			}
			seen++
		}
	}
	indent := inset + strings.Repeat(" ", visibleWidth(marker))
	for _, paragraph := range splitLines(sanitizeText(text, terminalTabStop)) {
		for _, line := range wrapLine(paragraph, wrapWidth, "") {
			prefix := indent
			if len(rows) == 0 {
				prefix = inset + marker
			}
			row := prefix + line
			if cols > 0 && visibleWidth(row) > cols {
				// Only a terminal narrower than the marker gets here; the
				// clipped text must still count as hidden.
				row, overflow = truncateToWidth(row, cols), overflow || limit > 0
			}
			rows = append(rows, row)
			if limit > 0 && len(rows) > limit {
				rows = rows[:limit]
				rows[limit-1] = withEllipsis(rows[limit-1], cols)
				return rows, true
			}
		}
	}
	if overflow && len(rows) > 0 {
		rows[len(rows)-1] = withEllipsis(rows[len(rows)-1], cols)
	}
	return rows, overflow
}

// withEllipsis ends row with " …", clipping the row so the result fits in
// cols cells (no limit when cols <= 0). Below three cells only "…" fits.
func withEllipsis(row string, cols int) string {
	row = strings.TrimRight(row, " ") + " …"
	if cols <= 0 || visibleWidth(row) <= cols {
		return row
	}
	if cols < 3 {
		return "…"
	}
	return truncateToWidth(strings.TrimSuffix(row, " …"), cols-2) + " …"
}
