package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/bnema/zut/packages/agent/lsp"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
)

// EditTool applies one or more exact-match replacements to a file.
type EditTool struct {
	CWD            string
	Sandbox        *Sandbox
	LSP            *lsp.Manager
	LSPDiagnostics bool
}

type editOp struct {
	OldText    string `json:"oldText"`
	NewText    string `json:"newText"`
	ReplaceAll bool   `json:"replaceAll,omitempty"`
}

type editArgs struct {
	Path  string   `json:"path"`
	Edits []editOp `json:"edits"`
}

const editSchema = `{"type":"object","properties":{"path":{"type":"string","description":"File to modify, given as an absolute path or one relative to the working directory."},"edits":{"type":"array","description":"A set of non-overlapping substitutions, all located in the file content as it existed before this call.","items":{"type":"object","properties":{"oldText":{"type":"string","description":"A verbatim excerpt from the file being modified with enough surrounding text to identify exactly one location unless replaceAll is true, without intersecting another edit."},"newText":{"type":"string","description":"Content that will replace the matched excerpt."},"replaceAll":{"type":"boolean","description":"Replace every occurrence of oldText instead of requiring exactly one."}},"required":["oldText","newText"]}}},"required":["path","edits"]}`

func (t *EditTool) Name() string { return "edit" }
func (t *EditTool) Description() string {
	return "Apply exact substitutions to an existing file. Inspect that file before editing and take every oldText directly from its current contents. Use a verbatim excerpt with enough surrounding text to identify exactly one location, or set replaceAll to change every occurrence; choose write when replacing most or all of a file. Keep each substitution as small as the requested change allows: replace only the lines that actually change plus the minimal surrounding text needed for a unique match."
}
func (t *EditTool) Schema() json.RawMessage { return json.RawMessage(editSchema) }

type editPlan struct {
	path   string
	final  []byte
	result core.ToolResult
}

// Preview validates the edit against the current file and returns the exact
// diff without writing anything. The confirmation UI shows this result before
// the user decides whether Execute may apply it.
func (t *EditTool) Preview(ctx context.Context, raw json.RawMessage) (core.ToolResult, error) {
	if err := requireSessionCWD("edit", t.CWD); err != nil {
		return core.ToolResult{}, err
	}
	plan, err := t.plan(raw)
	if err != nil {
		return core.ToolResult{}, err
	}
	return plan.result, nil
}

func (t *EditTool) Execute(ctx context.Context, raw json.RawMessage, progress func(string)) (core.ToolResult, error) {
	if err := requireSessionCWD("edit", t.CWD); err != nil {
		return core.ToolResult{}, err
	}
	plan, err := t.plan(raw)
	if err != nil {
		return core.ToolResult{}, err
	}
	if err := beforeMutation(ctx, plan.path); err != nil {
		return core.ToolResult{}, err
	}
	if err := os.WriteFile(plan.path, plan.final, 0o644); err != nil {
		return core.ToolResult{}, err
	}
	if t.LSPDiagnostics {
		attachWriteDiagnostics(ctx, t.CWD, plan.path, t.LSP, &plan.result)
	}
	return plan.result, nil
}

