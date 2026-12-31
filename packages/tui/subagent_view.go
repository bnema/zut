package tui

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/bnema/zut/packages/provider"
)

// The structs in this file deliberately mirror only the display fields of the
// subagent tool's wire formats. packages/tui must not depend on packages/agent.
type subagentArgs struct {
	Action  string `json:"action"`
	Title   string `json:"title"`
	Task    string `json:"task"`
	Agent   string `json:"agent"`
	AgentID string `json:"agent_id"`
	Prompt  string `json:"prompt"`
}

type subagentEntry struct {
	ID               string `json:"agent_id"`
	State            string `json:"state"`
	Profile          string `json:"profile"`
	Provider         string `json:"provider"`
	Model            string `json:"model"`
	Reasoning        string `json:"reasoning"`
	Workspace        string `json:"workspace_mode"`
	Required         bool   `json:"required"`
	PendingFollowUps int    `json:"pending_followups"`
}

type subagentActivity struct {
	Phase string `json:"phase"`
	Tools []struct {
		Name string `json:"name"`
	} `json:"tools"`
}

type subagentSavedResult struct {
	Summary   string `json:"summary"`
	ErrorCode string `json:"error_code"`
}

type subagentWatchReport struct {
	Seconds  float64 `json:"observed_seconds"`
	EndState string  `json:"end_state"`
	Timeline []struct {
		State string `json:"state"`
	} `json:"timeline"`
	Truncated bool `json:"truncated"`
}

type subagentStatusResult struct {
	Agent    *subagentEntry       `json:"agent"`
	Agents   []subagentEntry      `json:"agents"`
	Total    *int                 `json:"total"`
	Activity *subagentActivity    `json:"activity"`
	Result   *subagentSavedResult `json:"result"`
	Watch    *subagentWatchReport `json:"watch"`
}

type subagentWaitOutcome struct {
	Seconds  int    `json:"seconds"`
	TimedOut bool   `json:"timed_out"`
	Status   string `json:"status"`
	Error    string `json:"error"`
}

type subagentActionResult struct {
	Action   string               `json:"action"`
	Delivery string               `json:"delivery"`
	Agent    *subagentEntry       `json:"agent"`
	Wait     *subagentWaitOutcome `json:"wait"`
}

type subagentSpawnResult struct {
	ID     string
	Fields map[string]string
}

func isSubagentToolName(name string) bool { return strings.EqualFold(name, "subagent") }

// subagentShortArgs is the partial-JSON-safe argument summary used by
// ShortArgs. It never falls back to serializing the argument object.
func subagentShortArgs(raw json.RawMessage) string {
	args := parseSubagentArgs(raw)
	label := subagentHeaderLabel(args, nil, false, 0)
	return truncateWithEllipsis(label, max(1, toolArgWidth()))
}

func parseSubagentArgs(raw json.RawMessage) subagentArgs {
	var args subagentArgs
	if json.Unmarshal(raw, &args) == nil {
		args.Action = strings.TrimSpace(args.Action)
		return args
	}
	text := string(raw)
	args.Action = strings.TrimSpace(subagentPartialField(text, "action"))
	args.Title = subagentPartialField(text, "title")
	args.Task = subagentPartialField(text, "task")
	args.Agent = subagentPartialField(text, "agent")
	args.AgentID = subagentPartialField(text, "agent_id")
	args.Prompt = subagentPartialField(text, "prompt")
	return args
}

func subagentPartialField(raw, field string) string {
	value, ok, _ := ExtractPartialStringField(raw, field)
	if !ok {
		return ""
	}
	return value
}

// subagentHeaderLabel builds the suffix after the tool name. A result entry
// enriches <who> with the profile when one is available. Spawn is different:
// its profile comes only from the arguments, and no profile means no <who>.
func subagentHeaderLabel(args subagentArgs, entry *subagentEntry, statusList bool, total int) string {
	action := oneLineToolLabel(args.Action)
	if action == "" {
		return ""
	}
	label := action
	who := ""
	if statusList {
		noun := "agents"
		if total == 1 {
			noun = "agent"
		}
		label += fmt.Sprintf(" · %d %s", total, noun)
	} else {
		switch action {
		case "spawn":
			who = oneLineToolLabel(args.Agent)
		default:
			if entry != nil {
				who = oneLineToolLabel(entry.Profile)
				if who == "" {
					who = shortSubagentID(entry.ID)
				}
			} else {
				who = shortSubagentID(args.AgentID)
			}
		}
		if who != "" {
			label += " " + who
		}
	}
	text := ""
	switch action {
	case "spawn":
		if text = firstSubagentLine(args.Title); text == "" {
			text = firstSubagentLine(args.Task)
		}
	case "resume":
		text = firstSubagentLine(args.Prompt)
	}
	if text != "" {
		label += " · " + text
	}
	return oneLineToolLabel(label)
}

