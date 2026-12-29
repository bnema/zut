package tools

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
)

//go:embed codemode_prelude.py
var codemodePrelude string

// CodemodeTool runs Python with access to guarded nested tool invocations.
type CodemodeTool struct {
	CWD string
	// Env is the explicit session environment; nil is invalid.
	Env         []string
	Sandbox     *Sandbox
	Interpreter string
	// MCPServers returns a concurrency-safe snapshot of available server tool counts.
	MCPServers func() map[string]int
	// SnippetHome resolves global state using the application home helper.
	SnippetHome func() string
}

func (*CodemodeTool) Name() string { return "codemode" }
func (t *CodemodeTool) Description() string {
	description := "Run Python with python's host access; prints go to output. When available, use zut.edit, zut.tools.write, and zut.sh instead of changing files or running commands with plain Python. zut.edit({path: [(old, new), (old, new, 'all')]}) checks every file before writing any; zut.sh(command, timeout=120, tail=None) returns .code/.output and is falsy on a nonzero exit (a denial raises); zut.cd(path) sets the directory for Python, zut.sh, zut.edit, and file and search tools; with zut.trial(): restores files changed by zut edits inside the block (files changed only by shell or Python stay changed). Files changed by zut edits are summarized in the result, even after a crash; shell commands are recorded, not the files they change. zut.call(name, check=True, **args), zut.tools.<name>(check=True, **args), or zut.tools[name](**args) returns ToolResult (.text, .data, .is_error, .id). zut.parallel([(name, {args}), ...], check=True) runs read-only calls (read, grep, glob, web_*) at the same time and returns their ToolResults in order; use it for independent lookups. Names resolve case-insensitively with underscores/dashes equivalent; dir(zut.tools) lists allowed names. zut.mcp.<server>.<method>(check=True, **args) exposes MCP tools with Python-safe identifiers; dir() lists servers/methods. Sanitization collisions, reserved dunders, and unparseable names are omitted; use zut.call with the canonical name. check is reserved, not a tool argument. zut.search(query, limit=10) returns a list with .total/.truncated; zut.describe(name) returns schema and a typed signature; zut.help(name or MCP callable) prints signature + description; zut.result(value). Saved snippets belong to the project: zut.save_snippet(name, code=None, description=..., scope='project' or 'global'), zut.snippets(), zut.snippet(name), zut.delete_snippet(name), zut.run_snippet(name, **inputs) exposes inputs as variables and returns its result variable. subagent allows only action status, sessions only list and tree. Bash .data['exit_code'] gives status (also output, timed_out). Exceptions: zut.ToolDenied, zut.ToolError for is_error unless check=False, zut.CodemodeError with .kind. Each nested call follows normal confirmations."
	if t.MCPServers != nil {
		description += codemodeConnectorHints(t.MCPServers())
	}
	return description
}

