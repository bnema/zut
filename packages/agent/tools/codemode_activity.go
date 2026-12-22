package tools

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
)

const (
	codemodeMaxSteps            = 100
	codemodeMaxDiffBytes        = 64 * 1024
	codemodeMaxErrorText        = 400
	codemodeMaxSummaryFiles     = 50
	codemodeMaxDiagnosticsBytes = 8 * 1024
)

// codemodeUntracked spots programs that write files or start processes without
// zut. It is only a hint for the user and the model: it can miss cases, match
// text inside strings, and is not a security check.
var codemodeUntracked = regexp.MustCompile(`\bsubprocess[ \t]*\.[ \t]*\w+[ \t]*\(|\bfrom[ \t]+subprocess[ \t]+import\b|\bos\.(system|popen|remove|unlink|rename|replace)\(|\bshutil\.(copy\w*|move|rmtree|make_archive|unpack_archive|chown)\(|\.write_(text|bytes)\(|\bopen\(([^()\n]|\([^()\n]*\))*,\s*(mode\s*=\s*)?['"][rbt]*[wax+]`)

// codemodeUntrackedNote steers the model back to calls the user can follow. It
// is conditional because codemodeUntracked can match harmless text.
const codemodeUntrackedNote = "\nnote: if this program changed files or ran commands with plain Python, use zut.edit, zut.tools.write, or zut.sh next time if available: zut records those calls as steps and applies configured guards."

// codemodeChange accumulates what nested calls did to one file.
type codemodeChange struct {
	// path is how the first call named the file, target its resolved name.
	path, target   string
	added, removed int
	// uncounted is set when a call did not report this file's line counts.
	uncounted   bool
	diagnostics string
}

type codemodeStep struct {
	provider.ToolStep
	// trial identifies the trial the call ran in, 0 for none.
	trial int
	// targets are the resolved files the call changed.
	targets []string
}

func (s codemodeStep) failed() bool { return s.IsError || s.Denied }

// codemodeActivity records nested calls for the user interface and for the
// change summary returned to the model.
type codemodeActivity struct {
	dir                    string
	steps                  []codemodeStep
	omitted, omittedFailed int
	diffBytes              int
	changes                []codemodeChange
	added, removed         int
}

func (a *codemodeActivity) record(out core.NestedOutcome, trial int) {
	step := codemodeStep{ToolStep: out.Step, trial: trial}
	step.Dir = a.dir
	// A failed call can still have changed files before it stopped.
	mutates := out.Result.Context.Mutates
	details, _ := out.Result.Details.(map[string]any)
	diagnostics, _ := details["diagnostics_summary"].(string)
	for _, path := range mutates {
		target := codemodeResolve("", path)
		step.targets = append(step.targets, target)
		change := a.change(path, target)
		if len(mutates) == 1 {
			change.diagnostics = diagnostics
		}
		if len(mutates) > 1 || step.Added+step.Removed == 0 {
			change.uncounted = true
			continue
		}
		change.added += step.Added
		change.removed += step.Removed
	}
	if len(mutates) > 0 {
		a.added += step.Added
		a.removed += step.Removed
	}
	if len(a.steps) == codemodeMaxSteps {
		a.dropStep()
	}
	if a.diffBytes+len(step.Diff) > codemodeMaxDiffBytes {
		step.Diff = ""
	}
	a.diffBytes += len(step.Diff)
	a.steps = append(a.steps, step)
}

// dropStep forgets the oldest step that neither changed a file nor failed.
func (a *codemodeActivity) dropStep() {
	index := 0
	for i, step := range a.steps {
		if len(step.targets) == 0 && !step.failed() {
			index = i
			break
		}
	}
	a.omitted++
	if a.steps[index].failed() {
		a.omittedFailed++
	}
	a.diffBytes -= len(a.steps[index].Diff)
	a.steps = append(a.steps[:index], a.steps[index+1:]...)
}

