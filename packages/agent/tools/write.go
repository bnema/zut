package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/bnema/zut/packages/agent/lsp"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
)

// WriteTool writes content to a file, creating parent directories.
type WriteTool struct {
	CWD            string
	Sandbox        *Sandbox
	LSP            *lsp.Manager
	LSPDiagnostics bool
}

type writeArgs struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

const writeSchema = `{"type":"object","properties":{"path":{"type":"string"},"content":{"type":"string"}},"required":["path","content"]}`

func (t *WriteTool) Name() string { return "write" }
func (t *WriteTool) Description() string {
	return "Write a file. Creates parent dirs. Overwrites."
}
func (t *WriteTool) Schema() json.RawMessage { return json.RawMessage(writeSchema) }

const maxCountedWriteBytes = 4 * 1024 * 1024

func (t *WriteTool) Execute(ctx context.Context, raw json.RawMessage, progress func(string)) (core.ToolResult, error) {
	if err := requireSessionCWD("write", t.CWD); err != nil {
		return core.ToolResult{}, err
	}
	var a writeArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return core.ToolResult{}, fmt.Errorf("invalid args: %w", err)
	}
	if a.Path == "" {
		return core.ToolResult{}, fmt.Errorf("path is required")
	}
	path := resolvePath(t.CWD, a.Path)
	if err := t.Sandbox.CheckWritePath(path); err != nil {
		return core.ToolResult{}, err
	}

	// Line counts are optional: skip them when the old content may not be read.
	previous, _, readErr := []byte(nil), fs.FileInfo(nil), t.Sandbox.CheckReadPath(path)
	if readErr == nil {
		previous, _, readErr = readRegularFile(path, maxCountedWriteBytes)
	}
	if err := beforeMutation(ctx, path); err != nil {
		return core.ToolResult{}, err
	}
	// Opening a pipe can block with no way to cancel.
	if info, err := os.Stat(path); err == nil && info.Mode()&fs.ModeNamedPipe != 0 {
		return core.ToolResult{}, fmt.Errorf("%s is a named pipe", t.Sandbox.DisplayPath(path, a.Path))
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return core.ToolResult{}, err
	}
	if err := os.WriteFile(path, []byte(a.Content), 0o644); err != nil {
		return core.ToolResult{}, err
	}

	// Return the file content as the result body, just like `read`
	// does. The TUI renders it with a syntax-highlighted gutter so
	// the on-screen view after a `write` matches the pre-write
	// streaming preview seamlessly. The model also sees the written
	// content in its tool_result, which is useful on follow-up turns
	// where it wants to reference what it just wrote without a
	// second `read` call.
	totalLines := strings.Count(a.Content, "\n")
	if len(a.Content) > 0 && !strings.HasSuffix(a.Content, "\n") {
		totalLines++ // count the last unterminated line
	}
	result := core.ToolResult{
		Content: []provider.Content{provider.TextBlock{Text: a.Content}},
		Context: provider.ToolContext{Mutates: []string{canonicalResourcePath(path)}},
		Details: map[string]any{
			"path":        path,
			"bytes":       len(a.Content),
			"total_lines": totalLines,
			"start_line":  1,
		},
	}
	if readErr == nil || errors.Is(readErr, fs.ErrNotExist) {
		details := result.Details.(map[string]any)
		details["added"], details["removed"] = countLineChanges(string(previous), a.Content)
	}
	if t.LSPDiagnostics {
		attachWriteDiagnostics(ctx, t.CWD, path, t.LSP, &result)
	}
	return result, nil
}
