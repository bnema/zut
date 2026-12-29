package tools

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
)

// rendezvousTool only answers once two of its calls run at the same time.
type rendezvousTool struct{ meet chan struct{} }

func (*rendezvousTool) Name() string            { return "rendezvous" }
func (*rendezvousTool) Description() string     { return "rendezvous" }
func (*rendezvousTool) Schema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (*rendezvousTool) ParallelSafe() bool      { return true }
func (r *rendezvousTool) Execute(ctx context.Context, raw json.RawMessage, _ func(string)) (core.ToolResult, error) {
	select {
	case r.meet <- struct{}{}:
	case <-r.meet:
	case <-ctx.Done():
		return core.ToolResult{}, errors.New("calls did not overlap")
	}
	return core.ToolResult{Content: []provider.Content{provider.TextBlock{Text: string(raw)}}}, nil
}

func TestCodemodeParallelRunsReadOnlyCallsTogether(t *testing.T) {
	tool := &CodemodeTool{CWD: t.TempDir(), Env: os.Environ(), Interpreter: codemodePython(t)}
	result := runCodemodeAgent(t, tool, `
a, b = zut.parallel([("rendezvous", {"n": 1}), ("rendezvous", {"n": 2})])
zut.result([a.text, b.text])`, 10, nil, &rendezvousTool{meet: make(chan struct{})})

	text := codemodeOutput(t, result)
	if result.IsError || !strings.Contains(text, `result: ["{\"n\": 1}","{\"n\": 2}"]`) || !strings.Contains(text, "nested calls: 2 (errors: 0, denied: 0)") {
		t.Fatalf("result = %s", text)
	}
}

func TestCodemodeParallelRefusesOtherToolsBeforeRunningAny(t *testing.T) {
	tool := &CodemodeTool{CWD: t.TempDir(), Env: os.Environ(), Interpreter: codemodePython(t)}
	result := runCodemodeAgent(t, tool, `
zut.parallel([("glob", {"pattern": "*"}), ("write", {"path": "x", "content": "y"})])`, 10, nil, &WriteTool{CWD: tool.CWD})

	text := codemodeOutput(t, result)
	if !result.IsError || !strings.Contains(text, `cannot run in parallel`) || !strings.Contains(text, "nested calls: 0 ") {
		t.Fatalf("result = %s", text)
	}
}
