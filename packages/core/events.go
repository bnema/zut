package core

import (
	"encoding/json"
	"time"

	"github.com/bnema/zut/packages/provider"
)

// AgentEvent is the superset of events emitted by an Agent run.
// Consumers discriminate via a type switch. Each concrete type has a
// Type() method for JSON serialization.
type AgentEvent interface {
	Type() string
}

type EvTurnStart struct {
	Step   int
	TurnID string
}

func (EvTurnStart) Type() string { return "turn_start" }

type EvUserMessage struct {
	Message provider.Message
}

func (EvUserMessage) Type() string { return "user_message" }

type EvAssistantStart struct{}

func (EvAssistantStart) Type() string { return "assistant_start" }

// RetryScope identifies the retry layer that issued an activity event.
type RetryScope string

const (
	RetryScopeProvider RetryScope = "provider"
	RetryScopeAgent    RetryScope = "agent"
)

// RetryLifecycleEvent identifies a sanitized retry audit record.
type RetryLifecycleEvent string

const (
	RetryLifecycleRequestFailed  RetryLifecycleEvent = "request_failed"
	RetryLifecycleRetryScheduled RetryLifecycleEvent = "retry_scheduled"
)

// RetryReason is an allowlisted failure category safe for session persistence.
type RetryReason string

const (
	RetryReasonOverload      RetryReason = "overload"
	RetryReasonRateLimit     RetryReason = "rate_limit"
	RetryReasonQuota         RetryReason = "quota"
	RetryReasonServer        RetryReason = "server"
	RetryReasonNetwork       RetryReason = "network"
	RetryReasonTimeout       RetryReason = "timeout"
	RetryReasonAuth          RetryReason = "auth"
	RetryReasonContextWindow RetryReason = "context_window"
	RetryReasonClient        RetryReason = "client"
	RetryReasonUnknown       RetryReason = "unknown"
)

// RetryLifecycleRecord contains only bounded, privacy-safe retry metadata.
// Raw provider errors and response bodies must never be added to this type.
type RetryLifecycleRecord struct {
	Event       RetryLifecycleEvent `json:"event"`
	Scope       RetryScope          `json:"scope"`
	Attempt     int                 `json:"attempt"`
	MaxAttempts int                 `json:"max_attempts"`
	Reason      RetryReason         `json:"reason"`
	Terminal    bool                `json:"terminal,omitempty"`
	DelayMS     int64               `json:"delay_ms,omitempty"`
}

// EvRequestStarted reports an outbound provider request attempt.
type EvRequestStarted struct {
	Provider    string
	Model       string
	Scope       RetryScope
	Attempt     int
	MaxAttempts int
}

func (EvRequestStarted) Type() string { return "request_started" }

// EvCacheDiagnostics reports sanitized provider cache-routing state. It never
// includes prompt text, durable IDs, request bodies, or credentials.
type EvCacheDiagnostics struct {
	Eligible     bool
	Mode         string
	Transport    string
	Continuation string
}

func (EvCacheDiagnostics) Type() string { return "cache_diagnostics" }

// EvRetryScheduled reports a retry delay before its upcoming attempt.
type EvRetryScheduled struct {
	Scope       RetryScope
	Attempt     int
	MaxAttempts int
	Delay       time.Duration
	Reason      string // Optional user-visible retry reason, e.g. "idle timeout (1/1)".
}

func (EvRetryScheduled) Type() string { return "retry_scheduled" }

type EvTextDelta struct {
	Delta string
}

func (EvTextDelta) Type() string { return "text_delta" }

type EvToolCall struct {
	ID   string
	Name string
	Args json.RawMessage
}

func (EvToolCall) Type() string { return "tool_call" }

// EvToolExecutionStarted fires after guards and confirmation allow a call,
// immediately before the tool starts executing.
type EvToolExecutionStarted struct {
	ID   string
	Name string
}

func (EvToolExecutionStarted) Type() string { return "tool_execution_started" }

// EvToolUseStart fires the moment the provider announces a new
// tool_use block during streaming, before any arg JSON has
// arrived. Gives UIs a hook to pre-render a live "tool is being
// composed" panel so the user sees the model typing the call in
// real time. Name is already final at this point; Args is empty.
type EvToolUseStart struct {
	ID   string
	Name string
}

func (EvToolUseStart) Type() string { return "tool_use_start" }

// EvToolUseArgs fires for each delta fragment of the tool_use
// block's argument JSON. Concatenating every delta for a given
// ID produces the full JSON string; during streaming it's likely
// truncated mid-value. UIs can extract partial string fields
// (e.g. the `content` arg of `write`) with an escape-aware scan.
type EvToolUseArgs struct {
	ID    string
	Delta string
}

