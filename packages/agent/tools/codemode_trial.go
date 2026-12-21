package tools

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"slices"
	"strings"

	"github.com/bnema/zut/packages/core"
)

// codemodeTrial holds the original content of files changed by nested calls
// while a trial is open, so ending the trial can put them back. Changes made
// by shell commands or by Python itself are not tracked.
type codemodeTrial struct {
	originals map[string]*codemodeOriginal
	order     []string
	missed    []string
	id        int
	// before is what had been changed when the trial began.
	before []codemodeChange
}

type codemodeOriginal struct {
	content []byte
	mode    fs.FileMode
	existed bool
}

func readCodemodeOriginal(path string) (*codemodeOriginal, error) {
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return &codemodeOriginal{}, nil
	}
	if err != nil {
		return nil, err
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return &codemodeOriginal{content: content, mode: info.Mode().Perm(), existed: true}, nil
}

// snapshot captures the files a call is about to change. Unknown targets are
// caught after the call by noteMutations.
func (t *codemodeTrial) snapshot(ctx context.Context, tool core.Tool, cwd string, args json.RawMessage) {
	var paths []string
	switch tool.Name() {
	case "edit", "ast":
		if previewer, ok := tool.(core.ToolPreviewer); ok {
			if preview, err := previewer.Preview(ctx, args); err == nil {
				paths = preview.Context.Mutates
			}
		}
	case "write":
		var write writeArgs
		if json.Unmarshal(args, &write) == nil && write.Path != "" {
			paths = []string{canonicalResourcePath(resolvePath(cwd, write.Path))}
		}
	}
	for _, path := range paths {
		if t.originals[path] != nil {
			continue
		}
		if original, err := readCodemodeOriginal(path); err == nil {
			t.originals[path] = original
			t.order = append(t.order, path)
		}
	}
}

func (t *codemodeTrial) noteMutations(paths []string) {
	for _, path := range paths {
		if t.originals[path] == nil && !slices.Contains(t.missed, path) {
			t.missed = append(t.missed, path)
		}
	}
}

func (b *codemodeBridge) beginTrial() codemodeReply {
	if b.trial != nil {
		return codemodeFailure("bad_request", "a trial is already open")
	}
	b.trials++
	b.trial = &codemodeTrial{id: b.trials, originals: make(map[string]*codemodeOriginal), before: slices.Clone(b.activity.changes)}
	return codemodeReply{Result: struct{}{}}
}

// endTrial restores every captured file. It also runs when the program exits
// with a trial still open, so a crash or timeout cannot leave trial changes.
func (b *codemodeBridge) endTrial() error {
	trial := b.trial
	if trial == nil {
		return nil
	}
	b.trial = nil
	var problems []string
	samePath := func(path string) func(codemodeChange) bool {
		return func(change codemodeChange) bool { return change.path == path }
	}
	for _, path := range trial.order {
		if err := b.restore(path, trial.originals[path]); err != nil {
			problems = append(problems, path+": "+err.Error())
			continue
		}
		if i := slices.IndexFunc(trial.before, samePath(path)); i >= 0 {
			*b.activity.change(path) = trial.before[i]
		} else {
			b.activity.changes = slices.DeleteFunc(b.activity.changes, samePath(path))
		}
	}
	for _, path := range trial.missed {
		problems = append(problems, path+": original content was not captured")
	}
	if len(problems) > 0 {
		return errors.New("trial could not restore: " + strings.Join(problems, "; "))
	}
	for i := range b.activity.steps {
		if step := &b.activity.steps[i]; step.trial == trial.id && step.Added+step.Removed > 0 {
			step.Reverted = true
		}
	}
	return nil
}

func (b *codemodeBridge) restore(path string, original *codemodeOriginal) error {
	if err := b.sandbox.CheckWritePath(path); err != nil {
		return err
	}
	if !original.existed {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	return os.WriteFile(path, original.content, original.mode)
}