func (t *EditTool) plan(raw json.RawMessage) (editPlan, error) {
	var a editArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return editPlan{}, fmt.Errorf("invalid args: %w", err)
	}
	if a.Path == "" {
		return editPlan{}, fmt.Errorf("path is required")
	}
	if len(a.Edits) == 0 {
		return editPlan{}, fmt.Errorf("at least one edit is required")
	}
	path := resolvePath(t.CWD, a.Path)
	if err := t.Sandbox.CheckWritePath(path); err != nil {
		return editPlan{}, err
	}

	orig, _, err := readRegularFile(path, maxEditedBytes)
	if err != nil {
		return editPlan{}, err
	}

	// Detect BOM and line endings.
	var bom []byte
	if bytes.HasPrefix(orig, []byte{0xEF, 0xBB, 0xBF}) {
		bom = orig[:3]
		orig = orig[3:]
	}
	nl := detectLineEnding(orig)
	// Normalize the file and edit operands to \n for matching and replacement.
	body := normalizeLineEndings(string(orig))

	// Validate all edits against the original content and build their spans in
	// the same pass. This keeps validation and application anchored to the same
	// match instead of locating each oldText a second time.
	type span struct {
		start, end  int
		replacement string
	}
	spans := make([]span, 0, len(a.Edits))
	for i, e := range a.Edits {
		oldText := normalizeLineEndings(e.OldText)
		newText := normalizeLineEndings(e.NewText)
		if oldText == "" {
			return editPlan{}, fmt.Errorf("edit %d: oldText must not be empty", i+1)
		}
		if oldText == newText {
			return editPlan{}, fmt.Errorf("edit %d: oldText equals newText", i+1)
		}
		matches := summarizeMatches(body, oldText)
		if matches.count == 0 {
			return editPlan{}, fmt.Errorf("edit %d: oldText not found in %s; inspect that file again and use a verbatim excerpt with matching spaces and line breaks", i+1, a.Path)
		}
		if e.ReplaceAll {
			if matches.count > maxEditMatches {
				return editPlan{}, fmt.Errorf("edit %d: oldText matches %d times in %s; at most %d can be replaced in one call", i+1, matches.count, a.Path, maxEditMatches)
			}
			for from := 0; ; {
				relative := strings.Index(body[from:], oldText)
				if relative < 0 {
					break
				}
				start := from + relative
				from = start + len(oldText)
				spans = append(spans, span{start: start, end: from, replacement: newText})
			}
			continue
		}
		if matches.count > 1 {
			return editPlan{}, fmt.Errorf("edit %d: oldText matches %d times (must be unique) in %s at %s; read %s with a bounded context window around those lines, then retry with a verbatim excerpt containing enough surrounding text to identify exactly one location", i+1, matches.count, a.Path, formatMatchLines(matches.lines, matches.count), a.Path)
		}
		spans = append(spans, span{
			start:       matches.start,
			end:         matches.start + len(oldText),
			replacement: newText,
		})
	}

	// Sort by position so offsets stay valid while splicing. Spans are never
	// empty, so only neighbors can overlap.
	slices.SortFunc(spans, func(a, b span) int { return a.start - b.start })
	for i := 1; i < len(spans); i++ {
		if spans[i].start < spans[i-1].end {
			return editPlan{}, fmt.Errorf("edits overlap; merge them into one edit")
		}
	}
	size := len(body)
	for _, s := range spans {
		size += len(s.replacement) - (s.end - s.start)
	}
	if size > maxEditedBytes {
		return editPlan{}, fmt.Errorf("the edited file would exceed %d MiB", maxEditedBytes>>20)
	}
	var out strings.Builder
	prev := 0
	for _, s := range spans {
		out.WriteString(body[prev:s.start])
		out.WriteString(s.replacement)
		prev = s.end
	}
	out.WriteString(body[prev:])
	newBody := out.String()
	// Diff the LF-normalized, BOM-free bodies so CRLF files diff per line.
	diff := unifiedDiff("", body, newBody)

	// Restore line endings.
	if nl == "\r\n" {
		if size+strings.Count(newBody, "\n") > maxEditedBytes {
			return editPlan{}, fmt.Errorf("the edited file would exceed %d MiB", maxEditedBytes>>20)
		}
		newBody = strings.ReplaceAll(newBody, "\n", "\r\n")
	}
	final := append([]byte{}, bom...)
	final = append(final, []byte(newBody)...)

	// The tool-call header renders the path above the result, so the
	// result body is just the context diff. Details carries metadata for
	// programmatic consumers and confirmation previews.
	result := core.ToolResult{
		Content: []provider.Content{provider.TextBlock{Text: diff}},
		Context: provider.ToolContext{Mutates: []string{canonicalResourcePath(path)}},
		Details: map[string]any{"path": path, "edits": len(a.Edits), "diff": diff},
	}
	return editPlan{path: path, final: final, result: result}, nil
}

// maxEditedBytes bounds the result, which replaceAll can expand greatly.
const maxEditedBytes = 32 * 1024 * 1024

const maxEditMatches = 100_000

const maxReportedMatchLines = 5

type matchSummary struct {
	count int
	start int
	lines []int
}

