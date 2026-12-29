package tools

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
)

const codemodeMaxLine = 8 * 1024 * 1024

type codemodeBridge struct {
	snippets              *codemodeSnippetStore
	inv                   core.NestedInvoker
	code                  string
	calls, errors, denied int
	result                json.RawMessage
	ctxMerge              provider.ToolContext
	cwd                   string
	sandbox               *Sandbox
	activity              codemodeActivity
	trial                 *codemodeTrial
	trials                int
	trialErrors           []error
	exception             codemodeException
	// unseen reports calls that ended after the program was stopped.
	unseen []string
}

func newCodemodeBridge(inv core.NestedInvoker, code string) *codemodeBridge {
	return &codemodeBridge{inv: inv, code: code}
}

// Accessors are used after serve returns; a bridge serves only one stream.
func (b *codemodeBridge) Counts() (calls, errors, denied int) { return b.calls, b.errors, b.denied }
func (b *codemodeBridge) Result() json.RawMessage             { return bytes.Clone(b.result) }
func (b *codemodeBridge) Context() provider.ToolContext {
	return provider.ToolContext{Reads: slices.Clone(b.ctxMerge.Reads), Discovers: slices.Clone(b.ctxMerge.Discovers), Mutates: b.activity.mutates()}
}

type codemodeReply struct {
	Result any            `json:"result,omitempty"`
	Error  *codemodeError `json:"error,omitempty"`
}
type codemodeError struct {
	Kind    string `json:"kind"`
	Message string `json:"message"`
}

func codemodeFailure(kind, message string) codemodeReply {
	return codemodeReply{Error: &codemodeError{Kind: kind, Message: message}}
}

