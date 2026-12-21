package tui

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/bnema/zut/packages/provider"
)

const (
	codemodeVerbWidth = 9
	// codemodeOutputRows bounds the visible end of a failed step's output.
	codemodeOutputRows = 8
)

func isCodemodeTool(name string) bool { return name == "codemode" }

// codemodeVerbs maps nested tools to what they did, and what they are doing.
var codemodeVerbs = map[string][2]string{
	"read":       {"Read", "Reading"},
	"edit":       {"Edited", "Editing"},
	"write":      {"Wrote", "Writing"},
	"bash":       {"Ran", "Running"},
	"grep":       {"Searched", "Searching"},
	"glob":       {"Searched", "Searching"},
	"ast":        {"Searched", "Searching"},
	"web_search": {"Searched", "Searching"},
}

func codemodeVerb(step provider.ToolStep, running bool) string {
	verbs, ok := codemodeVerbs[step.Name]
	switch {
	case !ok:
		return oneLineToolLabel(step.Name)
	case running:
		return verbs[1]
	case step.Added+step.Removed > 0 && step.Name == "ast":
		return codemodeVerbs["edit"][0]
	}
	return verbs[0]
}

func codemodeFailed(step provider.ToolStep) bool { return step.IsError || step.Denied }

func codemodeChanged(step provider.ToolStep) bool {
	return step.Added+step.Removed > 0 && !codemodeFailed(step)
}

// codemodeHeaderStats is the outcome shown after the title.
func codemodeHeaderStats(th Theme, isError bool, timing *provider.ToolTiming) string {
	glyph := th.FGColor(th.Tool, "✓")
	if isError {
		glyph = th.FGColor(th.Error, "✗")
	}
	if timing != nil {
		if elapsed := codemodeDuration(timing.Duration); elapsed != "" {
			glyph += " " + th.FGColor(th.Muted, elapsed)
		}
	}
	return glyph
}

// codemodeDuration hides durations too short to matter.
func codemodeDuration(d time.Duration) string {
	if d < time.Second {
		return ""
	}
	return d.Truncate(time.Second).String()
}

// renderCodemodeLive shows the steps of a program that is still running.
func (v *View) renderCodemodeLive(tc ToolCallView, label string, width int) []string {
	stats := ""
	if elapsed := codemodeDuration(tc.Elapsed); elapsed != "" {
		stats = v.Theme.FGColor(v.Theme.Muted, elapsed)
	}
	lines := []string{toolHeaderLine(v.Theme, label, stats, width)}
	inner := flatToolBodyRenderWidth(width)
	var body []string
	if tc.Activity != nil {
		body = v.codemodeSteps(tc.Activity, inner, false)
	}
	for _, step := range tc.Running {
		step.DurationMS = tc.StepElapsed.Milliseconds()
		body = append(body, v.codemodeStepRow(step, "", inner, true))
	}
	return append(lines, v.liveRows(body, width)...)
}