func shortSubagentID(id string) string {
	id = oneLineToolLabel(sanitizeLine(id, codeTabStop))
	if visibleWidth(id) <= 8 {
		return id
	}
	return truncateToWidth(id, 8)
}

func firstSubagentLine(text string) string {
	for _, line := range splitLines(sanitizeText(text, codeTabStop)) {
		if line = strings.TrimSpace(line); line != "" {
			return oneLineToolLabel(line)
		}
	}
	return ""
}

// renderSubagent is shared by the live overlay and the final transcript.
// result is decoded only when done is true or result is non-empty. preview is
// always progress text, never a result; a done call ignores a stale preview.
func (v *View) renderSubagent(raw json.RawMessage, result, preview string, blocks []provider.Content, isError, done bool, width int) []string {
	args := parseSubagentArgs(raw)
	hasResult := done || result != ""
	if args.Action == "" && hasResult && !isError {
		args.Action = inferSubagentAction(result)
	}
	inner := flatToolBodyRenderWidth(width)

	var headerEntry *subagentEntry
	statusList, total := false, 0
	var spawn *subagentSpawnResult
	var status *subagentStatusResult
	var actionResult *subagentActionResult
	decoded := false
	if hasResult && !isError {
		switch args.Action {
		case "spawn":
			spawn, decoded = parseSubagentSpawnResult(result, args.Task)
		case "status":
			status, decoded = parseSubagentStatusResult(result)
		case "resume":
			actionResult, decoded = parseSubagentActionResult(result, "resumed")
		case "stop":
			actionResult, decoded = parseSubagentActionResult(result, "stop_requested")
		case "interrupt":
			actionResult, decoded = parseSubagentActionResult(result, "interrupt_requested")
		}
	}
	if status != nil {
		if status.Agent != nil {
			headerEntry = status.Agent
		} else {
			statusList = true
			total = subagentStatusTotal(status)
		}
	}
	if actionResult != nil {
		headerEntry = actionResult.Agent
	}

	label := v.subagentRenderLabel(args, headerEntry, statusList, total)
	stats := ""
	if isError {
		// A narrow header can clip the glyph; the error body row below is
		// never empty, so a failure always stays visible.
		stats = v.Theme.FGColor(v.Theme.Error, "✗")
	}
	lines := []string{toolHeaderLine(v.Theme, label, stats, width)}
	call := toolIdentity{name: "subagent", args: raw}
	if subagentBlocksHaveNonText(blocks) {
		// Images and other non-text content always use the complete generic
		// content renderer, exactly once, under the subagent header.
		body := v.subagentGenericContent(call, blocks, isError, width)
		if isError && strings.TrimSpace(result) == "" {
			// An image-only failure has no visible error text. Keep a clipped,
			// error-colored signal even when the header glyph is clipped.
			body = append([]string{toolBodyRow(v.Theme.FGColor(v.Theme.Error, "    error"), width)}, body...)
		}
		return append(lines, body...)
	}
	if isError {
		message := subagentErrorText(result)
		if message == "" {
			message = "error"
		}
		body := v.subagentWrappedBody(message, inner, v.Theme.Error)
		if v.ExpandAll {
			body = append(body, v.subagentArgumentRows(args, inner)...)
		}
		return append(lines, v.liveRows(body, width)...)
	}
	if !hasResult {
		var body []string
		if preview != "" {
			body = v.subagentWrappedBody(preview, inner, v.Theme.ToolOut)
		}
		if v.ExpandAll {
			// Pending expanded calls show progress and the complete instruction.
			body = append(body, v.subagentArgumentRows(args, inner)...)
		}
		return append(lines, v.liveRows(body, width)...)
	}
	if !decoded {
		if blocks == nil {
			blocks = []provider.Content{provider.TextBlock{Text: result}}
		}
		return append(lines, v.subagentGenericContent(call, blocks, false, width)...)
	}

	var body []string
	if v.ExpandAll {
		body = v.subagentExpandedBody(args, result, inner, spawn, status, actionResult)
	} else {
		body = v.subagentCollapsedBody(args, inner, spawn, status, actionResult)
	}
	return append(lines, v.liveRows(body, width)...)
}

