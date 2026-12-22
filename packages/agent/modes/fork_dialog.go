package modes

import (
	"fmt"
	"strings"

	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/tui"
)

// forkTarget describes one "turn" in the current session — a user
// prompt plus the preview metadata the picker renders.
type forkTarget struct {
	MessageIdx int    // index into view.Messages
	TurnNo     int    // 1-based turn number in session order
	Line       string // first line of the user prompt, matched by the filter
	Preview    string // Line made safe to draw, cut to forkPreviewRunes
	ToolCount  int    // tools invoked by the assistant in this turn
}

// forkPreviewRunes bounds the preview, which every frame measures. It is
// longer than any picker row.
const forkPreviewRunes = 512

// forkDialog is the picker shown when the user runs /fork. Rows are
// turns: one per user message. Filtering happens as the user types;
// arrow keys move within the filtered set.
type forkDialog struct {
	active  bool
	all     []forkTarget
	visible []forkTarget // filtered subset
	cursor  int
	filter  string
}

// forkDialogAction is returned by HandleKey.
type forkDialogAction struct {
	Select     bool
	MessageIdx int
}

func newForkDialog() *forkDialog { return &forkDialog{} }

// Open scans the current transcript for user-message fork points and
// makes the dialog visible, with the cursor on the oldest turn.
func (d *forkDialog) Open(msgs []provider.Message) {
	d.all = buildForkTargets(msgs)
	d.filter = ""
	d.applyFilter()
	d.cursor = 0
	d.active = true
}

// Close hides the dialog and drops its targets.
func (d *forkDialog) Close() {
	d.active = false
	d.all, d.visible = nil, nil
}

// Active reports whether the dialog is visible and consumes input.
func (d *forkDialog) Active() bool { return d != nil && d.active }

// applyFilter re-computes d.visible from d.all + d.filter. Matching
// is case-insensitive substring on the prompt's first line. An empty filter
// returns all targets.
func (d *forkDialog) applyFilter() {
	if d.filter == "" {
		d.visible = append(d.visible[:0], d.all...)
	} else {
		q := strings.ToLower(d.filter)
		d.visible = d.visible[:0]
		for _, t := range d.all {
			if strings.Contains(strings.ToLower(t.Line), q) {
				d.visible = append(d.visible, t)
			}
		}
	}
	if d.cursor >= len(d.visible) {
		d.cursor = len(d.visible) - 1
	}
	if d.cursor < 0 {
		d.cursor = 0
	}
}

// Render draws the dialog.
func (d *forkDialog) Render(th tui.Theme, width int) []string {
	if !d.Active() {
		return nil
	}
	var lines []string
	lines = append(lines, frameHeader(th, "fork from turn", width))
	if len(d.all) == 0 {
		lines = append(lines, th.FGColor(th.Muted, "no turns in this session yet"))
		lines = append(lines, th.FGColor(th.Muted, "press esc to close"))
		lines = append(lines, frameRule(th, width))
		return lines
	}

	// Status line: shows the active filter, visible count, and hints.
	hint := "↑/↓ pick - enter fork - esc cancel - type to filter"
	if d.filter != "" {
		hint = fmt.Sprintf("filter: %q - %d match - ", d.filter, len(d.visible)) + hint
	}
	lines = append(lines, th.FGColor(th.Muted, hint))

	if len(d.visible) == 0 {
		lines = append(lines, th.FGColor(th.Muted, "  (nothing matches; backspace to widen)"))
		lines = append(lines, frameRule(th, width))
		return lines
	}

	// Cap the visible window so a 200-turn session doesn't push the
	// editor off screen. Center around the cursor.
	const maxRows = 12
	start := 0
	end := len(d.visible)
	if end > maxRows {
		start = d.cursor - maxRows/2
		if start < 0 {
			start = 0
		}
		end = start + maxRows
		if end > len(d.visible) {
			end = len(d.visible)
			start = end - maxRows
		}
	}
	if start > 0 {
		lines = append(lines, th.FGColor(th.Muted, fmt.Sprintf("  \u2191 %d more above", start)))
	}
	for i := start; i < end; i++ {
		t := d.visible[i]
		plain := "  " + formatForkRowPlain(t, width-2)
		if i == d.cursor {
			lines = append(lines, th.PadHighlight(plain, width))
		} else {
			lines = append(lines, th.FGColor(th.Muted, plain))
		}
	}
	if end < len(d.visible) {
		lines = append(lines, th.FGColor(th.Muted, fmt.Sprintf("  \u2193 %d more below", len(d.visible)-end)))
	}

	lines = append(lines, frameRule(th, width))
	return lines
}