// serve processes requests serially and closes both transports on every exit.
func (b *codemodeBridge) serve(ctx context.Context, r io.ReadCloser, w io.WriteCloser) error {
	closed := make(chan struct{})
	stop := context.AfterFunc(ctx, func() { defer close(closed); _ = r.Close(); _ = w.Close() })
	defer func() {
		if !stop() {
			<-closed
		} else {
			_ = r.Close()
			_ = w.Close()
		}
	}()
	reader := bufio.NewReader(r)
	encoder := json.NewEncoder(w)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		var line []byte
		var readErr error
		tooLong := false
		for {
			fragment, err := reader.ReadSlice('\n')
			size := len(fragment)
			if size > 0 && fragment[size-1] == '\n' {
				size--
			}
			if len(line)+size > codemodeMaxLine {
				tooLong = true
				break
			}
			line = append(line, fragment[:size]...)
			if err != bufio.ErrBufferFull {
				readErr = err
				break
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if tooLong {
			// Release a sender still writing the rest of the oversized line.
			_ = r.Close()
			err := encoder.Encode(codemodeFailure("bad_request", "request line exceeds 8 MiB"))
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return readErr
		}
		if len(line) == 0 && errors.Is(readErr, io.EOF) {
			return nil
		}
		reply := b.handle(ctx, line)
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := encoder.Encode(reply); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		if errors.Is(readErr, io.EOF) {
			return nil
		}
	}
}

func codemodeAllowed(name string) bool {
	switch name {
	case "codemode", "ask_user_question", "plan", RulesToolName, "update_goal", "schedule", AdvisorToolName:
		return false
	}
	return true
}

// codemodeReadOnlyActions lists the only actions of a multi-action tool that
// codemode may run; the others start work or message someone.
var codemodeReadOnlyActions = map[string][]string{
	SubagentToolName: {SubagentActionStatus},
	SessionsToolName: {"list", "tree"},
}

func codemodeActionError(name string, args json.RawMessage) *codemodeError {
	allowed, restricted := codemodeReadOnlyActions[name]
	if !restricted {
		return nil
	}
	refusal := &codemodeError{Kind: "not_allowed", Message: fmt.Sprintf("tool %q only allows action %s in codemode", name, strings.Join(allowed, " or "))}
	var fields map[string]json.RawMessage
	if json.Unmarshal(args, &fields) != nil {
		return refusal
	}
	for key := range fields {
		// A tool may match argument names case-insensitively.
		if key != "action" && strings.EqualFold(key, "action") {
			return refusal
		}
	}
	var action string
	if json.Unmarshal(fields["action"], &action) != nil || !slices.Contains(allowed, action) {
		return refusal
	}
	return nil
}

// codemodeNormalize accepts Python-friendly aliases without changing registry names.
func codemodeNormalize(s string) string {
	return strings.ReplaceAll(strings.ToLower(s), "_", "-")
}

func (b *codemodeBridge) resolveName(requested string) (string, *codemodeError) {
	tools := b.inv.Tools()
	if _, err := tools.Get(requested); err == nil {
		return requested, nil
	}
	normalized := codemodeNormalize(requested)
	var matches, suggestions []string
	for name := range tools {
		n := codemodeNormalize(name)
		if n == normalized {
			matches = append(matches, name)
		}
		if codemodeAllowed(name) && (strings.Contains(n, normalized) || strings.Contains(normalized, n)) {
			suggestions = append(suggestions, name)
		}
	}
	sort.Strings(matches)
	if len(matches) == 1 {
		return matches[0], nil
	}
	message := fmt.Sprintf("unknown tool %q", requested)
	if len(matches) > 1 {
		message += "; ambiguous normalized name; candidates: " + strings.Join(matches, ", ")
	} else if len(suggestions) > 0 {
		sort.Strings(suggestions)
		if len(suggestions) > 3 {
			suggestions = suggestions[:3]
		}
		message += "; did you mean: " + strings.Join(suggestions, ", ") + "?"
	}
	return "", &codemodeError{Kind: "unknown_tool", Message: message}
}

// codemodeSearchScore uses tiers so description matches never outrank name matches.
// All tokens must match; the weakest token determines the tier.
func codemodeSearchScore(name, description, query string, tokens []string) int {
	if len(tokens) == 0 {
		return 0
	}
	name = codemodeNormalize(name)
	description = codemodeNormalize(description)
	score := 3
	for _, token := range tokens {
		if strings.Contains(name, token) {
			continue
		}
		if !strings.Contains(description, token) {
			return -1
		}
		score = 1
	}
	if score == 1 {
		return score
	}
	if name == query {
		return 4
	}
	if strings.HasPrefix(name, query) {
		return 3
	}
	return 2
}

func (b *codemodeBridge) handle(ctx context.Context, line []byte) codemodeReply {
	var req struct {
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	if err := json.Unmarshal(line, &req); err != nil {
		return codemodeFailure("bad_request", "invalid request JSON")
	}
	var p struct {
		Name        string            `json:"name"`
		Code        *string           `json:"code"`
		Description string            `json:"description"`
		Scope       string            `json:"scope"`
		Path        string            `json:"path"`
		Args        json.RawMessage   `json:"args"`
		Query       string            `json:"query"`
		Limit       int               `json:"limit"`
		Value       json.RawMessage   `json:"value"`
		Files       []editArgs        `json:"files"`
		Calls       []core.NestedCall `json:"calls"`
	}
	if len(req.Params) != 0 {
		if bytes.Equal(bytes.TrimSpace(req.Params), []byte("null")) || json.Unmarshal(req.Params, &p) != nil {
			return codemodeFailure("bad_request", "params must be an object")
		}
	}
	switch req.Method {
	case "init":
		return codemodeReply{Result: map[string]any{"code": b.code}}
	case "call", "describe":
		if p.Name == "" {
			return codemodeFailure("bad_request", "name is required")
		}
		if !codemodeAllowed(p.Name) {
			return codemodeFailure("not_allowed", fmt.Sprintf("tool %q is not allowed in codemode", p.Name))
		}
		name, resolveErr := b.resolveName(p.Name)
		if resolveErr != nil {
			return codemodeReply{Error: resolveErr}
		}
		if !codemodeAllowed(name) {
			return codemodeFailure("not_allowed", fmt.Sprintf("tool %q is not allowed in codemode", name))
		}
		tool, _ := b.inv.Tools().Get(name)
		if req.Method == "describe" {
			return codemodeReply{Result: map[string]any{"name": tool.Name(), "description": tool.Description(), "schema": tool.Schema(), "signature": codemodeSignature(tool.Name(), tool.Schema())}}
		}
		if refusal := codemodeActionError(name, p.Args); refusal != nil {
			return codemodeReply{Error: refusal}
		}
		return b.invoke(ctx, name, p.Args)
	case "parallel":
		return b.invokeParallel(ctx, p.Calls)
	case "cd":
		b.activity.dir = p.Path
		return codemodeReply{Result: struct{}{}}
	case "exception":
		return b.reportException(req.Params)
	case "trial_begin":
		return b.beginTrial()
	case "trial_end":
		if b.trial == nil {
			return codemodeFailure("bad_request", "no trial is open")
		}
		if err := b.endTrial(); err != nil {
			return codemodeFailure("trial_error", err.Error())
		}
		return codemodeReply{Result: struct{}{}}
	case "edit_files":
		return b.editFiles(ctx, p.Files)
	case "save_snippet", "snippets", "snippet", "delete_snippet":
		if b.snippets == nil {
			return codemodeFailure("not_allowed", "snippet storage unavailable")
		}
		if err := CodemodeAdmission(b.snippets.sandbox); err != nil {
			return codemodeFailure("not_allowed", err.Error())
		}
		var result any = struct{}{}
		var err error
		switch req.Method {
		case "save_snippet":
			code := b.code
			if p.Code != nil {
				code = *p.Code
			}
			err = b.snippets.save(p.Scope, p.Name, code, p.Description)
		case "snippets":
			var entries []codemodeSnippetInfo
			var warnings []string
			entries, warnings, err = b.snippets.list()
			result = map[string]any{"results": entries, "warnings": warnings}
		case "snippet":
			result, err = b.snippets.read(p.Name)
		case "delete_snippet":
			err = b.snippets.delete(p.Name)
		}
		if err != nil {
			return codemodeFailure("snippet_error", err.Error())
		}
		return codemodeReply{Result: result}
	case "namespaces":
		return codemodeReply{Result: codemodeNamespaces(b.inv.Tools())}
	case "list":
		names := []string{}
		for name := range b.inv.Tools() {
			if codemodeAllowed(name) {
				names = append(names, name)
			}
		}
		sort.Strings(names)
		return codemodeReply{Result: names}
	case "search":
		limit := p.Limit
		if limit <= 0 {
			limit = 10
		}
		if limit > 50 {
			limit = 50
		}
		type entry struct {
			Name    string `json:"name"`
			Summary string `json:"summary"`
			Score   int    `json:"score"`
			Kind    string `json:"kind"`
		}
		results := []entry{}
		warnings := []string{}
		tokens := strings.Fields(codemodeNormalize(p.Query))
		query := strings.Join(tokens, " ")
		for name, tool := range b.inv.Tools() {
			if !codemodeAllowed(name) {
				continue
			}
			description := tool.Description()
			score := codemodeSearchScore(name, description, query, tokens)
			if score < 0 {
				continue
			}
			summary, _, _ := strings.Cut(description, "\n")
			results = append(results, entry{name, codemodeUTF8Prefix(summary, 160), score, "tool"})
		}
		if b.snippets != nil {
			snippets, snippetWarnings, err := b.snippets.list()
			warnings = append(warnings, snippetWarnings...)
			if err != nil {
				return codemodeFailure("snippet_error", err.Error())
			}
			for _, snippet := range snippets {
				score := codemodeSearchScore(snippet.Name, snippet.Description, query, tokens)
				if score >= 0 {
					results = append(results, entry{snippet.Name, codemodeUTF8Prefix(snippet.Description, 160), score, "snippet"})
				}
			}
		}
		sort.Slice(results, func(i, j int) bool {
			if results[i].Score != results[j].Score {
				return results[i].Score > results[j].Score
			}
			if results[i].Name == results[j].Name {
				return results[i].Kind < results[j].Kind
			}
			return results[i].Name < results[j].Name
		})
		total := len(results)
		if len(results) > limit {
			results = results[:limit]
		}
		return codemodeReply{Result: map[string]any{"results": results, "total": total, "truncated": total > limit, "warnings": warnings}}
	case "result":
		if len(p.Value) == 0 {
			return codemodeFailure("bad_request", "value is required")
		}
		var compact bytes.Buffer
		if err := json.Compact(&compact, p.Value); err != nil {
			return codemodeFailure("bad_request", "invalid result JSON")
		}
		if compact.Len() > 256*1024 {
			return codemodeFailure("limit", "result exceeds 256 KiB")
		}
		b.result = bytes.Clone(compact.Bytes())
		return codemodeReply{Result: struct{}{}}
	default:
		return codemodeFailure("bad_request", "unknown method")
	}
}

// invokeParallel runs read-only calls at the same time. Every call is checked
// before the first one runs; the reply holds one entry per call, in order.
func (b *codemodeBridge) invokeParallel(ctx context.Context, calls []core.NestedCall) codemodeReply {
	if refusal := b.checkBudget(len(calls)); refusal != nil {
		return *refusal
	}
	for i, call := range calls {
		name, resolveErr := b.resolveName(call.Name)
		if resolveErr != nil {
			return codemodeReply{Error: resolveErr}
		}
		if tool, _ := b.inv.Tools().Get(name); !codemodeAllowed(name) || !core.IsParallelSafe(tool) {
			return codemodeFailure("not_allowed", fmt.Sprintf("tool %q cannot run in parallel; call it on its own", name))
		}
		calls[i].Name = name
	}
	checked := core.WithNestedCheck(ctx, b.checkExecution)
	trial := b.trialID() // Read-only calls leave nothing to capture.
	replies := make([]codemodeReply, 0, len(calls))
	size := len(`{"result":[]}`)
	// Running one group at a time bounds what is held: a reply keeps only the
	// text and data of a result, not its images.
	for group := range slices.Chunk(calls, core.MaxParallelToolCalls) {
		if err := ctx.Err(); err != nil {
			return codemodeFailure("closed", err.Error())
		}
		b.calls += len(group)
		for i, out := range b.inv.InvokeAll(checked, group) {
			reply := b.account(out, group[i].Name, trial, out.Ended, nil)
			encoded, err := json.Marshal(reply)
			if err != nil {
				return codemodeFailure("bad_request", "cannot encode a parallel result")
			}
			size += len(encoded) + len(",")
			replies = append(replies, reply)
		}
		if size > codemodeMaxLine {
			return codemodeFailure("limit", "parallel results exceed 8 MiB; ask for fewer or smaller results")
		}
	}
	return codemodeReply{Result: replies}
}

func (b *codemodeBridge) checkBudget(calls int) *codemodeReply {
	if b.calls+calls <= codemodeMaxCalls {
		return nil
	}
	refusal := codemodeFailure("limit", fmt.Sprintf("codemode permits at most %d tool calls", codemodeMaxCalls))
	return &refusal
}

func (b *codemodeBridge) trialID() int {
	if b.trial == nil {
		return 0
	}
	return b.trial.id
}

// account records one finished call and describes it to the program. ended is
// the context error seen when the call completed.
func (b *codemodeBridge) account(out core.NestedOutcome, name string, trial int, ended error, notices []string) codemodeReply {
	b.activity.record(out, trial)
	if ended != nil {
		if out.Result.IsError {
			b.unseen = append(b.unseen, "nested call ended after the program stopped: "+name+": "+lateStatus(ended, out.Result.Data))
		}
		b.unseen = append(b.unseen, notices...)
	}
	return b.outcomeReply(out)
}

// outcomeReply counts one finished call and builds its reply.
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

func codemodeUTF8Prefix(s string, max int) string {
	if len(s) <= max {
		return s
	}
	for max > 0 && !utf8.RuneStart(s[max]) {
		max--
	}
	return s[:max]
}
func codemodeText(content []provider.Content) string {
	const max = 1024 * 1024
	var text strings.Builder
	truncated := false
	for _, c := range content {
		block, ok := c.(provider.TextBlock)
		if !ok {
			continue
		}
		if len(block.Text) > max-text.Len() {
			text.WriteString(codemodeUTF8Prefix(block.Text, max-text.Len()))
			truncated = true
			break
		}
		text.WriteString(block.Text)
	}
	if truncated {
		text.WriteString("\n[codemode: output truncated at 1 MiB]")
	}
	return text.String()
}
func (b *codemodeBridge) mergeContext(c provider.ToolContext) {
	for _, v := range c.Reads {
		if !slices.Contains(b.ctxMerge.Reads, v) {
			b.ctxMerge.Reads = append(b.ctxMerge.Reads, v)
		}
	}
	for _, v := range c.Discovers {
		if !slices.Contains(b.ctxMerge.Discovers, v) {
			b.ctxMerge.Discovers = append(b.ctxMerge.Discovers, v)
		}
	}
}
