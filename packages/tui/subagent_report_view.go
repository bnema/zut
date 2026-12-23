package tui

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/bnema/zut/packages/provider"
)

// Sub-agent completion reports are stored as plain user messages. They are
// recognised by shape and shown as a compact block; the stored text is never
// changed. The format is produced by packages/agent/subagents, which this
// package must not import.

const subagentReportHeader = "[auto-subagents update]\n"

var (
	// Older sessions hold reports with the budget_exhausted status.
	subagentReportEntryPattern = regexp.MustCompile(`^- ([0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}): (completed|failed|interrupted|dropped|budget_exhausted)( \(| — |$)`)
	subagentUndeliveredPattern = regexp.MustCompile(`(?m)^  undelivered: (\d+) follow-up\(s\) the child never read:$`)
)

// subagentSpawnRef holds the display fields of a spawn call, which a report
// does not repeat.
type subagentSpawnRef struct {
	agent string
	title string
}

type subagentReportEntry struct {
	id          string
	status      string
	err         string
	task        string // first line; for a dropped follow-up, its preview
	undelivered int
}

// recordSubagentSpawn indexes a successful spawn result by agent ID.
func recordSubagentSpawn(refs map[string]subagentSpawnRef, args json.RawMessage, result provider.ToolResultBlock) {
	if result.IsError {
		return
	}
	for _, block := range result.Content {
		text, ok := block.(provider.TextBlock)
		if !ok {
			continue
		}
		first, _, _ := strings.Cut(text.Text, "\n")
		if id, found := strings.CutPrefix(strings.TrimSpace(first), "spawned sub-agent "); found {
			parsed := parseSubagentArgs(args)
			refs[id] = subagentSpawnRef{agent: oneLineToolLabel(parsed.Agent), title: firstSubagentLine(parsed.Title)}
		}
		return
	}
}

// subagentReportText returns the text of a message that may be a report.
func subagentReportText(m provider.Message) (string, bool) {
	if m.Role != provider.RoleUser || len(m.Content) != 1 || m.Meta["compaction"] == "true" {
		return "", false
	}
	block, ok := m.Content[0].(provider.TextBlock)
	if !ok || !strings.HasPrefix(block.Text, subagentReportHeader) {
		return "", false
	}
	return block.Text, true
}

// subagentReportMatches returns the submatch indexes of the entry lines in
// text. Only lines that can be entries reach the regexp, because queued
// reports are parsed again on every redraw.
func subagentReportMatches(text string) [][]int {
	var matches [][]int
	for start := 0; start < len(text); {
		end := len(text)
		if at := strings.IndexByte(text[start:], '\n'); at >= 0 {
			end = start + at
		}
		if line := text[start:end]; strings.HasPrefix(line, "- ") {
			if match := subagentReportEntryPattern.FindStringSubmatchIndex(line); match != nil {
				for i := range match {
					match[i] += start
				}
				matches = append(matches, match)
			}
		}
		start = end + 1
	}
	return matches
}

// subagentReportIDs lists every agent ID the rendering of m depends on.
func subagentReportIDs(m provider.Message) []string {
	text, ok := subagentReportText(m)
	if !ok {
		return nil
	}
	var ids []string
	for _, match := range subagentReportMatches(text) {
		ids = append(ids, text[match[2]:match[3]])
	}
	return ids
}

// subagentReportKey hashes the spawn data behind ids, so cached report rows
// are redrawn when it changes.
func (v *View) subagentReportKey(ids []string) uint64 {
	h := fnv64aInit
	for _, id := range ids {
		ref, known := v.subagentSpawns[id]
		h = fnv64aWrite(h, []byte(id+"\x00"+strconv.FormatBool(known)+"\x00"+ref.agent+"\x00"+ref.title+"\x00"))
	}
	return h
}

// parseSubagentReport splits a report into its entries. Task and summary text
// is free-form, so an entry needs a full UUID and a known status, and the
// first one must open the report. A summary quoting a complete entry line can
// still add a cosmetic row.
func parseSubagentReport(text string) ([]subagentReportEntry, bool) {
	body, ok := strings.CutPrefix(text, subagentReportHeader)
	if !ok {
		return nil, false
	}
	matches := subagentReportMatches(body)
	if len(matches) == 0 || matches[0][0] != 0 {
		return nil, false
	}
	entries := make([]subagentReportEntry, 0, len(matches))
	for i, match := range matches {
		end := len(body)
		if i+1 < len(matches) {
			end = matches[i+1][0]
		}
		entry := subagentReportEntry{id: body[match[2]:match[3]], status: body[match[4]:match[5]]}
		// match[6] starts the " (" or " — " that follows the status.
		parseSubagentReportEntry(&entry, body[match[6]:end])
		entries = append(entries, entry)
	}
	return entries, true
}

func parseSubagentReportEntry(entry *subagentReportEntry, rest string) {
	if entry.status == "dropped" {
		line, after, _ := strings.Cut(rest, "\n")
		group, tail := cutParenthesised(line)
		entry.task = firstSubagentLine(strings.TrimPrefix(group, "queued follow-up never started: "))
		if strings.HasPrefix(tail, " (") {
			// The error may span lines.
			entry.err, _ = cutParenthesised(tail + "\n" + after)
		}
		return
	}
	// Follow-ups are listed before the summary, which may quote anything.
	head := rest
	for _, marker := range []string{"\n  final: ", "\n  partial: "} {
		head, _, _ = strings.Cut(head, marker)
	}
	// The substring check spares long tasks a regexp scan.
	if strings.Contains(head, "\n  undelivered: ") {
		if found := subagentUndeliveredPattern.FindStringSubmatch(head); found != nil {
			entry.undelivered, _ = strconv.Atoi(found[1])
			head, _, _ = strings.Cut(head, "\n  undelivered: ")
		}
	}
	if strings.HasPrefix(head, " (") {
		entry.err, head = cutParenthesised(head)
	}
	if task, found := strings.CutPrefix(head, " — "); found {
		entry.task = firstSubagentLine(task)
	}
}