// subagentGenericContent retains the generic bounded fallback for large or
// non-text results. It does not pre-render a huge text before collapsing it.
func (v *View) subagentGenericContent(call toolIdentity, blocks []provider.Content, isError bool, width int) []string {
	color := v.Theme.ToolOut
	if isError {
		color = v.Theme.Error
	}
	body := v.renderToolResultContent(call, blocks, width, color, "", 1, modeDefault)
	for idx, line := range body {
		body[idx] = toolBodyRow(line, width)
	}
	return body
}

func (v *View) subagentRenderLabel(args subagentArgs, entry *subagentEntry, statusList bool, total int) string {
	suffix := subagentHeaderLabel(args, entry, statusList, total)
	suffix = truncateWithEllipsis(suffix, max(1, toolArgWidth()))
	if suffix == "" {
		return "subagent"
	}
	return "subagent " + suffix
}

func subagentBlocksHaveNonText(blocks []provider.Content) bool {
	for _, block := range blocks {
		if _, ok := block.(provider.TextBlock); !ok {
			return true
		}
	}
	return false
}

func inferSubagentAction(output string) string {
	output = sanitizeText(output, codeTabStop)
	first := ""
	if lines := splitLines(output); len(lines) > 0 {
		first = strings.TrimSpace(lines[0])
	}
	if strings.HasPrefix(first, "spawned sub-agent ") {
		return "spawn"
	}
	var probe struct {
		Action string          `json:"action"`
		Agent  json.RawMessage `json:"agent"`
		Agents json.RawMessage `json:"agents"`
	}
	if json.Unmarshal([]byte(output), &probe) != nil {
		return ""
	}
	switch probe.Action {
	case "resumed":
		return "resume"
	case "stop_requested":
		return "stop"
	case "interrupt_requested":
		return "interrupt"
	}
	if probe.Action == "" && (probe.Agent != nil || probe.Agents != nil) {
		return "status"
	}
	return ""
}

func parseSubagentSpawnResult(output, task string) (*subagentSpawnResult, bool) {
	// Work on the original bytes until the task preview boundary is known.
	// sanitizeText would turn an invalid truncated rune into U+FFFD before we
	// could distinguish the producer's byte cut from task-authored text.
	lines := splitLines(output)
	if len(lines) < 4 {
		return nil, false
	}
	const idPrefix = "spawned sub-agent "
	if !strings.HasPrefix(lines[0], idPrefix) {
		return nil, false
	}
	id := oneLineToolLabel(sanitizeLine(strings.TrimPrefix(lines[0], idPrefix), codeTabStop))
	state, stateOK := subagentSpawnFixedField(lines[1], "state")
	workspace, workspaceOK := subagentSpawnFixedField(lines[2], "workspace")
	if id == "" || !stateOK || !workspaceOK || !strings.HasPrefix(lines[3], "task: ") {
		return nil, false
	}

	preview := subagentTaskPreview(task)
	metadataAt := subagentSpawnMetadataStart(lines[3:], preview)
	if metadataAt < 0 {
		return nil, false
	}
	result := &subagentSpawnResult{
		ID: id,
		Fields: map[string]string{
			"state":     state,
			"workspace": workspace,
		},
	}
	for _, line := range lines[3+metadataAt:] {
		if strings.TrimSpace(line) == "" {
			break // Model-facing guidance starts after the first blank line.
		}
		key, value, found := strings.Cut(line, ": ")
		if !found || key == "" || strings.TrimSpace(key) != key {
			return nil, false
		}
		if !subagentSpawnMetadataField(key) {
			return nil, false
		}
		// Each producer field is printed once. Never let task text or a
		// malformed duplicate accumulate into displayed metadata.
		if _, exists := result.Fields[key]; exists {
			return nil, false
		}
		result.Fields[key] = sanitizeLine(value, codeTabStop)
		if key == "error" || key == "final" || key == "partial" {
			break
		}
	}
	return result, true
}