// renderCodemodeResult shows a finished program. It stays folded to what
// changed unless something failed; ExpandAll adds diffs, code, and output.
func (v *View) renderCodemodeResult(activity *provider.ToolActivity, args json.RawMessage, output string, isError bool, width int) []string {
	var body []string
	warn := func(text string) {
		body = append(body, "    "+v.Theme.FGColor(v.Theme.Warning, truncateWithEllipsis("⚠ "+text, max(1, width-4))))
	}
	if v.ExpandAll || isError {
		if activity.Dir != "" {
			body = append(body, "    "+v.Theme.FGColor(v.Theme.Muted, truncateWithEllipsis("in "+oneLineToolLabel(activity.Dir), max(1, width-4))))
		}
		body = append(body, v.codemodeSteps(activity, width, v.ExpandAll)...)
	} else {
		if summary := v.codemodeSummary(activity); summary != "" {
			body = append(body, "    "+clipToolRow(summary, max(1, width-4)))
		}
		for _, step := range activity.Steps {
			if codemodeFailed(step) {
				body = append(body, v.codemodeStepRow(step, activity.Dir, width, false))
				body = append(body, v.codemodeStepOutput(step, width, false)...)
			}
		}
	}
	if activity.Error != "" {
		body = append(body, "    "+v.Theme.FGColor(v.Theme.Error, truncateWithEllipsis("✗ "+oneLineToolLabel(activity.Error), max(1, width-4))))
	}
	if files, _, _ := codemodeChanges(activity); isError && files > 0 {
		verb := "files stay"
		if files == 1 {
			verb = "file stays"
		}
		warn(fmt.Sprintf("%d %s changed", files, verb))
	}
	if activity.Untracked {
		warn("plain Python file or process calls are not listed")
	}
	if !v.ExpandAll {
		return append(body, "    "+v.Theme.FGColor(v.Theme.Muted, "ctrl+o: details"))
	}
	var program struct {
		Code string `json:"code"`
	}
	if json.Unmarshal(args, &program) == nil && program.Code != "" {
		code := strings.Trim(program.Code, "\n")
		body = append(body, "", v.codemodeSection("Python code", code))
		body = append(body, v.renderRawFile(code, "program.py", 1)...)
	}
	if output = strings.TrimSpace(output); output != "" {
		body = append(body, "", v.codemodeSection("Output sent to the agent", output))
		// Plain rows: the text mixes program output with zut's own report, so
		// the diff and file detection used for other tools would misread it.
		for _, line := range splitLines(sanitizeText(output, terminalTabStop)) {
			for _, row := range wrapLine(line, max(4, width-4), "") {
				body = append(body, "    "+v.Theme.FGColor(v.Theme.ToolOut, row))
			}
		}
	}
	return body
}

func (v *View) codemodeSection(name, text string) string {
	return "    " + v.Theme.FGColor(v.Theme.FG, name) + v.Theme.FGColor(v.Theme.Muted, " ("+codemodeCount(strings.Count(text, "\n")+1, "line")+")")
}