// formatForkRowPlain renders one target as a single line with turn
// number, tool count, and the prompt preview, cut to maxWidth cells.
func formatForkRowPlain(t forkTarget, maxWidth int) string {
	left := fmt.Sprintf("#%-3d  %s  ", t.TurnNo, toolBadge(t.ToolCount))
	return fitSessionTreeLabel(left+t.Preview, maxWidth)
}

func toolBadge(n int) string {
	if n <= 0 {
		return "      "
	}
	if n > 99 {
		return " 99+t "
	}
	return fmt.Sprintf(" %2dt  ", n)
}

// HandleKey advances the dialog state and returns an action to apply.
// Runes are added to the filter; backspace removes the last rune.
func (d *forkDialog) HandleKey(k tui.Key) forkDialogAction {
	switch k.Kind {
	case tui.KeyUp:
		if d.cursor > 0 {
			d.cursor--
		}
	case tui.KeyDown:
		if d.cursor < len(d.visible)-1 {
			d.cursor++
		}
	case tui.KeyPageUp:
		d.cursor -= 5
		if d.cursor < 0 {
			d.cursor = 0
		}
	case tui.KeyPageDown:
		d.cursor += 5
		if d.cursor >= len(d.visible) {
			d.cursor = len(d.visible) - 1
		}
	case tui.KeyBackspace:
		if len(d.filter) > 0 {
			runes := []rune(d.filter)
			d.filter = string(runes[:len(runes)-1])
			d.applyFilter()
		}
	case tui.KeyPaste:
		d.filter += singleLinePaste(k.Paste)
		d.applyFilter()
	case tui.KeyRune:
		// Any printable rune extends the filter.
		d.filter += string(k.Rune)
		d.applyFilter()
	case tui.KeyEsc:
		d.Close()
		return forkDialogAction{}
	case tui.KeyEnter:
		if len(d.visible) == 0 {
			return forkDialogAction{}
		}
		t := d.visible[d.cursor]
		d.Close()
		return forkDialogAction{Select: true, MessageIdx: t.MessageIdx}
	}
	return forkDialogAction{}
}

// buildForkTargets walks the session transcript and produces one
// forkTarget per user message, enriched with the tool count from
// the following assistant messages up to the next user boundary.
func buildForkTargets(msgs []provider.Message) []forkTarget {
	var out []forkTarget
	turn := 0
	for i, m := range msgs {
		if !isForkableUserMessage(m) {
			continue
		}
		turn++
		line := firstLineOfUserMessage(m)
		t := forkTarget{
			MessageIdx: i,
			TurnNo:     turn,
			Line:       line,
			Preview:    forkPreview(line),
			ToolCount:  countToolsUntilNextUser(msgs, i),
		}
		out = append(out, t)
	}
	return out
}

// forkPreview strips terminal control sequences from line and bounds it.
func forkPreview(line string) string {
	runes := []rune(sanitizeSessionTreeText(line))
	if len(runes) > forkPreviewRunes {
		return string(runes[:forkPreviewRunes]) + "..."
	}
	return string(runes)
}

// firstLineOfUserMessage returns the first non-empty text line of a
// user message, trimmed to a single visible line, for use as a row
// preview. Non-text blocks (images) are summarised.
func firstLineOfUserMessage(m provider.Message) string {
	for _, c := range m.Content {
		switch b := c.(type) {
		case provider.TextBlock:
			for _, line := range strings.Split(b.Text, "\n") {
				line = strings.TrimSpace(line)
				if line != "" {
					return line
				}
			}
		case provider.ImageBlock:
			return fmt.Sprintf("[image - %s - %d bytes]", b.MimeType, len(b.Data))
		}
	}
	return "(empty)"
}

// countToolsUntilNextUser totals the tool calls emitted by assistant
// messages between msgs[i] (exclusive) and the next user message
// (exclusive). Tool-result messages are ignored because they mirror
// the call count 1:1.
func countToolsUntilNextUser(msgs []provider.Message, i int) int {
	n := 0
	for j := i + 1; j < len(msgs); j++ {
		if isForkableUserMessage(msgs[j]) {
			break
		}
		if msgs[j].Role == provider.RoleAssistant {
			for _, c := range msgs[j].Content {
				if _, ok := c.(provider.ToolCallBlock); ok {
					n++
				}
			}
		}
	}
	return n
}