func subagentSpawnFixedField(line, key string) (string, bool) {
	prefix := key + ": "
	if !strings.HasPrefix(line, prefix) {
		return "", false
	}
	value := strings.TrimPrefix(line, prefix)
	if value == "" || strings.Contains(value, "\n") {
		return "", false
	}
	return sanitizeLine(value, codeTabStop), true
}

// subagentTaskPreview mirrors the producer: trimmed task, at most 200 bytes,
// with an ASCII ellipsis appended when cut. The returned string may contain
// invalid UTF-8 at the cut, just like the producer's result before session
// serialization replaces it with U+FFFD.
func subagentTaskPreview(task string) string {
	task = strings.TrimSpace(task)
	if len(task) <= 200 {
		return task
	}
	return task[:197] + "..."
}

// subagentSpawnMetadataStart locates the first line after the task preview.
// It accepts both the original invalid-UTF-8 byte cut and its persisted
// U+FFFD form, but never searches for metadata-looking text inside the task.
func subagentSpawnMetadataStart(lines []string, preview string) int {
	for _, candidate := range subagentSpawnPreviewForms(preview) {
		if at := subagentSpawnMetadataStartExact(lines, candidate); at >= 0 {
			return at
		}
	}
	return -1
}

// subagentSpawnPreviewForms returns the exact producer bytes and their form
// after JSON string persistence. encoding/json replaces every invalid byte
// with U+FFFD, so a split four-byte rune can produce one to three replacements.
func subagentSpawnPreviewForms(preview string) []string {
	forms := []string{preview}
	encoded, err := json.Marshal(preview)
	if err != nil {
		return forms
	}
	var persisted string
	if json.Unmarshal(encoded, &persisted) == nil && persisted != preview {
		forms = append(forms, persisted)
	}
	return forms
}

func subagentSpawnMetadataStartExact(lines []string, preview string) int {
	const prefix = "task: "
	if len(lines) == 0 || !strings.HasPrefix(lines[0], prefix) {
		return -1
	}
	previewLines := splitLines(preview)
	if len(previewLines) == 0 || len(lines) < len(previewLines) {
		return -1
	}
	for idx, part := range previewLines {
		line := lines[idx]
		if idx == 0 {
			line = strings.TrimPrefix(line, prefix)
		}
		if line != part {
			return -1
		}
	}
	if len(lines) > len(previewLines) {
		return len(previewLines)
	}
	return -1
}

func subagentSpawnMetadataField(key string) bool {
	switch key {
	case "agent", "model", "provider", "reasoning", "required", "wait", "error", "partial", "final", "report_delivery", "context":
		return true
	}
	return false
}

func parseSubagentStatusResult(output string) (*subagentStatusResult, bool) {
	var result subagentStatusResult
	if json.Unmarshal([]byte(output), &result) != nil {
		return nil, false
	}
	if result.Agent == nil && result.Agents == nil {
		return nil, false
	}
	if result.Agent != nil && strings.TrimSpace(result.Agent.ID) == "" {
		return nil, false
	}
	for _, entry := range result.Agents {
		if strings.TrimSpace(entry.ID) == "" {
			return nil, false
		}
	}
	if result.Total != nil && (*result.Total < len(result.Agents) || (*result.Total > 0 && len(result.Agents) == 0)) {
		return nil, false
	}
	return &result, true
}

func parseSubagentActionResult(output, wantAction string) (*subagentActionResult, bool) {
	var result subagentActionResult
	if json.Unmarshal([]byte(output), &result) != nil || result.Action != wantAction || result.Agent == nil || strings.TrimSpace(result.Agent.ID) == "" {
		return nil, false
	}
	return &result, true
}

func subagentStatusTotal(result *subagentStatusResult) int {
	total := len(result.Agents)
	if result.Total != nil {
		total = *result.Total
	}
	return max(total, len(result.Agents))
}

func subagentErrorText(output string) string {
	text := strings.TrimSpace(sanitizeText(output, terminalTabStop))
	text = strings.TrimSpace(strings.TrimPrefix(text, "subagent:"))
	return text
}

