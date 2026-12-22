package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	// fresh lists targets saved during the current call.
	fresh []string
	// unchanged holds targets a call rewrote with the content they had.
	unchanged map[string]bool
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

type mutationHookKey struct{}

// beforeMutation lets an open trial save files right before a tool changes
// them. An error means the change must not happen.
func beforeMutation(ctx context.Context, paths ...string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if hook, ok := ctx.Value(mutationHookKey{}).(func([]string) error); ok {
		return hook(paths)
	}
	return nil
}

var errFileTooLarge = errors.New("file is too large")

// readRegularFile reads a file without blocking on a pipe or device and
// without exceeding limit bytes.
func readRegularFile(path string, limit int64) ([]byte, fs.FileInfo, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("%s is not a regular file", path)
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer file.Close()
	content, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, nil, err
	}
	if int64(len(content)) > limit {
		return nil, nil, fmt.Errorf("%s: %w (limit %d MiB)", path, errFileTooLarge, limit>>20)
	}
	return content, info, nil
}

// checkExecution refuses calls codemode must not run. It runs after guards and
// confirmation, on the arguments that will be executed.
func (b *codemodeBridge) checkExecution(tool core.Tool, args json.RawMessage) error {
	if refusal := codemodeActionError(tool.Name(), args); refusal != nil {
		return errors.New(refusal.Message)
	}
	if b.trial != nil && tool.Name() == "lsp" {
		var request lspArgs
		if json.Unmarshal(args, &request) != nil || request.applies() || request.action() == "request" {
			return errors.New("trial: lsp changes cannot be undone; apply them outside the trial")
		}
	}
	return nil
}

// capture saves files a call is about to change, or refuses the change when
// they could not be restored.
func (t *codemodeTrial) capture(paths []string) error {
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
	original := &codemodeOriginal{}
	content, info, err := readRegularFile(path, codemodeMaxTrialBytes-t.size)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if _, err := os.Lstat(path); err == nil {
			return errors.New("it is a dangling symlink")
		}
	case errors.Is(err, errFileTooLarge):
		return fmt.Errorf("a trial keeps at most %d MiB of originals", codemodeMaxTrialBytes>>20)
	case err != nil:
		return err
	default:
		original = &codemodeOriginal{content: content, mode: info.Mode().Perm(), existed: true}
	}
	t.size += int64(len(content))
	t.originals[target] = original
	t.order = append(t.order, target)
	t.fresh = append(t.fresh, target)
	return nil
}

// settle ends one call: files it saved but left unchanged leave the trial, so
// ending the trial never touches them.
func (t *codemodeTrial) settle() {
	for _, target := range t.fresh {
		if original := t.originals[target]; original.matches(target) {
			delete(t.originals, target)
			t.unchanged[target] = true
			t.size -= int64(len(original.content))
			t.order = slices.DeleteFunc(t.order, func(name string) bool { return name == target })
		}
	}
	t.fresh = nil
}

// matches reports whether target still holds the original content.
func (o *codemodeOriginal) matches(target string) bool {
	info, err := os.Lstat(target)
	if err != nil {
		return !o.existed && errors.Is(err, fs.ErrNotExist)
	}
	if !o.existed || !info.Mode().IsRegular() || info.Size() != int64(len(o.content)) {
		return false
	}
	content, _, err := readRegularFile(target, info.Size())
	return err == nil && bytes.Equal(content, o.content)
}

func (b *codemodeBridge) beginTrial() codemodeReply {
	if b.trial != nil {
		return codemodeFailure("bad_request", "a trial is already open")
	}
	b.trials++
	b.trial = &codemodeTrial{
		id: b.trials, originals: make(map[string]*codemodeOriginal), unchanged: make(map[string]bool),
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
	for target := range trial.unchanged {
		if trial.originals[target] == nil {
			restored[target] = true
		}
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
		if original.matches(target) {
			return nil
		}
	}
	if err := os.WriteFile(target, original.content, original.mode); err != nil {
		return err
	}
	// The creation mode is subject to the umask.
	return os.Chmod(target, original.mode)
}
