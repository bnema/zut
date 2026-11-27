package modes

import (
	"strings"

	"github.com/bnema/zut/packages/tui"
)

func renderReloadErrors(theme tui.Theme, errors []string, width int) []string {
	const marker = "✖ "
	const indent = "  "
	wrapWidth := width - len([]rune(marker))
	if wrapWidth < 8 {
		wrapWidth = 8
	}
	var out []string
	for _, msg := range errors {
		// Split explicit newlines before wrapping. Passing a multiline string
		// to WrapANSILine would leave the terminal to interpret the embedded
		// newline, which can misalign the continuation text. Normalize CRLF
		// first so no raw CR survives inside a row.
		for lineIndex, paragraph := range strings.Split(strings.ReplaceAll(msg, "\r\n", "\n"), "\n") {
			wrapped := tui.WrapANSILine(paragraph, wrapWidth)
			if len(wrapped) == 0 {
				wrapped = []string{""}
			}
			for wrapIndex, line := range wrapped {
				prefix := indent
				if lineIndex == 0 && wrapIndex == 0 {
					prefix = marker
				}
				out = append(out, theme.FGColor(theme.Error, prefix+line))
			}
		}
	}
	return out
}
