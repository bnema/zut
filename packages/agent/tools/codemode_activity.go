package tools

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
)

const (
	codemodeMaxSteps     = 100
	codemodeMaxDiffBytes = 64 * 1024
	codemodeMaxErrorText = 400
)

// codemodeUntracked spots programs that write files or start processes without
// zut. It is a display hint: it can miss cases and is not a security check.
var codemodeUntracked = regexp.MustCompile(`\bsubprocess\b|\bos\.(system|popen|remove|unlink|rename|replace)\(|\bshutil\.|\.write_(text|bytes)\(|\bopen\(([^()\n]|\([^()\n]*\))*,\s*(mode\s*=\s*)?['"][rbt]*[wax+]`)

// codemodeChange accumulates what nested calls did to one file.
type codemodeChange struct {
	path           string
	added, removed int
	// counted is false when a call changed several files at once.
	counted     bool
	diagnostics string
}

type codemodeStep struct {
	provider.ToolStep
	// trial identifies the trial the call ran in, 0 for none.
	trial int
}

// codemodeActivity records nested calls for the user interface and for the
// change summary returned to the model.
type codemodeActivity struct {
	dir       string
	steps     []codemodeStep
	omitted   int
	diffBytes int
	changes   []codemodeChange
}

func (a *codemodeActivity) record(out core.NestedOutcome, trial int) {
	step := out.Step
	if a.diffBytes+len(step.Diff) > codemodeMaxDiffBytes {
		step.Diff = ""
	}
	a.diffBytes += len(step.Diff)
	if len(a.steps) == codemodeMaxSteps {
		a.dropStep()
	}
	a.steps = append(a.steps, codemodeStep{ToolStep: step, trial: trial})
	if out.Denied || out.Result.IsError {
		return
	}
	details, _ := out.Result.Details.(map[string]any)
	diagnostics, _ := details["diagnostics_summary"].(string)
	mutates := out.Result.Context.Mutates
	for _, path := range mutates {
		change := a.change(path)
		if len(mutates) == 1 {
			change.added += step.Added
			change.removed += step.Removed
			change.diagnostics = diagnostics
		} else {
			change.counted = false
		}
	}
}

// dropStep forgets the oldest step that neither changed a file nor failed.
func (a *codemodeActivity) dropStep() {
	index := 0
	for i, step := range a.steps {
		if step.Added+step.Removed == 0 && !step.IsError && !step.Denied {
			index = i
			break
		}
	}
	a.steps = append(a.steps[:index], a.steps[index+1:]...)
	a.omitted++
}

func (a *codemodeActivity) change(path string) *codemodeChange {
	for i := range a.changes {
		if a.changes[i].path == path {
			return &a.changes[i]
		}
	}
	a.changes = append(a.changes, codemodeChange{path: path, counted: true})
	return &a.changes[len(a.changes)-1]
}

// summary lists the files nested calls changed. It is part of every result,
// so a program that fails part-way still reports what it already changed.
func (a *codemodeActivity) summary(cwd string) string {
	var text strings.Builder
	for _, change := range a.changes {
		if text.Len() == 0 {
			text.WriteString("\nfiles changed:")
		}
		path := change.path
		if rel, err := filepath.Rel(cwd, path); err == nil && filepath.IsLocal(rel) {
			path = rel
		}
		text.WriteString("\n  " + path)
		if change.counted {
			fmt.Fprintf(&text, " +%d -%d", change.added, change.removed)
		}
		if change.diagnostics != "" {
			text.WriteString("\n    " + strings.ReplaceAll(change.diagnostics, "\n", "\n    "))
		}
	}
	return text.String()
}

// result builds the persisted display record. failure is the reason the
// program stopped, or empty when it succeeded.
func (a *codemodeActivity) result(code, failure string) *provider.ToolActivity {
	activity := &provider.ToolActivity{Dir: a.dir, Omitted: a.omitted, Untracked: codemodeUntracked.MatchString(code)}
	for _, step := range a.steps {
		activity.Steps = append(activity.Steps, step.ToolStep)
	}
	// A failed last call is already shown with its own output.
	if n := len(a.steps); failure != "" && (n == 0 || !a.steps[n-1].IsError && !a.steps[n-1].Denied) {
		activity.Error = codemodeUTF8Prefix(failure, codemodeMaxErrorText)
	}
	if len(activity.Steps) == 0 && !activity.Untracked && activity.Error == "" {
		return nil
	}
	return activity
}

// codemodeFailureReason condenses a failed run to one line.
func codemodeFailureReason(outcome pythonExecOutcome, timeoutSeconds int64) string {
	switch {
	case outcome.TimedOut:
		return fmt.Sprintf("timed out after %ds", timeoutSeconds)
	case outcome.Cancelled:
		return "cancelled"
	case outcome.ExitCode == 0:
		return ""
	}
	captured := strings.TrimSpace(outcome.Captured)
	if line := strings.TrimSpace(captured[strings.LastIndexByte(captured, '\n')+1:]); line != "" {
		return line
	}
	return fmt.Sprintf("exit %d", outcome.ExitCode)
}