func codemodeConnectorHints(counts map[string]int) string {
	names := make([]string, 0, len(counts))
	for name, count := range counts {
		if count > 0 {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	if len(names) == 0 {
		return ""
	}
	const max = 600
	hint := " MCP servers: "
	for i, name := range names {
		entry := fmt.Sprintf("%s (%d)", strings.Join(strings.Fields(name), " "), counts[name])
		if i > 0 {
			entry = ", " + entry
		}
		remaining := len(names) - i
		suffix := fmt.Sprintf(", +%d more", remaining)
		if len(hint)+len(entry)+len(suffix) > max {
			if i == 0 {
				suffix = fmt.Sprintf("+%d more", remaining)
			}
			return hint + suffix
		}
		hint += entry
	}
	return hint
}

var codemodeSchema = fmt.Sprintf(`{"type":"object","properties":{"title":{"type":"string","description":"What this program does, in a few words in the user's language. Shown to the user."},"code":{"type":"string","description":"Inline Python 3 source (no interactive input; stdin observes EOF)."},"timeout":{"type":"integer","minimum":1,"maximum":%d,"description":"Maximum runtime in seconds, including interpreter discovery."}},"required":["title","code","timeout"]}`, maxPythonTimeoutSeconds)

func (*CodemodeTool) Schema() json.RawMessage { return json.RawMessage(codemodeSchema) }

func (t *CodemodeTool) Execute(ctx context.Context, raw json.RawMessage, progress func(string)) (core.ToolResult, error) {
	if err := requireSessionCWD("codemode", t.CWD); err != nil {
		return core.ToolResult{}, err
	}
	if t.Env == nil {
		return core.ToolResult{}, fmt.Errorf("tool codemode: session env not set")
	}
	var a pythonArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return protocolToolError(fmt.Sprintf("invalid args: %v", err))
	}
	if strings.TrimSpace(a.Code) == "" {
		return protocolToolError("code is required")
	}
	if a.Timeout == nil {
		return protocolToolError("timeout is required")
	}
	timeout, err := pythonTimeoutDuration(*a.Timeout)
	if err != nil {
		return protocolToolError(err.Error())
	}
	if err := CodemodeAdmission(t.Sandbox); err != nil {
		return core.ToolResult{}, err
	}
	inv, ok := core.NestedInvokerFrom(ctx)
	if !ok {
		return toolErr("codemode: nested tool calls are unavailable in this context"), nil
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	interp, err := resolvePythonInterpreter(runCtx, pythonResolveDeps{CWD: t.CWD, Env: t.Env, Configured: t.Interpreter})
	if err != nil {
		return toolErr(err.Error()), nil
	}
	reqR, reqW, err := os.Pipe()
	if err != nil {
		return core.ToolResult{}, err
	}
	defer reqR.Close()
	defer reqW.Close()
	respR, respW, err := os.Pipe()
	if err != nil {
		return core.ToolResult{}, err
	}
	defer respR.Close()
	defer respW.Close()
	bridge := newCodemodeBridge(inv, a.Code)
	bridge.cwd, bridge.sandbox = t.CWD, t.Sandbox
	if t.SnippetHome != nil {
		bridge.snippets = &codemodeSnippetStore{home: t.SnippetHome, sandbox: t.Sandbox, project: codemodeProjectID(withToolEnv(runCtx, t.Env), t.CWD)}
	}
	bridgeDone := make(chan error, 1)
	go func() { bridgeDone <- bridge.serve(runCtx, reqR, respW) }()
	outcome, runErr := runPythonProcess(runCtx, ctx, pythonRunSpec{
		Exe: interp.Path, Code: codemodePrelude, CWD: t.CWD, Env: t.Env, Progress: progress,
		ChildFiles: []*os.File{reqW, respR},
		Started:    func() { _ = reqW.Close(); _ = respR.Close() },
	})
	cancel() // Python exit must cancel any in-flight nested invocation before joining.
	// The child has exited (or failed to start). Close all parent ends before
	// joining: descendants may still hold bridge descriptors, outside WaitDelay.
	_ = reqW.Close()
	_ = respR.Close()
	_ = reqR.Close()
	_ = respW.Close()
	bridgeErr := <-bridgeDone
	_ = bridge.endTrial() // Failures are kept in trialErrors.
	if runErr != nil {
		return core.ToolResult{}, runErr
	}
	if bridgeErr != nil && !errors.Is(bridgeErr, os.ErrClosed) && !errors.Is(bridgeErr, context.Canceled) && !errors.Is(bridgeErr, context.DeadlineExceeded) {
		outcome.CleanupErr = bridgeErr
	}
	trimmed, truncLines := truncatePythonLines(outcome.Captured)
	outcome.LinesTrunc = truncLines
	text := formatPythonResult(interp, outcome, trimmed, int64(timeout/time.Second))
	fullPath := ""
	if outcome.BytesTrunc || outcome.LinesTrunc {
		fullPath = writePythonFullOutput(outcome.Captured)
		if fullPath != "" {
			text += fmt.Sprintf(" (full output: %s)", fullPath)
		}
	}
	if value := bridge.Result(); len(value) > 0 {
		text += "\nresult: " + string(value)
	}
	// The program never saw these replies; say what ended and what was left behind.
	for _, line := range bridge.unseen {
		text += "\n" + line
	}
	for _, err := range bridge.trialErrors {
		text += "\n" + err.Error()
	}
	text += bridge.activity.summary(t.CWD)
	activity := bridge.activity.result(a.Code, bridge.failureReason(outcome, int64(timeout/time.Second)))
	if activity.Untracked {
		text += codemodeUntrackedNote
	}
	calls, errs, refusals := bridge.Counts()
	text += fmt.Sprintf("\nnested calls: %d (errors: %d, denied: %d)", calls, errs, refusals)
	details := map[string]any{"exit_code": outcome.ExitCode, "interpreter": interp.Path, "python_version": interp.Version.String(), "bytes_truncated": outcome.BytesTrunc, "lines_truncated": outcome.LinesTrunc, "full_output_path": fullPath}
	if outcome.CleanupErr != nil {
		details["cleanup_error"] = outcome.CleanupErr.Error()
	}
	return core.ToolResult{Content: []provider.Content{provider.TextBlock{Text: text}}, IsError: outcome.ExitCode != 0 || outcome.TimedOut || outcome.Cancelled || len(bridge.trialErrors) > 0, Details: details, Context: bridge.Context(), Activity: activity}, nil
}

// CodemodeAdmission checks whether a sandbox permits arbitrary Python execution.
// It is shared by execution and dynamic MCP deferral.
func CodemodeAdmission(s *Sandbox) error {
	if s != nil && s.Permissions != nil {
		return denied("permission denied: this agent cannot run codemode")
	}
	if s.Locked() {
		return denied("jailed: arbitrary Python cannot be confined by the current jail (use /unjail to disable)")
	}
	return nil
}