func (v *View) subagentCollapsedBody(args subagentArgs, width int, spawn *subagentSpawnResult, status *subagentStatusResult, action *subagentActionResult) []string {
	var rows []string
	overflow := false
	switch {
	case spawn != nil:
		rows = v.subagentSpawnRows(spawn, width)
	case status != nil:
		rows, overflow = v.subagentStatusRows(status, width)
	case action != nil:
		rows = v.subagentActionRows(args.Action, action, width)
	}
	if overflow {
		return rows // The status list footer replaces ctrl+o: details.
	}
	return append(rows, v.subagentRow("ctrl+o: details", width, v.Theme.Muted))
}

func (v *View) subagentSpawnRows(result *subagentSpawnResult, width int) []string {
	parts := []string{shortSubagentID(result.ID)}
	if state := result.Fields["state"]; state != "" {
		parts = append(parts, state)
	}
	if _, required := result.Fields["required"]; required {
		parts = append(parts, "required")
	}
	rows := []string{v.subagentRow(strings.Join(parts, " · "), width, v.Theme.Muted)}
	model := result.Fields["model"]
	if reasoning := result.Fields["reasoning"]; reasoning != "" {
		model += " (" + reasoning + ")"
	}
	workspace := result.Fields["workspace"]
	if workspace != "" {
		if model != "" {
			model += " · "
		}
		model += workspace + " workspace"
	}
	if model != "" {
		rows = append(rows, v.subagentRow(model, width, v.Theme.Muted))
	}
	if wait := result.Fields["wait"]; strings.HasPrefix(wait, "timed out") {
		rows = append(rows, v.subagentRow("wait: "+wait, width, v.Theme.Warning))
	}
	if message := result.Fields["error"]; message != "" {
		rows = append(rows, v.subagentRow("error: "+message, width, v.Theme.Error))
	}
	return rows
}

func (v *View) subagentStatusRows(result *subagentStatusResult, width int) ([]string, bool) {
	single := result.Agent != nil
	entries := result.Agents
	if single {
		entries = []subagentEntry{*result.Agent}
	}
	returned := len(entries)
	visible := entries
	hidden := 0
	if !single && returned > ToolCollapsePreview {
		visible = entries[:ToolCollapsePreview]
		hidden = returned - len(visible)
	}
	rows := v.subagentStatusEntryRows(entries, visible, width)
	if single {
		entry := result.Agent
		if result.Activity != nil {
			activity := "activity: " + oneLineToolLabel(result.Activity.Phase)
			names := make([]string, 0, len(result.Activity.Tools))
			for _, tool := range result.Activity.Tools {
				if name := oneLineToolLabel(tool.Name); name != "" {
					names = append(names, name)
				}
			}
			if len(names) > 0 {
				activity += " · " + strings.Join(names, ", ")
			}
			rows = append(rows, v.subagentRow(activity, width, v.Theme.Muted))
		}
		if result.Watch != nil {
			rows = append(rows, v.subagentRow(subagentWatchSummary(result.Watch), width, v.Theme.Muted))
		}
		if entry.PendingFollowUps > 0 {
			rows = append(rows, v.subagentRow(fmt.Sprintf("pending follow-ups: %d", entry.PendingFollowUps), width, v.Theme.Muted))
		}
		if result.Result != nil {
			switch {
			case result.Result.ErrorCode != "":
				rows = append(rows, v.subagentRow("error: "+firstSubagentLine(result.Result.ErrorCode), width, v.Theme.Error))
			case firstSubagentLine(result.Result.Summary) != "":
				rows = append(rows, v.subagentRow("result: "+firstSubagentLine(result.Result.Summary), width, v.Theme.Muted))
			}
		}
	}
	if hidden > 0 {
		rows = append(rows, toolCollapseFooter(v.Theme, hidden, returned))
	}
	rows = append(rows, v.subagentUnlistedAgentsRows(result, width)...)
	return rows, hidden > 0
}

func subagentWatchSummary(report *subagentWatchReport) string {
	seconds := strconv.FormatFloat(report.Seconds, 'f', -1, 64)
	parts := []string{
		"watched " + seconds + "s",
		codemodeCount(max(0, len(report.Timeline)-1), "change"),
	}
	if report.EndState != "" {
		parts = append(parts, oneLineToolLabel(report.EndState))
	}
	if report.Truncated {
		parts = append(parts, "truncated")
	}
	return strings.Join(parts, " · ")
}