// summarizeMatches counts every possible match start, including overlaps,
// while retaining only the line numbers useful for recovery guidance.
func summarizeMatches(body, oldText string) matchSummary {
	var summary matchSummary
	for searchFrom := 0; searchFrom < len(body); {
		relative := strings.Index(body[searchFrom:], oldText)
		if relative < 0 {
			break
		}
		start := searchFrom + relative
		if summary.count == 0 {
			summary.start = start
		}
		summary.count++
		if len(summary.lines) < maxReportedMatchLines {
			summary.lines = append(summary.lines, 1+strings.Count(body[:start], "\n"))
		}
		searchFrom = start + 1
	}
	return summary
}

func formatMatchLines(lines []int, count int) string {
	parts := make([]string, len(lines))
	for i, line := range lines {
		parts[i] = fmt.Sprintf("%d", line)
	}

	var list string
	switch len(parts) {
	case 1:
		list = parts[0]
	case 2:
		list = parts[0] + " and " + parts[1]
	default:
		list = strings.Join(parts[:len(parts)-1], ", ") + ", and " + parts[len(parts)-1]
	}
	if omitted := count - len(lines); omitted > 0 {
		list += fmt.Sprintf(" (and %d more)", omitted)
	}
	return "lines " + list
}

func normalizeLineEndings(s string) string {
	return strings.ReplaceAll(s, "\r\n", "\n")
}

func detectLineEnding(b []byte) string {
	if bytes.Contains(b, []byte("\r\n")) {
		return "\r\n"
	}
	return "\n"
}

// diffContextLines is the number of unchanged lines kept on each
// side of an edit when rendering the diff. 3 is the git-diff
// default and balances readability with transcript size.
const diffContextLines = 3

// unifiedDiff emits a context diff for the edit tool's result.
//
// Shape: each hunk starts with a header
//   - "@@ -oldStart,oldCount +newStart,newCount @@"
//
// followed by rows that are either
//   - " <line>"       unchanged context
//   - "-<line>"       deletion (from a)
//   - "+<line>"       addition (to b)
//
// As in git, "\ No newline at end of file" follows a row whose line has no
// final newline. It counts as no row.
//
// Line numbers are 1-based; as in git, a side with a zero count uses
// the number of the line preceding the hunk (0 at the top of a file).
// A non-empty name, a slash-separated path, puts "--- a/name" and
// "+++ b/name" before the first hunk so that several files can share one
// diff. Pass "" when the tool-call header already names the file. Only lines
// within diffContextLines of a +/- row are kept, so a one-line edit in a
// thousand-line file produces a short transcript.
func unifiedDiff(name, a, b string) string {
	if a == b {
		return ""
	}
	ops := diffLines(diffSplitLines(a), diffSplitLines(b))

	// Mark ops that sit within diffContextLines of any +/- op.
	keep := make([]bool, len(ops))
	for i, op := range ops {
		if op.kind == '+' || op.kind == '-' {
			keep[i] = true
			for d := 1; d <= diffContextLines; d++ {
				if i-d >= 0 {
					keep[i-d] = true
				}
				if i+d < len(ops) {
					keep[i+d] = true
				}
			}
		}
	}

	var sb strings.Builder
	if name != "" {
		name = escapeDiffName(name)
		fmt.Fprintf(&sb, "--- a/%s\n+++ b/%s\n", name, name)
	}
	// oldLine/newLine count lines consumed so far in each file.
	oldLine, newLine := 0, 0
	for i := 0; i < len(ops); {
		if !keep[i] {
			oldLine++
			newLine++ // dropped ops are always unchanged context
			i++
			continue
		}
		j := i
		oldCount, newCount := 0, 0
		for ; j < len(ops) && keep[j]; j++ {
			switch ops[j].kind {
			case ' ':
				oldCount++
				newCount++
			case '-':
				oldCount++
			case '+':
				newCount++
			}
		}
		oldStart, newStart := oldLine, newLine
		if oldCount > 0 {
			oldStart++
		}
		if newCount > 0 {
			newStart++
		}
		fmt.Fprintf(&sb, "@@ -%d,%d +%d,%d @@\n", oldStart, oldCount, newStart, newCount)
		for ; i < j; i++ {
			text, ended := strings.CutSuffix(ops[i].line, "\n")
			fmt.Fprintf(&sb, "%c%s\n", ops[i].kind, text)
			if !ended {
				sb.WriteString(core.DiffNoNewline + "\n")
			}
		}
		oldLine += oldCount
		newLine += newCount
	}
	return sb.String()
}

