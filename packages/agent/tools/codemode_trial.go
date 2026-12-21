package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"

	"github.com/bnema/zut/packages/core"
)

const codemodeMaxTrialBytes = 64 * 1024 * 1024

// codemodeTrial holds the original content of files changed by nested calls
// while a trial is open, so ending the trial can put them back. Changes made
// by shell commands or by Python itself are not tracked. A trial belongs to
// the whole program: calls from other threads are part of it.
type codemodeTrial struct {
	id        int
	originals map[string]*codemodeOriginal
	// order lists resolved targets in capture order.
	order []string
	size  int64
	// The state to return to when everything is restored.
	before         []codemodeChange
	added, removed int
}

type codemodeOriginal struct {
	content []byte
	mode    fs.FileMode
	existed bool
}

// codemodeResolve follows symlinks so aliases of one file share a name.
func codemodeResolve(cwd, path string) string {
	path = resolvePath(cwd, path)
	if resolved, err := canonicalOrParent(path); err == nil {
		return resolved
	}
	return path
}

// checkExecution refuses calls codemode must not run and captures originals
// for an open trial. It runs after guards and confirmation, on the arguments
// that will be executed.
func (b *codemodeBridge) checkExecution(ctx context.Context) func(core.Tool, json.RawMessage) error {
	return func(tool core.Tool, args json.RawMessage) error {
		if refusal := codemodeActionError(tool.Name(), args); refusal != nil {
			return errors.New(refusal.Message)
		}
		if b.trial == nil {
			return nil
		}
		return b.trial.capture(ctx, tool, b.cwd, args)
	}
}

// capture stores the files a call is about to change, or refuses the call when
// they could not be restored.
func (t *codemodeTrial) capture(ctx context.Context, tool core.Tool, cwd string, args json.RawMessage) error {
	var paths []string
	switch tool.Name() {
	case "edit", "ast":
		previewer, ok := tool.(core.ToolPreviewer)
		if !ok {
			return fmt.Errorf("trial: %s changes cannot be undone", tool.Name())
		}
		preview, err := previewer.Preview(ctx, args)
		if err != nil {
			return err
		}
		paths = preview.Context.Mutates
	case "write":
		var write writeArgs
		if err := json.Unmarshal(args, &write); err != nil {
			return fmt.Errorf("invalid args: %w", err)
		}
		if write.Path != "" {
			paths = []string{resolvePath(cwd, write.Path)}
		}
	case "lsp":
		var request lspArgs
		if json.Unmarshal(args, &request) != nil || request.Apply != nil && *request.Apply {
			return errors.New("trial: lsp changes cannot be undone; apply them outside the trial")
		}
	}
	for _, path := range paths {
		if err := t.captureFile(path); err != nil {
			return fmt.Errorf("trial: cannot save %s before changing it: %w", path, err)
		}
	}
	return nil
}

func (t *codemodeTrial) captureFile(path string) error {
	target := codemodeResolve("", path)
	if t.originals[target] != nil {
		return nil
	}
	info, err := os.Stat(path)
	original := &codemodeOriginal{}
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if _, err := os.Lstat(path); err == nil {
			return errors.New("it is a dangling symlink")
		}
	case err != nil:
		return err
	case !info.Mode().IsRegular():
		return errors.New("it is not a regular file")
	case t.size+info.Size() > codemodeMaxTrialBytes:
		return fmt.Errorf("a trial keeps at most %d MiB", codemodeMaxTrialBytes>>20)
	default:
		content, err := os.ReadFile(target)
		if err != nil {
			return err
		}
		t.size += int64(len(content))
		original = &codemodeOriginal{content: content, mode: info.Mode().Perm(), existed: true}
	}
	t.originals[target] = original
	t.order = append(t.order, target)
	return nil
}

func (b *codemodeBridge) beginTrial() codemodeReply {
	if b.trial != nil {
		return codemodeFailure("bad_request", "a trial is already open")
	}
	b.trials++
	b.trial = &codemodeTrial{
		id: b.trials, originals: make(map[string]*codemodeOriginal),
		before: slices.Clone(b.activity.changes), added: b.activity.added, removed: b.activity.removed,
	}
	return codemodeReply{Result: struct{}{}}
}

// endTrial restores every captured file. It also runs when the program exits
// with a trial still open, so a crash or timeout cannot leave trial changes.
// Failures are kept so the final result reports them even if Python catches
// the error.
func (b *codemodeBridge) endTrial() error {
	trial := b.trial
	if trial == nil {
		return nil
	}
	b.trial = nil
	var problems []string
	restored := make(map[string]bool, len(trial.order))
	// Newest first: hard links to one file then end with its oldest content.
	for _, target := range slices.Backward(trial.order) {
		if err := b.restore(target, trial.originals[target]); err != nil {
			problems = append(problems, target+": "+err.Error())
			continue
		}
		restored[target] = true
	}
	before := make(map[string]codemodeChange, len(trial.before))
	for _, change := range trial.before {
		before[change.target] = change
	}
	var remaining []codemodeChange
	for _, change := range b.activity.changes {
		earlier, changedBefore := before[change.target]
		switch {
		case !restored[change.target]:
			remaining = append(remaining, change)
			if trial.originals[change.target] == nil && (!changedBefore || change != earlier) {
				problems = append(problems, change.path+": original content was not saved")
			}
		case changedBefore:
			remaining = append(remaining, earlier)
		}
	}
	b.activity.changes = remaining
	for i := range b.activity.steps {
		step := &b.activity.steps[i]
		if step.trial == trial.id && len(step.targets) > 0 && !slices.ContainsFunc(step.targets, func(target string) bool { return !restored[target] }) {
			step.Reverted = true
			b.activity.added -= step.Added
			b.activity.removed -= step.Removed
		}
	}
	if len(problems) == 0 {
		// Also covers steps that were dropped from the record.
		b.activity.added, b.activity.removed = trial.added, trial.removed
		return nil
	}
	err := errors.New("trial could not restore: " + strings.Join(problems, "; "))
	b.trialErrors = append(b.trialErrors, err)
	return err
}

func (b *codemodeBridge) restore(target string, original *codemodeOriginal) error {
	if err := b.sandbox.CheckWritePath(target); err != nil {
		return err
	}
	if codemodeResolve("", target) != target {
		return errors.New("a symlink now redirects it")
	}
	info, err := os.Lstat(target)
	missing := errors.Is(err, fs.ErrNotExist)
	if err != nil && !missing {
		return err
	}
	if !original.existed {
		if missing {
			return nil
		}
		return os.Remove(target)
	}
	if !missing {
		if !info.Mode().IsRegular() {
			return errors.New("it is no longer a regular file")
		}
		if info.Mode().Perm() != original.mode {
			if err := os.Chmod(target, original.mode); err != nil {
				return err
			}
		}
		if current, err := os.ReadFile(target); err == nil && string(current) == string(original.content) {
			return nil
		}
	}
	if err := os.WriteFile(target, original.content, original.mode); err != nil {
		return err
	}
	// The creation mode is subject to the umask.
	return os.Chmod(target, original.mode)
}
