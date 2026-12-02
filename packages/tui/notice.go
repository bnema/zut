package tui

// NoticeKind distinguishes confirmations from errors in the notice slot.
type NoticeKind int

const (
	NoticeOK NoticeKind = iota
	NoticeError
)

// MaxNoticeRows caps the notice slot so a long provider error cannot push the
// input off screen. A capped notice ends with an ellipsis; callers keep the
// full text reachable elsewhere (see NoticeOverflows).
const MaxNoticeRows = 4

// Notice is a transient message rendered directly above the input.
type Notice struct {
	Kind  NoticeKind
	Text  string
	Faded bool // past its solid phase: drawn muted
}

// NoticeOverflows reports whether RenderNotice would hide rows of n at cols.
func NoticeOverflows(n Notice, cols int) bool {
	return len(noticeRows(n, cols)) > MaxNoticeRows
}

// RenderNotice word-wraps the notice under a "✓ " or "✖ " marker, sanitizes
// it for the terminal, and caps it at MaxNoticeRows.
func RenderNotice(th Theme, n Notice, cols int) []string {
	if n.Text == "" {
		return nil
	}
	color := th.Tool
	if n.Kind == NoticeError {
		color = th.Error
	}
	if n.Faded {
		color = th.Muted
	}
	plain := noticeRows(n, cols)
	if len(plain) > MaxNoticeRows {
		plain = plain[:MaxNoticeRows]
		plain[MaxNoticeRows-1] += " …"
	}
	out := make([]string, len(plain))
	for idx, line := range plain {
		out[idx] = th.FGColor(color, truncateToWidth(line, cols))
	}
	return out
}

func noticeRows(n Notice, cols int) []string {
	marker := "✓ "
	if n.Kind == NoticeError {
		marker = "✖ "
	}
	const indent = "  "
	// Reserve two cells so the overflow ellipsis always fits.
	wrapWidth := cols - visibleWidth(chromePad+marker) - 2
	if wrapWidth < 8 {
		wrapWidth = 8
	}
	var plain []string
	for _, paragraph := range splitLines(sanitizeText(n.Text, terminalTabStop)) {
		for _, line := range wrapLine(paragraph, wrapWidth, "") {
			prefix := indent
			if len(plain) == 0 {
				prefix = marker
			}
			plain = append(plain, chromePad+prefix+line)
		}
	}
	return plain
}