func (a *codemodeActivity) change(path, target string) *codemodeChange {
	for i := range a.changes {
		if a.changes[i].target == target {
			return &a.changes[i]
		}
	}
	a.changes = append(a.changes, codemodeChange{path: path, target: target})
	return &a.changes[len(a.changes)-1]
}

// summary lists the files nested calls changed. It is part of every result,
// so a program that fails part-way still reports what it already changed.
func (a *codemodeActivity) summary(cwd string) string {
	if len(a.changes) == 0 {
		return ""
	}
	var text strings.Builder
	text.WriteString("\nfiles changed:")
	diagnosticsLeft := codemodeMaxDiagnosticsBytes
	for i, change := range a.changes {
		if i == codemodeMaxSummaryFiles {
			fmt.Fprintf(&text, "\n  ... and %d more", len(a.changes)-i)
			break
		}
		path := change.path
		if rel, err := filepath.Rel(cwd, path); err == nil && filepath.IsLocal(rel) {
			path = rel
		}
		text.WriteString("\n  " + path)
		if !change.uncounted {
			fmt.Fprintf(&text, " +%d -%d", change.added, change.removed)
		}
		if change.diagnostics == "" {
			continue
		}
		if len(change.diagnostics) > diagnosticsLeft {
			text.WriteString("\n    (diagnostics omitted; run lsp diagnostics on this file)")
			continue
		}
		diagnosticsLeft -= len(change.diagnostics)
		text.WriteString("\n    " + strings.ReplaceAll(change.diagnostics, "\n", "\n    "))
	}
	return text.String()
}

// mutates names the files that remain changed.
func (a *codemodeActivity) mutates() []string {
	var paths []string
	for _, change := range a.changes {
		paths = append(paths, change.path)
	}
	return paths
}

// result builds the persisted display record; core drops it when empty. failure is the reason the
// program stopped, or empty when it succeeded.
func (a *codemodeActivity) result(code, failure string) *provider.ToolActivity {
	activity := &provider.ToolActivity{
		Files: len(a.changes), Added: a.added, Removed: a.removed,
		Omitted: a.omitted, OmittedFailed: a.omittedFailed,
		Untracked: codemodeUntracked.MatchString(code), Error: codemodeUTF8Prefix(failure, codemodeMaxErrorText),
	}
	for _, step := range a.steps {
		activity.Steps = append(activity.Steps, step.ToolStep)
	}
	return activity
}

// codemodeException is the uncaught exception reported by the prelude.
type codemodeException struct {
	Message string `json:"message"`
	// Nested is set when a failed nested call raised it.
	Nested bool `json:"nested"`
}

// failureReason says why the program stopped. It is empty when the last step
// already shows the cause.
func (b *codemodeBridge) failureReason(outcome pythonExecOutcome, timeoutSeconds int64) string {
	var reasons []string
	last := len(b.activity.steps) - 1
	lastFailed := last >= 0 && b.activity.steps[last].failed()
	switch {
	case outcome.TimedOut:
		reasons = append(reasons, fmt.Sprintf("timed out after %ds", timeoutSeconds))
	case outcome.Cancelled:
		reasons = append(reasons, "cancelled")
	case outcome.ExitCode == 0:
	case b.exception.Message != "":
		if !b.exception.Nested || !lastFailed {
			reasons = append(reasons, b.exception.Message)
		}
	default:
		// The program chose to exit; an earlier failed call may be unrelated.
		reasons = append(reasons, fmt.Sprintf("exit %d", outcome.ExitCode))
	}
	for _, err := range b.trialErrors {
		reasons = append(reasons, err.Error())
	}
	return strings.Join(reasons, "; ")
}

func (b *codemodeBridge) reportException(raw json.RawMessage) codemodeReply {
	if err := json.Unmarshal(raw, &b.exception); err != nil {
		return codemodeFailure("bad_request", "invalid exception")
	}
	b.exception.Message = codemodeUTF8Prefix(b.exception.Message, codemodeMaxErrorText)
	return codemodeReply{Result: struct{}{}}
}
