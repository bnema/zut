// Package core implements the agent loop, tool runtime, and session
// persistence. It is provider-agnostic: it talks to an LLM only through
// the provider.Client interface.
package core

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"

	"github.com/bnema/zut/packages/provider"
)

// Tool is a capability the agent can invoke.
type Tool interface {
	// Name is the unique tool id shown to the LLM.
	Name() string
	// Description is a one-line summary shown to the LLM.
	Description() string
	// Schema is a JSON Schema object for Execute's args.
	Schema() json.RawMessage
	// Execute runs the tool. progress may be called any number of times
	// with partial textual output (for UIs); it is not sent to the LLM.
	Execute(ctx context.Context, args json.RawMessage, progress func(string)) (ToolResult, error)
}

// ToolPreviewer is optionally implemented by tools that can describe their
// exact effect without applying it. Confirmation UIs use the preview before
// allowing a side-effecting call to proceed.
type ToolPreviewer interface {
	Preview(ctx context.Context, args json.RawMessage) (ToolResult, error)
}

// ParallelTool is optionally implemented by tools whose calls may run at the
// same time as other such calls. They must be safe for concurrent use, must not
// change files or other external state, and no call may depend on another one
// of the same batch. Internal caches, such as web references, are allowed.
// Wrappers must forward it.
type ParallelTool interface {
	ParallelSafe() bool
}

// IsParallelSafe reports whether calls to t may run concurrently.
func IsParallelSafe(t Tool) bool {
	p, ok := t.(ParallelTool)
	return ok && p.ParallelSafe()
}

// ToolArgumentRewritePolicy optionally prevents extension guards from
// replacing a tool call's arguments before execution.
type ToolArgumentRewritePolicy interface {
	AllowArgumentRewrite() bool
}

// ToolResult is the outcome of Tool.Execute.
type ToolResult struct {
	// Content is sent back to the LLM (text and/or images).
	Content []provider.Content
	// IsError marks this result as an error to the LLM.
	IsError bool
	// ActivateTools names previously deferred tools that become available
	// after this result. Unknown names are ignored by the agent.
	ActivateTools []string
	// Details is arbitrary data for UIs and logs; not sent to the LLM.
	Details any
	// Data is a machine-readable result for nested callers (codemode). It is never sent to the LLM or persisted.
	Data any `json:"-"`
	// Timing is populated by the core invocation boundary. It is also copied
	// to the persisted/provider-facing tool-result block, where it remains
	// optional for compatibility with older sessions.
	Timing *provider.ToolTiming
	// Context describes workspace resources read, discovered, or mutated by
	// this result. Core uses it only for provider-visible stale-result pruning.
	Context provider.ToolContext
	// Activity describes nested calls for display. It is persisted with the
	// tool-result block and never sent to a model.
	Activity *provider.ToolActivity `json:",omitempty"`
	// PlanOperation is set by core when a plan call passed validation and is
	// pending commit. It is applied to agent state only after CommitToolResult
	// succeeds.
	PlanOperation *PlanOperation
	// RulesOperation is set by core when a rules call changed the registry and
	// is pending commit. It is applied only after CommitToolResult succeeds. It is
	// daemon-local state and never encoded.
	RulesOperation *RulesOperation `json:"-"`
	// RetainSkill, when set on a successful result, records a skill the agent
	// keeps across compaction. Core applies it after CommitToolResult succeeds.
	// It is daemon-local state and never encoded.
	RetainSkill *RetainedSkill `json:"-"`
	// Usage reports model usage the tool spent itself (for example the
	// advisor tool calling another model), with CostUSD already computed.
	// Core folds it into the cumulative cost only, never into the context
	// gauge, then clears it. It is never sent to the LLM or persisted in the
	// tool-result block. Usage is lost when Execute returns an error, so a
	// tool that spent money must report failure as an IsError result.
	Usage *provider.Usage `json:"-"`
}

// Registry is a name->Tool map.
type Registry map[string]Tool

// NewRegistry builds a Registry from a list of tools.
func NewRegistry(tools ...Tool) Registry {
	r := Registry{}
	for _, t := range tools {
		r[t.Name()] = t
	}
	return r
}

// Specs returns the tool definitions to advertise to the LLM.
// Sorted by tool name so the order is stable across requests. This
// is load-bearing for provider-side prompt caching: providers
// prefix-match tool definitions, and Go's map iteration order is
// randomized per call, which would otherwise bust the cache every
// single turn.
func (r Registry) Specs() []provider.Tool {
	names := make([]string, 0, len(r))
	for name := range r {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]provider.Tool, 0, len(r))
	for _, name := range names {
		t := r[name]
		deferred := false
		if d, ok := t.(interface{ Deferred() bool }); ok {
			deferred = d.Deferred()
		}
		out = append(out, provider.Tool{
			Name:        t.Name(),
			Description: t.Description(),
			Schema:      t.Schema(),
			Deferred:    deferred,
		})
	}
	return out
}

// Get looks up a tool by name.
func (r Registry) Get(name string) (Tool, error) {
	t, ok := r[name]
	if !ok {
		return nil, fmt.Errorf("unknown tool %q", name)
	}
	return t, nil
}
