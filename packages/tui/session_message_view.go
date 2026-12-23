package tui

import (
	"path/filepath"
	"strings"

	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
)

// Messages from other sessions are user messages tagged with
// core.SessionMessageMetaKey. Only that tag identifies them, so typed or
// pasted text can never imitate the block.

// sessionMessageFoldedRows bounds the rows below the header of a folded
// block, the details hint included.
const sessionMessageFoldedRows = 3

// sessionMessageTitle names the sender, falling back to its session ID.
func sessionMessageTitle(from core.SessionMessageSender) string {
	if title := oneLineToolLabel(from.Title); title != "" {
		return title
	}
	return oneLineToolLabel(from.ID)
}

// SessionMessageSummary returns the one-line form of a message from another
// session, at most width cells wide. text may still carry the model wrapper.
func SessionMessageSummary(from core.SessionMessageSender, text string, width int) string {
	summary := "⇄ " + sessionMessageTitle(from)
	for _, line := range splitLines(core.SessionMessageBody(from, text)) {
		if line = oneLineToolLabel(line); line != "" {
			summary += ": " + line
			break
		}
	}
	return truncateWithEllipsis(summary, max(0, width))
}

func (v *View) renderSessionMessage(m provider.Message, width int) ([]string, bool) {
	if m.Role != provider.RoleUser {
		return nil, false
	}
	from, ok := core.SessionMessageSenderFromMeta(m.Meta)
	if !ok {
		return nil, false
	}
	var text strings.Builder
	for _, c := range m.Content {
		if block, ok := c.(provider.TextBlock); ok {
			text.WriteString(block.Text)
		}
	}
	label := "⇄ " + sessionMessageTitle(from)
	if cwd := oneLineToolLabel(from.CWD); cwd != "" {
		label += " · " + filepath.Base(cwd)
	}

	// The indent and the border take four cells of the body width. Two
	// cells is the least that holds a wide character.
	wrapWidth := max(2, flatToolBodyRenderWidth(width)-6)
	var body []string
	if raw := strings.Trim(sanitizeText(core.SessionMessageBody(from, text.String()), terminalTabStop), "\n"); raw != "" {
		for _, line := range strings.Split(raw, "\n") {
			body = append(body, wrapLine(line, wrapWidth, "")...)
		}
	}
	full := v.ExpandAll || v.FullReports
	hidden := !full && len(body) > sessionMessageFoldedRows
	if hidden {
		body = body[:sessionMessageFoldedRows-1]
	}

	border := "    " + v.Theme.FGColor(v.Theme.Muted, "│ ")
	rows := make([]string, 0, len(body)+1)
	for _, line := range body {
		rows = append(rows, border+v.Theme.FGColor(v.Theme.ToolOut, line))
	}
	var footer string
	switch {
	case full:
		footer = "session " + oneLineToolLabel(from.ID)
	case hidden:
		// Cut rather than wrapped: the hint takes one row of the bound.
		footer = truncateWithEllipsis("ctrl+o: details", wrapWidth)
	}
	if footer != "" {
		for _, line := range wrapLine(footer, wrapWidth, "") {
			rows = append(rows, border+v.Theme.FGColor(v.Theme.Muted, line))
		}
	}
	lines := []string{toolHeaderLine(v.Theme, label, "", width)}
	return append(lines, v.liveRows(rows, width)...), true
}