func (v *View) subagentUnlistedAgentsRows(result *subagentStatusResult, width int) []string {
	if result.Agent != nil || result.Total == nil {
		return nil
	}
	unlisted := *result.Total - len(result.Agents)
	if unlisted <= 0 {
		return nil
	}
	noun := "agents"
	if unlisted == 1 {
		noun = "agent"
	}
	return []string{v.subagentRow(fmt.Sprintf("%d more %s not listed", unlisted, noun), width, v.Theme.Muted)}
}

func (v *View) subagentStatusEntryRows(entries, visible []subagentEntry, width int) []string {
	idWidth, profileWidth, stateWidth := 0, 0, 0
	// Compute columns from the complete decoded list, not just the visible
	// window, so scrolling the collapsed window cannot change alignment.
	// Expanded mode intentionally switches to full metadata rows.
	for _, entry := range entries {
		idWidth = max(idWidth, visibleWidth(shortSubagentID(entry.ID)))
		profileWidth = max(profileWidth, visibleWidth(oneLineToolLabel(entry.Profile)))
		stateWidth = max(stateWidth, visibleWidth(oneLineToolLabel(entry.State)))
	}
	// One cell of padding in each flexible column plus the single separating
	// space gives the same columns as the compact status examples.
	profileWidth++
	stateWidth++
	rows := make([]string, 0, len(visible))
	for _, entry := range visible {
		id := shortSubagentID(entry.ID)
		profile := oneLineToolLabel(entry.Profile)
		state := oneLineToolLabel(entry.State)
		model := oneLineToolLabel(entry.Model)
		text := padSubagentCell(id, idWidth) + " " +
			padSubagentCell(profile, profileWidth) + " " +
			padSubagentCell(state, stateWidth) + " " + model
		text = strings.TrimRight(text, " ")
		glyph, known := v.subagentStateGlyph(entry.State)
		room := max(1, width-4-visibleWidth(glyph)-1)
		if !known {
			// Unknown states have no glyph, but retain the glyph-plus-space
			// column after toolBodyLine trims two of these four spaces.
			rows = append(rows, "    "+v.Theme.FGColor(v.Theme.Muted, "    "+truncateWithEllipsis(text, max(1, width-8))))
			continue
		}
		rows = append(rows, "    "+glyph+" "+v.Theme.FGColor(v.Theme.ToolOut, truncateWithEllipsis(text, room)))
	}
	return rows
}

func padSubagentCell(text string, width int) string {
	return text + strings.Repeat(" ", max(0, width-visibleWidth(text)))
}

func (v *View) subagentStateGlyph(state string) (string, bool) {
	switch state {
	case "completed":
		return v.Theme.FGColor(v.Theme.Tool, "✓"), true
	case "failed":
		return v.Theme.FGColor(v.Theme.Error, "✗"), true
	case "queued", "running":
		return v.Theme.FGColor(v.Theme.Accent, "◌"), true
	case "idle":
		return v.Theme.FGColor(v.Theme.Muted, "□"), true
	case "stopped", "interrupted", "dropped", "budget_exhausted":
		return v.Theme.FGColor(v.Theme.Warning, "⊘"), true
	default:
		return "", false
	}
}

func (v *View) subagentStateColor(state string) TerminalColor {
	switch state {
	case "completed":
		return v.Theme.Tool
	case "failed":
		return v.Theme.Error
	case "queued", "running":
		return v.Theme.Accent
	case "stopped", "interrupted":
		return v.Theme.Warning
	default:
		return v.Theme.Muted
	}
}

func (v *View) subagentActionRows(actionName string, result *subagentActionResult, width int) []string {
	entry := result.Agent
	parts := []string{shortSubagentID(entry.ID)}
	switch actionName {
	case "resume":
		if result.Delivery != "" {
			parts = append(parts, result.Delivery)
		}
		if entry.State != "" {
			parts = append(parts, entry.State)
		}
	default:
		parts = append(parts, strings.ReplaceAll(result.Action, "_", " "))
	}
	rows := []string{v.subagentRow(strings.Join(parts, " · "), width, v.Theme.Muted)}
	if result.Wait != nil {
		wait := result.Wait
		switch {
		case wait.TimedOut:
			rows = append(rows, v.subagentRow(fmt.Sprintf("wait: timed out after %d seconds", wait.Seconds), width, v.Theme.Warning))
		case wait.Status != "":
			rows = append(rows, v.subagentRow("wait: "+wait.Status, width, v.subagentStateColor(wait.Status)))
		}
		if wait.Error != "" {
			rows = append(rows, v.subagentRow("error: "+wait.Error, width, v.Theme.Error))
		}
	}
	return rows
}