func codemodeCount(n int, noun string) string {
	switch {
	case n == 1:
		return "1 " + noun
	case strings.HasSuffix(noun, "ch"):
		return fmt.Sprintf("%d %ses", n, noun)
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

// codemodeChanges counts the files that remain changed and their lines.
func codemodeChanges(activity *provider.ToolActivity) (files, added, removed int) {
	seen := map[string]bool{}
	for _, step := range activity.Steps {
		if !codemodeChanged(step) || step.Reverted {
			continue
		}
		seen[step.Target] = true
		added += step.Added
		removed += step.Removed
	}
	return len(seen), added, removed
}

func (v *View) codemodeSummary(activity *provider.ToolActivity) string {
	muted := func(s string) string { return v.Theme.FGColor(v.Theme.Muted, s) }
	var parts []string
	if files, added, removed := codemodeChanges(activity); files > 0 {
		parts = append(parts, v.Theme.FGColor(v.Theme.FG, codemodeCount(files, "file")+" changed")+" "+v.codemodeLineStats(added, removed))
	}
	reads, searches, commands, others, undone := 0, 0, 0, 0, 0
	for _, step := range activity.Steps {
		switch {
		case codemodeFailed(step):
		case codemodeChanged(step):
			if step.Reverted {
				undone++
			}
		case codemodeVerb(step, false) == "Read":
			reads++
		case codemodeVerb(step, false) == "Searched":
			searches++
		case step.Name == "bash":
			commands++
		default:
			others++
		}
	}
	for _, count := range []struct {
		n    int
		noun string
	}{{undone, "undone edit"}, {commands, "command"}, {reads, "read"}, {searches, "search"}, {others + activity.Omitted, "other call"}} {
		if count.n > 0 {
			parts = append(parts, muted(codemodeCount(count.n, count.noun)))
		}
	}
	return strings.Join(parts, muted(" · "))
}

func (v *View) codemodeLineStats(added, removed int) string {
	var parts []string
	if added > 0 {
		parts = append(parts, v.Theme.FGColor(v.Theme.Tool, fmt.Sprintf("+%d", added)))
	}
	if removed > 0 {
		parts = append(parts, v.Theme.FGColor(v.Theme.Error, fmt.Sprintf("-%d", removed)))
	}
	return strings.Join(parts, " ")
}

// codemodeSteps lists finished steps in order. Unless expanded, runs of
// successful reads or searches share one row.
func (v *View) codemodeSteps(activity *provider.ToolActivity, width int, expanded bool) []string {
	var rows []string
	if activity.Omitted > 0 {
		rows = append(rows, "    "+v.Theme.FGColor(v.Theme.Muted, "… "+codemodeCount(activity.Omitted, "earlier call")))
	}
	groupable := func(step provider.ToolStep) bool {
		verb := codemodeVerb(step, false)
		return !expanded && !codemodeFailed(step) && !codemodeChanged(step) && (verb == "Read" || verb == "Searched")
	}
	steps := activity.Steps
	for i := 0; i < len(steps); {
		step, end := steps[i], i+1
		for groupable(step) && end < len(steps) && groupable(steps[end]) && codemodeVerb(steps[end], false) == codemodeVerb(step, false) {
			end++
		}
		if count := end - i; count > 1 {
			noun := "file"
			if codemodeVerb(step, false) == "Searched" {
				noun = "time"
			}
			step = provider.ToolStep{Name: step.Name, Target: codemodeCount(count, noun)}
		}
		rows = append(rows, v.codemodeStepRow(step, activity.Dir, width, false))
		if expanded && step.Diff != "" {
			rows = append(rows, v.renderUnifiedDiff(step.Diff, width, step.Target)...)
		}
		if codemodeFailed(step) {
			rows = append(rows, v.codemodeStepOutput(step, width, expanded)...)
		}
		i = end
	}
	return rows
}

func (v *View) codemodeStepRow(step provider.ToolStep, dir string, width int, running bool) string {
	th := v.Theme
	glyph := th.FGColor(th.Tool, "✓")
	var notes []string
	if stats := v.codemodeLineStats(step.Added, step.Removed); stats != "" && !codemodeFailed(step) {
		notes = append(notes, stats)
	}
	switch {
	case running:
		glyph = th.FGColor(th.Spinner, "◌")
	case step.Denied:
		glyph = th.FGColor(th.Warning, "⊘")
		notes = append(notes, th.FGColor(th.Warning, "denied"))
	case step.IsError:
		glyph = th.FGColor(th.Error, "✗")
		if step.ExitCode != nil {
			notes = append(notes, th.FGColor(th.Error, fmt.Sprintf("exit %d", *step.ExitCode)))
		}
	case step.Reverted:
		glyph = th.FGColor(th.Muted, "↺")
		notes = append(notes, th.FGColor(th.Muted, "undone"))
	}
	if elapsed := codemodeDuration(time.Duration(step.DurationMS) * time.Millisecond); elapsed != "" {
		notes = append(notes, th.FGColor(th.Muted, elapsed))
	}
	verb := codemodeVerb(step, running)
	if pad := codemodeVerbWidth - visibleWidth(verb); pad > 0 {
		verb += strings.Repeat(" ", pad)
	}
	suffix := ""
	if len(notes) > 0 {
		suffix = "  " + strings.Join(notes, " ")
	}
	target := codemodeTarget(step.Target, dir)
	room := width - 4 - visibleWidth("✓ "+verb+" ") - visibleWidth(suffix)
	return "    " + glyph + " " + th.FGColor(th.FG, verb) + " " + th.FGColor(th.ToolOut, truncateWithEllipsis(target, max(4, room))) + suffix
}

// codemodeTarget shortens absolute paths so the file name stays visible.
func codemodeTarget(target, dir string) string {
	if filepath.IsAbs(target) && !strings.ContainsAny(target, " \t\n") {
		if rel, err := filepath.Rel(dir, target); dir != "" && err == nil && filepath.IsLocal(rel) {
			target = rel
		} else if parts := strings.Split(filepath.ToSlash(target), "/"); len(parts) > 4 {
			target = "…/" + strings.Join(parts[len(parts)-3:], "/")
		}
	}
	return oneLineToolLabel(target)
}

func (v *View) codemodeStepOutput(step provider.ToolStep, width int, expanded bool) []string {
	if strings.TrimSpace(step.Output) == "" {
		return nil
	}
	lines := splitLines(sanitizeText(step.Output, terminalTabStop))
	if !expanded && len(lines) > codemodeOutputRows {
		lines = lines[len(lines)-codemodeOutputRows:]
	}
	rows := make([]string, 0, len(lines))
	for _, line := range lines {
		rows = append(rows, "    "+v.Theme.FGColor(v.Theme.Muted, "│ ")+v.Theme.FGColor(v.Theme.ToolOut, truncateWithEllipsis(line, max(4, width-6))))
	}
	return rows
}
