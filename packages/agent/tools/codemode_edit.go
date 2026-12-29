package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/bnema/zut/packages/core"
)

const codemodeMaxCalls = 200

type cleanupNoticeKey struct{}

// reportCleanup records what a tool could not clean up. It reaches the model
// even when the codemode program was stopped before reading the call's result,
// so it must never hold command or server output.
func reportCleanup(ctx context.Context, notice string) {
	if hook, ok := ctx.Value(cleanupNoticeKey{}).(func(string)); ok {
		hook(notice)
	}
}

// lateStatus describes a call that ended after the program was stopped. The
// program never saw its result, so none of its text may be repeated.
func lateStatus(ended error, data any) string {
	status := "cancelled"
	if errors.Is(ended, context.DeadlineExceeded) {
		status = "timed out"
	}
	if values, ok := data.(map[string]any); ok {
		if code, ok := values["exit_code"].(int); ok && code >= 0 {
			status += fmt.Sprintf(", exit code %d", code)
		}
	}
	return status
}

// invoke runs one nested call through the guarded invoker and accounts for it.
func (b *codemodeBridge) invoke(ctx context.Context, name string, args json.RawMessage) codemodeReply {
	if b.calls >= codemodeMaxCalls {
		return codemodeFailure("limit", fmt.Sprintf("codemode permits at most %d tool calls", codemodeMaxCalls))
	}
	if err := ctx.Err(); err != nil {
		return codemodeFailure("closed", err.Error())
	}
	b.calls++
	var notices []string
	callCtx := context.WithValue(ctx, cleanupNoticeKey{}, func(notice string) { notices = append(notices, notice) })
	trial := 0
	callCtx = core.WithNestedCheck(callCtx, b.checkExecution)
	if b.trial != nil {
		trial = b.trial.id
		callCtx = context.WithValue(callCtx, mutationHookKey{}, b.trial.capture)
	}
	out := b.inv.Invoke(callCtx, name, args)
	b.activity.record(out, trial)
	if b.trial != nil {
		b.trial.settle()
	}
	if ended := ctx.Err(); ended != nil {
		if out.Result.IsError {
			b.unseen = append(b.unseen, "nested call ended after the program stopped: "+name+": "+lateStatus(ended, out.Result.Data))
		}
		b.unseen = append(b.unseen, notices...)
	}
	return b.outcomeReply(out)
}

// outcomeReply accounts for one finished call and describes it to the program.
func (b *codemodeBridge) outcomeReply(out core.NestedOutcome) codemodeReply {
	text := codemodeText(out.Result.Content)
	if out.Denied {
		b.denied++
		return codemodeFailure("denied", text)
	}
	if out.Result.IsError {
		b.errors++
	}
	b.mergeContext(out.Result.Context)
	data, err := json.Marshal(out.Result.Data)
	if err != nil {
		data = []byte("null")
	}
	return codemodeReply{Result: map[string]any{"id": out.ID, "is_error": out.Result.IsError, "text": text, "data": json.RawMessage(data)}}
}

// editFiles checks every file's edits before the first write, then applies
// them as ordinary guarded edit calls. Writes are not transactional: a refusal
// or a failure part-way reports which files were already changed.
func (b *codemodeBridge) editFiles(ctx context.Context, files []editArgs) codemodeReply {
	if len(files) == 0 {
		return codemodeFailure("bad_request", "at least one file is required")
	}
	tool, err := b.inv.Tools().Get("edit")
	if err != nil {
		return codemodeFailure("unknown_tool", "the edit tool is unavailable")
	}
	previewer, ok := tool.(core.ToolPreviewer)
	if !ok {
		return codemodeFailure("not_allowed", "the edit tool cannot check edits before writing")
	}
	if b.calls+len(files) > codemodeMaxCalls {
		return codemodeFailure("limit", fmt.Sprintf("codemode permits at most %d tool calls", codemodeMaxCalls))
	}
	requests := make([]json.RawMessage, len(files))
	seen := make(map[string]bool, len(files))
	var infos []os.FileInfo
	var problems []string
	for i, file := range files {
		if err := ctx.Err(); err != nil {
			return codemodeFailure("closed", err.Error())
		}
		target := codemodeResolve(b.cwd, file.Path)
		duplicate := seen[target]
		if info, err := os.Stat(target); err == nil {
			// Hard links name one file twice.
			duplicate = duplicate || slices.ContainsFunc(infos, func(other os.FileInfo) bool { return os.SameFile(info, other) })
			infos = append(infos, info)
		}
		if duplicate {
			problems = append(problems, fmt.Sprintf("%s: listed twice; merge its edits", file.Path))
			continue
		}
		seen[target] = true
		raw, err := json.Marshal(file)
		if err != nil {
			return codemodeFailure("bad_request", err.Error())
		}
		requests[i] = raw
		if _, err := previewer.Preview(ctx, raw); err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", file.Path, err))
		}
	}
	if len(problems) > 0 {
		return codemodeFailure("edit_invalid", "no file was changed\n"+strings.Join(problems, "\n"))
	}
	results := make([]any, 0, len(files))
	var changed []string
	for i, file := range files {
		reply := b.invoke(ctx, "edit", requests[i])
		if reply.Error == nil {
			result := reply.Result.(map[string]any)
			if result["is_error"] != true {
				results = append(results, result)
				changed = append(changed, file.Path)
				continue
			}
			reply = codemodeFailure("edit_failed", result["text"].(string))
		}
		already := "no file was changed"
		if len(changed) > 0 {
			already = "already changed: " + strings.Join(changed, ", ")
		}
		reply.Error.Message = fmt.Sprintf("%s: %s (%s)", file.Path, reply.Error.Message, already)
		return reply
	}
	return codemodeReply{Result: results}
}
