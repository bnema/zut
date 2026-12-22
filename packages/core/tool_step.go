package core

import (
	"encoding/json"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bnema/zut/packages/provider"
)

const (
	maxStepTargetBytes = 200
	maxStepDiffBytes   = 8 * 1024
	maxStepOutputBytes = 2 * 1024
)

// nestedTarget names what a call acts on, for display only.
func nestedTarget(args json.RawMessage) string {
	var fields map[string]json.RawMessage
	if json.Unmarshal(args, &fields) != nil {
		return ""
	}
	for _, key := range []string{"command", "pattern", "path", "url", "query", "name", "action"} {
		var value string
		if json.Unmarshal(fields[key], &value) != nil || strings.TrimSpace(value) == "" {
			continue
		}
		if key == "command" {
			// zut.cd prefixes commands with their directory.
			if first, rest, ok := strings.Cut(value, "\n"); ok && strings.HasPrefix(first, "cd ") && strings.HasSuffix(first, " || exit") {
				value = rest
			} else if _, rest, ok := strings.Cut(value, `" || exit 1 & `); ok && strings.HasPrefix(value, `cd /d "`) {
				value = rest
			}
		}
		return headBytes(strings.TrimSpace(value), maxStepTargetBytes)
	}
	return ""
}

// nestedStep projects a finished call onto bounded display metadata. Tools
// describe changes through the "diff", "added", and "exit_code" detail keys.
func nestedStep(name string, args json.RawMessage, result ToolResult, denied bool, elapsed time.Duration) provider.ToolStep {
	step := provider.ToolStep{Name: name, Target: nestedTarget(args), IsError: result.IsError, Denied: denied, DurationMS: elapsed.Milliseconds(), Files: len(result.Context.Mutates)}
	if details, ok := result.Details.(map[string]any); ok {
		if code, ok := details["exit_code"].(int); ok {
			step.ExitCode = &code
		}
		if added, ok := details["added"].(int); ok {
			step.Added = added
		}
		if removed, ok := details["removed"].(int); ok {
			step.Removed = removed
		}
		if diff, ok := details["diff"].(string); ok && (strings.HasPrefix(diff, "@@ ") || strings.HasPrefix(diff, "--- a/")) {
			var scanner DiffScanner
			for line := range strings.Lines(diff) {
				switch scanner.Scan(strings.TrimSuffix(line, "\n")).Kind {
				case DiffAdd:
					step.Added++
				case DiffDelete:
					step.Removed++
				}
			}
			step.Diff = headLines(diff, maxStepDiffBytes)
		}
	}
	if result.IsError || denied {
		step.Output = tailLines(strings.TrimSpace(nestedOutput(result)), maxStepOutputBytes)
	}
	return step
}

func nestedOutput(result ToolResult) string {
	// Prefer the raw output: a shell result's text also echoes the command.
	if data, ok := result.Data.(map[string]any); ok {
		output, _ := data["output"].(string)
		// The end of an output too long to keep whole.
		end, _ := data["tail"].(string)
		if cut, _ := data["truncated"].(bool); cut {
			output = ""
		}
		if output += end; strings.TrimSpace(output) != "" {
			return output
		}
	}
	var text strings.Builder
	for _, content := range result.Content {
		if block, ok := content.(provider.TextBlock); ok {
			text.WriteString(block.Text)
		}
	}
	return text.String()
}

// The bounded helpers clone so a short record cannot retain a large result.

func headBytes(s string, limit int) string {
	if len(s) <= limit {
		return strings.Clone(s)
	}
	for limit > 0 && !utf8.RuneStart(s[limit]) {
		limit--
	}
	return s[:limit] + "…"
}

func headLines(s string, limit int) string {
	if len(s) <= limit {
		return strings.Clone(s)
	}
	return s[:strings.LastIndexByte(s[:limit], '\n')+1] + "...\n"
}

func tailLines(s string, limit int) string {
	if len(s) <= limit {
		return strings.Clone(s)
	}
	s = s[len(s)-limit:]
	if _, rest, ok := strings.Cut(s, "\n"); ok {
		s = rest
	}
	for len(s) > 0 && !utf8.RuneStart(s[0]) {
		s = s[1:]
	}
	return "...\n" + s
}