// cutParenthesised splits " (group)tail". The group is free-form and may hold
// unbalanced parentheses, such as a numbered list or a truncated preview.
// Without a balanced end it is cut at the first producer separator, and
// failing that at the end of the first line.
func cutParenthesised(s string) (group, tail string) {
	s = strings.TrimPrefix(s, " (")
	depth := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '(':
			depth++
		case ')':
			after := s[i+1:]
			if depth == 0 && (after == "" || after[0] == '\n' || strings.HasPrefix(after, " — ") || strings.HasPrefix(after, " (")) {
				return s[:i], after
			}
			depth = max(0, depth-1)
		}
	}
	cut := -1
	for _, separator := range []string{") — ", ") ("} {
		if at := strings.Index(s, separator); at >= 0 && (cut < 0 || at < cut) {
			cut = at
		}
	}
	if cut >= 0 {
		return s[:cut], s[cut+1:]
	}
	line, after, _ := strings.Cut(s, "\n")
	return strings.TrimSuffix(line, ")"), after
}

func (v *View) subagentReportLabel(entries []subagentReportEntry) string {
	suffix := ""
	if len(entries) > 1 {
		agents := make(map[string]bool, len(entries))
		for _, entry := range entries {
			agents[entry.id] = true
		}
		noun := "agents"
		if len(agents) < len(entries) {
			noun = "reports" // an agent that was resumed reports again
		}
		suffix = fmt.Sprintf("· %d %s", len(entries), noun)
	} else {
		entry := entries[0]
		ref := v.subagentSpawns[entry.id]
		suffix = ref.agent
		if suffix == "" {
			suffix = shortSubagentID(entry.id)
		}
		title := ref.title
		if title == "" {
			title = entry.task
		}
		if title != "" {
			suffix += " · " + title
		}
	}
	return "subagent report " + truncateWithEllipsis(suffix, max(1, toolArgWidth()))
}

// SubagentReportSummary returns the one-line form of a completion report, or
// false when text is not one. Spawn data comes from v.Messages.
func (v *View) SubagentReportSummary(text string) (string, bool) {
	if !strings.HasPrefix(text, subagentReportHeader) {
		return "", false
	}
	v.refreshStaleToolPaths()
	entries, ok := parseSubagentReport(text)
	if !ok {
		return "", false
	}
	return v.subagentReportLabel(entries), true
}

func (v *View) renderSubagentReport(m provider.Message, width int) ([]string, bool) {
	text, ok := subagentReportText(m)
	if !ok {
		return nil, false
	}
	entries, ok := parseSubagentReport(text)
	if !ok {
		return nil, false
	}
	inner := flatToolBodyRenderWidth(width)
	stats := ""
	if len(entries) == 1 && entries[0].status != "completed" {
		stats, _ = v.subagentStateGlyph(entries[0].status)
	}
	lines := []string{toolHeaderLine(v.Theme, v.subagentReportLabel(entries), stats, width)}
	var body []string
	full := v.ExpandAll || v.FullReports
	switch {
	case full:
		body = v.subagentWrappedBody(text, inner, v.Theme.ToolOut)
	case len(entries) == 1:
		entry := entries[0]
		body = []string{v.subagentRow(shortSubagentID(entry.id)+" · "+entry.status, inner, v.Theme.Muted)}
		if entry.status == "dropped" && entry.task != "" {
			body = append(body, v.subagentRow("queued follow-up never started: "+entry.task, inner, v.Theme.Warning))
		}
		for _, detail := range v.subagentReportDetails(entry) {
			body = append(body, v.subagentRow(detail.text, inner, detail.color))
		}
	default:
		body = v.subagentReportListRows(entries, inner)
	}
	if !full {
		body = append(body, v.subagentRow("ctrl+o: details", inner, v.Theme.Muted))
	}
	return append(lines, v.liveRows(body, width)...), true
}

type subagentReportDetail struct {
	text  string
	color TerminalColor
}

func (v *View) subagentReportDetails(entry subagentReportEntry) []subagentReportDetail {
	var details []subagentReportDetail
	if message := oneLineToolLabel(entry.err); message != "" {
		details = append(details, subagentReportDetail{"error: " + message, v.Theme.Error})
	}
	if entry.undelivered > 0 {
		details = append(details, subagentReportDetail{"undelivered: " + codemodeCount(entry.undelivered, "follow-up"), v.Theme.Warning})
	}
	return details
}

// subagentReportListRows uses the columns of `subagent status`. Each agent's
// error and follow-up rows sit under it.
func (v *View) subagentReportListRows(entries []subagentReportEntry, width int) []string {
	list := make([]subagentEntry, len(entries))
	for i, entry := range entries {
		ref, known := v.subagentSpawns[entry.id]
		list[i] = subagentEntry{ID: entry.id, State: entry.status, Profile: ref.agent}
		// The last column identifies work the profile and ID cannot.
		if !known || entry.status == "dropped" {
			list[i].Model = entry.task
		}
	}
	rows := make([]string, 0, len(entries))
	for i, row := range v.subagentStatusEntryRows(list, list, width) {
		rows = append(rows, row)
		for _, detail := range v.subagentReportDetails(entries[i]) {
			rows = append(rows, "      "+v.Theme.FGColor(detail.color, truncateWithEllipsis(detail.text, max(1, width-6))))
		}
	}
	return rows
}
