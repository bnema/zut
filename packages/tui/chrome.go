package tui

import "strings"

// chromePad is the left inset shared by every chrome row, matching the
// conversation column ("  you" / "  zut").
const chromePad = "  "

// ChromeGroup is a run of pre-styled items joined by single spaces.
type ChromeGroup []string

// ChromeRow is one logical chrome line. Left groups start at the inset and
// right groups end at the terminal edge. Groups are separated by a muted
// " · ". When both sides do not fit on one line, the row wraps item by item:
// left groups first, then right groups, each line left-aligned.
type ChromeRow struct {
	Left, Right []ChromeGroup
}

// Render lays the row out for cols cells. An empty row renders no lines.
func (r ChromeRow) Render(th Theme, cols int) []string {
	left := joinChromeGroups(th, r.Left)
	right := joinChromeGroups(th, r.Right)
	if left == "" && right == "" {
		return nil
	}
	if cols <= 0 {
		if left != "" && right != "" {
			return []string{chromePad + left + chromePad + right}
		}
		return []string{chromePad + left + right}
	}
	avail := cols - visibleWidth(chromePad)
	lw, rw := visibleWidth(left), visibleWidth(right)
	gap := 0
	if left != "" && right != "" {
		gap = len(chromePad)
	}
	if right == "" && lw <= avail {
		return []string{chromePad + left}
	}
	if lw+gap+rw <= avail {
		return []string{chromePad + left + strings.Repeat(" ", avail-lw-rw) + right}
	}
	lines := wrapChromeTokens(th, nil, chromeTokens(r.Left), cols)
	return wrapChromeTokens(th, lines, chromeTokens(r.Right), cols)
}

func chromeSeparator(th Theme) string { return th.FGColor(th.Muted, "·") }

func joinChromeGroups(th Theme, groups []ChromeGroup) string {
	var parts []string
	for _, group := range groups {
		if joined := strings.Join(nonEmpty(group), " "); joined != "" {
			parts = append(parts, joined)
		}
	}
	return strings.Join(parts, " "+chromeSeparator(th)+" ")
}

// chromeToken is one wrap unit. sep marks the last item of a group that is
// followed by another group; the "·" is drawn only when the next group
// continues on the same line, so wrapped lines never start or end with one.
type chromeToken struct {
	text string
	sep  bool
}

func chromeTokens(groups []ChromeGroup) []chromeToken {
	var tokens []chromeToken
	for _, group := range groups {
		items := nonEmpty(group)
		if len(items) == 0 {
			continue
		}
		if n := len(tokens); n > 0 {
			tokens[n-1].sep = true
		}
		for _, item := range items {
			tokens = append(tokens, chromeToken{text: item})
		}
	}
	return tokens
}

func joinChromeTokens(th Theme, tokens []chromeToken) string {
	var b strings.Builder
	for idx, token := range tokens {
		if idx > 0 {
			b.WriteByte(' ')
			if tokens[idx-1].sep {
				b.WriteString(chromeSeparator(th) + " ")
			}
		}
		b.WriteString(token.text)
	}
	return b.String()
}

func wrapChromeTokens(th Theme, lines []string, tokens []chromeToken, cols int) []string {
	avail := cols - visibleWidth(chromePad)
	sepWidth := visibleWidth(chromeSeparator(th)) + 1
	var current []chromeToken
	width := 0
	flush := func() {
		if len(current) == 0 {
			return
		}
		row := chromePad + joinChromeTokens(th, current)
		if visibleWidth(row) > cols {
			row = truncateToWidth(row, cols)
		}
		lines = append(lines, row)
		current, width = current[:0], 0
	}
	for _, token := range tokens {
		tokenWidth := visibleWidth(token.text)
		next := width + tokenWidth
		if len(current) > 0 {
			next++ // joining space
			if current[len(current)-1].sep {
				next += sepWidth
			}
		}
		if len(current) > 0 && next > avail {
			flush()
			next = tokenWidth
		}
		current = append(current, token)
		width = next
	}
	flush()
	return lines
}

func nonEmpty(items []string) []string {
	out := make([]string, 0, len(items))
	for _, item := range items {
		if item != "" {
			out = append(out, item)
		}
	}
	return out
}

// Chrome holds the rendered rows of every slot around the main input, from
// top to bottom. ComposeChrome owns their order and spacing.
type Chrome struct {
	// Overlays are popups, queued-message chips, and pinned-skill notices.
	// Each carries its own leading blank row.
	Overlays []string
	// Above sits directly over the input: extension widgets, the activity
	// row, and transient notices.
	Above []string
	// Input is the editor, already wrapped in its InputStyle decoration.
	Input      []string
	InputStyle string
	// Attached rows sit flush under the input (live resident work).
	Attached []string
	// Below holds session and location rows plus the dictation indicator.
	Below []string
}

// ComposeChrome stacks the chrome slots and reports the row where the input
// starts. Plain and block inputs get one blank row of breathing space on each
// side; the lines style draws its own separators instead.
func ComposeChrome(c Chrome) (rows []string, inputStart int) {
	lineInput := NormalizeInputStyle(c.InputStyle) == InputStyleLines
	rows = make([]string, 0, len(c.Overlays)+len(c.Above)+len(c.Input)+len(c.Attached)+len(c.Below)+3)
	rows = append(rows, c.Overlays...)
	rows = append(rows, "")
	rows = append(rows, c.Above...)
	if len(c.Above) > 0 && !lineInput {
		rows = append(rows, "")
	}
	inputStart = len(rows)
	rows = append(rows, c.Input...)
	rows = append(rows, c.Attached...)
	if len(c.Below) > 0 {
		if !lineInput {
			rows = append(rows, "")
		}
		rows = append(rows, c.Below...)
	}
	return rows, inputStart
}