// escapeDiffName writes control and invisible characters, invalid bytes and
// the backslash as Go escapes, so that a name stays on one line and two names
// never look alike.
func escapeDiffName(name string) string {
	var out strings.Builder
	for i := 0; i < len(name); {
		r, size := utf8.DecodeRuneInString(name[i:])
		switch {
		case r == utf8.RuneError && size == 1:
			fmt.Fprintf(&out, `\x%02x`, name[i])
		case unicode.In(r, unicode.Variation_Selector, unicode.Other_Default_Ignorable_Code_Point):
			if r > 0xffff {
				fmt.Fprintf(&out, `\U%08x`, r)
			} else {
				fmt.Fprintf(&out, `\u%04x`, r)
			}
		case r != '\\' && strconv.IsPrint(r):
			out.WriteRune(r)
		default:
			quoted := strconv.QuoteRune(r)
			out.WriteString(quoted[1 : len(quoted)-1])
		}
		i += size
	}
	return out.String()
}

// diffSplitLines splits file content into lines that keep their "\n", so a
// final line without one differs from the same text with one. Empty content
// has no lines.
func diffSplitLines(s string) []string {
	lines := strings.SplitAfter(s, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

type diffOp struct {
	kind byte
	line string
}

// maxDiffCells bounds the comparison table. Larger changes are shown as a
// whole removal and addition.
const maxDiffCells = 4_000_000

func diffLines(a, b []string) []diffOp {
	head := 0
	for head < len(a) && head < len(b) && a[head] == b[head] {
		head++
	}
	tail := 0
	for tail < len(a)-head && tail < len(b)-head && a[len(a)-1-tail] == b[len(b)-1-tail] {
		tail++
	}
	ops := make([]diffOp, 0, max(len(a), len(b)))
	for _, line := range a[:head] {
		ops = append(ops, diffOp{' ', line})
	}
	ops = append(ops, diffMiddle(a[head:len(a)-tail], b[head:len(b)-tail])...)
	for _, line := range a[len(a)-tail:] {
		ops = append(ops, diffOp{' ', line})
	}
	return ops
}

func diffMiddle(a, b []string) []diffOp {
	m, n := len(a), len(b)
	ops := make([]diffOp, 0, m+n)
	if m == 0 || n == 0 || m > maxDiffCells/n {
		for _, line := range a {
			ops = append(ops, diffOp{'-', line})
		}
		for _, line := range b {
			ops = append(ops, diffOp{'+', line})
		}
		return ops
	}
	// LCS table.
	dp := make([][]int32, m+1)
	for i := range dp {
		dp[i] = make([]int32, n+1)
	}
	for i := 0; i < m; i++ {
		for j := 0; j < n; j++ {
			if a[i] == b[j] {
				dp[i+1][j+1] = dp[i][j] + 1
			} else {
				dp[i+1][j+1] = max(dp[i+1][j], dp[i][j+1])
			}
		}
	}
	// Backtrack, then restore the order.
	i, j := m, n
	for i > 0 || j > 0 {
		switch {
		case i > 0 && j > 0 && a[i-1] == b[j-1]:
			ops = append(ops, diffOp{' ', a[i-1]})
			i--
			j--
		case i == 0 || j > 0 && dp[i][j-1] >= dp[i-1][j]:
			ops = append(ops, diffOp{'+', b[j-1]})
			j--
		default:
			ops = append(ops, diffOp{'-', a[i-1]})
			i--
		}
	}
	slices.Reverse(ops)
	return ops
}

// countLineChanges counts the lines a diff between two contents would show.
func countLineChanges(before, after string) (added, removed int) {
	before, after = normalizeLineEndings(before), normalizeLineEndings(after)
	for _, op := range diffLines(diffSplitLines(before), diffSplitLines(after)) {
		switch op.kind {
		case '+':
			added++
		case '-':
			removed++
		}
	}
	return added, removed
}