func (v *View) subagentExpandedBody(args subagentArgs, output string, width int, spawn *subagentSpawnResult, status *subagentStatusResult, action *subagentActionResult) []string {
	var entries []subagentEntry
	switch {
	case spawn != nil:
		entry := subagentEntry{
			ID: spawn.ID, State: spawn.Fields["state"], Profile: spawn.Fields["agent"],
			Provider: spawn.Fields["provider"], Model: spawn.Fields["model"], Reasoning: spawn.Fields["reasoning"],
			Workspace: spawn.Fields["workspace"],
		}
		_, entry.Required = spawn.Fields["required"]
		entries = []subagentEntry{entry}
	case status != nil:
		if status.Agent != nil {
			entries = []subagentEntry{*status.Agent}
		} else {
			entries = status.Agents
		}
	case action != nil:
		entries = []subagentEntry{*action.Agent}
	}
	var rows []string
	for _, entry := range entries {
		rows = append(rows, v.subagentExpandedEntryRows(entry, width)...)
	}
	if status != nil {
		rows = append(rows, v.subagentUnlistedAgentsRows(status, width)...)
	}
	rows = append(rows, v.subagentArgumentRows(args, width)...)
	if strings.TrimSpace(output) != "" {
		rows = append(rows, v.subagentRow("output:", width, v.Theme.Muted))
		formatted := output
		if json.Valid([]byte(output)) {
			var indented bytes.Buffer
			if json.Indent(&indented, []byte(output), "", "  ") == nil {
				formatted = indented.String()
			}
		}
		rows = append(rows, v.subagentWrappedBody(formatted, width, v.Theme.ToolOut)...)
	}
	return rows
}

func (v *View) subagentExpandedEntryRows(entry subagentEntry, width int) []string {
	parts := []string{"id: " + oneLineToolLabel(entry.ID)}
	if entry.State != "" {
		parts = append(parts, "state: "+oneLineToolLabel(entry.State))
	}
	if entry.Profile != "" {
		parts = append(parts, "profile: "+oneLineToolLabel(entry.Profile))
	}
	if entry.Required {
		parts = append(parts, "required")
	}
	if entry.PendingFollowUps > 0 {
		parts = append(parts, fmt.Sprintf("pending follow-ups: %d", entry.PendingFollowUps))
	}
	rows := v.subagentWrappedBody(strings.Join(parts, " · "), width, v.Theme.FG)
	metadata := make([]string, 0, 4)
	for _, item := range []struct{ label, value string }{
		{"provider", entry.Provider}, {"model", entry.Model}, {"reasoning", entry.Reasoning}, {"workspace", entry.Workspace},
	} {
		if value := oneLineToolLabel(item.value); value != "" {
			metadata = append(metadata, item.label+": "+value)
		}
	}
	if len(metadata) > 0 {
		rows = append(rows, v.subagentWrappedBody(strings.Join(metadata, " · "), width, v.Theme.Muted)...)
	}
	return rows
}

func (v *View) subagentArgumentRows(args subagentArgs, width int) []string {
	label, text := "task", args.Task
	if args.Action == "resume" {
		label, text = "prompt", args.Prompt
	}
	if strings.TrimSpace(text) == "" {
		return nil
	}
	rows := []string{v.subagentRow(label+":", width, v.Theme.Muted)}
	return append(rows, v.subagentWrappedBody(text, width, v.Theme.FG)...)
}

// subagentRow is a collapsed, single-line body row. liveRows applies the
// shared outer gutter and performs the final terminal-width clip.
func (v *View) subagentRow(text string, width int, color TerminalColor) string {
	text = oneLineToolLabel(text)
	return "    " + v.Theme.FGColor(color, truncateWithEllipsis(text, max(1, width-4)))
}

// subagentWrappedBody preserves every sanitized output line and wraps long
// lines instead of truncating them. It is used for expanded output and errors.
func (v *View) subagentWrappedBody(text string, width int, color TerminalColor) []string {
	var rows []string
	for _, line := range splitLines(sanitizeText(text, terminalTabStop)) {
		for _, wrapped := range wrapLine(line, max(1, width-4), "") {
			rows = append(rows, "    "+v.Theme.FGColor(color, wrapped))
		}
	}
	return rows
}