func (EvToolUseArgs) Type() string { return "tool_use_args" }

// EvToolUseEnd fires when the provider marks the tool_use block
// complete. At this point the full args JSON is known; a separate
// EvToolCall follows once the assistant message is assembled,
// carrying the parsed block that actually runs.
type EvToolUseEnd struct {
	ID string
}

func (EvToolUseEnd) Type() string { return "tool_use_end" }

// EvServerTool reports a provider-executed server tool (for example the
// native advisor). Phase is provider.ServerToolPhaseStart or
// provider.ServerToolPhaseResult. Text is plaintext advice when the
// provider returned it; Redacted marks encrypted advice. The host never
// executes server tools.
type EvServerTool struct {
	ID        string
	Name      string
	Phase     string
	Text      string `json:",omitempty"`
	ErrorCode string `json:",omitempty"`
	Redacted  bool   `json:",omitempty"`
}

func (EvServerTool) Type() string { return "server_tool" }

type EvToolProgress struct {
	ID   string
	Text string
}

func (EvToolProgress) Type() string { return "tool_progress" }

// PlanStepStatus is the state of one plan checklist step.
type PlanStepStatus string

const (
	PlanPending    PlanStepStatus = "pending"
	PlanInProgress PlanStepStatus = "in_progress"
	PlanCompleted  PlanStepStatus = "completed"
)

// PlanStep is one model-maintained task in a plan update.
type PlanStep struct {
	Step   string         `json:"step"`
	Status PlanStepStatus `json:"status"`
}

// PlanUpdate replaces the model's current task checklist for a turn.
type PlanUpdate struct {
	Explanation *string    `json:"explanation"`
	Plan        []PlanStep `json:"plan"`
	// Changed lists the 0-based indices in Plan that an add or update call
	// touched, so a host can render only those steps. It is nil for set,
	// remove, and clear, whose result should be shown in full.
	Changed []int `json:"changed,omitempty"`
}

// EvPlanUpdate reports a successful plan call before its tool result.
type EvPlanUpdate struct {
	// CallID identifies the tool call that produced this update. It is
	// optional for compatibility with hosts that predate persisted plans.
	CallID string
	Update PlanUpdate
}

func (EvPlanUpdate) Type() string { return "plan_update" }

type EvToolResult struct {
	ID     string
	Result ToolResult
}

func (EvToolResult) Type() string { return "tool_result" }

type EvUsage struct {
	Usage      provider.Usage
	Cumulative provider.Usage
	// External marks usage spent by a tool rather than by the executor's
	// model turn. It updates cost totals but must not be treated as the
	// current context size.
	External bool `json:",omitempty"`
	// Limits is the provider's account-wide subscription allowance snapshot,
	// when the response reported one.
	Limits *provider.SubscriptionLimits `json:",omitempty"`
}

func (EvUsage) Type() string { return "usage" }

type EvAssistantMessage struct {
	Message provider.Message
}

func (EvAssistantMessage) Type() string { return "assistant_message" }

type EvTurnEnd struct {
	Stop provider.StopReason
	Err  error
}

func (EvTurnEnd) Type() string { return "turn_end" }

type EvTurnRecovery struct {
	// Reason is missing_answer or commentary_only.
	Reason string
	// Attempt is always 1: one recovery allowance per top-level invocation.
	Attempt int
}

func (EvTurnRecovery) Type() string { return "turn_recovery" }

// EvRepetitionGuard reports repeated content detection to hosts.
type EvRepetitionGuard struct {
	Kind    RepetitionKind       `json:"kind"`
	Stage   RepetitionGuardStage `json:"stage"`
	Count   int                  `json:"count"`
	Elapsed time.Duration        `json:"elapsed"`
}

func (EvRepetitionGuard) Type() string { return "repetition_guard" }

type EvDone struct{}

func (EvDone) Type() string { return "done" }

type EvError struct {
	Err error
}

func (EvError) Type() string { return "error" }

// EvNestedToolStarted reports execution, not composition, of a nested call.
// Args contains normalized execution arguments, including guard rewrites.
type EvNestedToolStarted struct {
	ID, ParentID, Name string
	Args               json.RawMessage
	// Target is the bounded path, command, or query the call acts on.
	Target string `json:",omitempty"`
}

func (EvNestedToolStarted) Type() string { return "nested_tool_started" }

// EvNestedToolResult reports every nested invocation without committing history.
type EvNestedToolResult struct {
	ID, ParentID, Name string
	IsError, Denied    bool
	Summary            string
	// Step is bounded display metadata; nil from peers that predate it.
	Step *provider.ToolStep `json:",omitempty"`
}

func (EvNestedToolResult) Type() string { return "nested_tool_result" }
