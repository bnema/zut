package modes

import (
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
)

// activityKind describes a user-visible operation. It is deliberately local
// to interactive modes: public consumers receive factual core events instead
// of rendered UI labels.
type activityKind string

const (
	activityWaitingResidents     activityKind = "waiting_residents"
	activityIdle                 activityKind = "idle"
	activityPreparingRequest     activityKind = "preparing_request"
	activitySendingRequest       activityKind = "sending_request"
	activityWaitingForResponse   activityKind = "waiting_for_response"
	activityReceivingResponse    activityKind = "receiving_response"
	activityPreparingTool        activityKind = "preparing_tool"
	activityAwaitingConfirmation activityKind = "awaiting_confirmation"
	activityRunningTool          activityKind = "running_tool"
	activitySendingToolResults   activityKind = "sending_tool_results"
	activityRetryingRequest      activityKind = "retrying_request"
	activityCompactingHistory    activityKind = "compacting_history"
	activityCondensingHistory    activityKind = "condensing_history"
	activityRunningShellCommand  activityKind = "running_shell_command"
	activityConsultingServerTool activityKind = "consulting_server_tool"
)

type activity struct {
	kind        activityKind
	provider    string
	model       string
	tool        string
	attempt     int
	maxTries    int
	retryIn     time.Duration
	retryReason string
}

func (a activity) label() string {
	switch a.kind {
	case activityWaitingResidents:
		return "Waiting for sub-agents"
	case activityPreparingRequest:
		return "Preparing request"
	case activitySendingRequest:
		return "Sending request to " + activityText(a.provider, "provider")
	case activityWaitingForResponse:
		return "Waiting for " + activityText(a.model, "model") + " to respond"
	case activityReceivingResponse:
		return "Receiving response from " + activityText(a.model, "model")
	case activityPreparingTool:
		return "Preparing tool: " + activityText(a.tool, "tool")
	case activityAwaitingConfirmation:
		return "Waiting for approval: " + activityText(a.tool, "tool")
	case activityRunningTool:
		return "Running tool: " + activityText(a.tool, "tool")
	case activitySendingToolResults:
		return "Sending tool results to " + activityText(a.provider, "provider")
	case activityRetryingRequest:
		if a.retryReason != "" {
			return "Retrying request: " + a.retryReason
		}
		if a.attempt <= 0 || a.maxTries <= 0 {
			return "Retrying request"
		}
		return "Retrying request in " + a.retryIn.Round(time.Millisecond).String() + " (attempt " + strconv.Itoa(a.attempt) + "/" + strconv.Itoa(a.maxTries) + ")"
	case activityCompactingHistory:
		return "Compacting conversation history"
	case activityCondensingHistory:
		return "Condensing conversation history"
	case activityRunningShellCommand:
		return "Running shell command"
	case activityConsultingServerTool:
		return "Consulting " + activityText(a.tool, "server tool") + "…"
	default:
		return ""
	}
}

func activityText(value, fallback string) string {
	value = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, value)
	value = strings.TrimSpace(value)
	if value == "" {
		return fallback
	}
	return value
}

// agentActivity reduces agent lifecycle facts into one current activity. It
// tracks all pending tool calls so a multi-tool round does not claim results
// are being sent while another tool still needs to run.
type agentActivity struct {
	activity
	pendingToolCalls map[string]string
	toolOrder        []string
	// startedCalls holds the pending calls that run; several can at once.
	startedCalls map[string]bool
}

func newAgentActivity(provider, model string) agentActivity {
	return agentActivity{activity: activity{
		kind:     activityPreparingRequest,
		provider: provider,
		model:    model,
	}}
}

// showPendingCall names a running call, else the first one still waiting. It
// reports whether a call is pending.
func (a *agentActivity) showPendingCall() bool {
	found := false
	for _, id := range a.toolOrder {
		name, pending := a.pendingToolCalls[id]
		switch {
		case !pending:
		case a.startedCalls[id]:
			a.kind, a.tool = activityRunningTool, name
			return true
		case !found:
			a.kind, a.tool, found = activityPreparingTool, name, true
		}
	}
	return found
}

// restoreCalls rebuilds the call tracking from the live tools of a snapshot.
func (a *agentActivity) restoreCalls(tools []session.LiveTool) {
	a.pendingToolCalls, a.startedCalls, a.toolOrder = map[string]string{}, map[string]bool{}, nil
	for _, t := range tools {
		if t.State != "pending" && t.State != "running" {
			continue
		}
		a.pendingToolCalls[t.ID] = t.Name
		a.startedCalls[t.ID] = t.State == "running"
		a.toolOrder = append(a.toolOrder, t.ID)
	}
	// Without pending calls, a tool named before the snapshot has finished.
	if !a.showPendingCall() && (a.kind == activityRunningTool || a.kind == activityPreparingTool) {
		a.kind, a.tool = activityWaitingForResponse, ""
	}
}

func (a *agentActivity) apply(ev core.AgentEvent) {
	if a == nil {
		return
	}
	switch e := ev.(type) {
	case core.EvTurnStart:
		a.kind = activityPreparingRequest
		a.pendingToolCalls = nil
		a.toolOrder = nil
		a.startedCalls = nil
	case core.EvRequestStarted:
		a.kind = activitySendingRequest
		if e.Provider != "" {
			a.provider = e.Provider
		}
		if e.Model != "" {
			a.model = e.Model
		}
	case core.EvAssistantStart:
		a.kind = activityWaitingForResponse
	case core.EvTextDelta:
		a.kind = activityReceivingResponse
	case core.EvToolUseStart:
		a.kind = activityPreparingTool
		a.tool = e.Name
	case core.EvToolCall:
		if a.pendingToolCalls == nil {
			a.pendingToolCalls = make(map[string]string)
		}
		if _, exists := a.pendingToolCalls[e.ID]; !exists {
			a.toolOrder = append(a.toolOrder, e.ID)
		}
		a.pendingToolCalls[e.ID] = e.Name
		a.kind = activityPreparingTool
		a.tool = e.Name
	case core.EvToolExecutionStarted:
		if a.startedCalls == nil {
			a.startedCalls = make(map[string]bool)
		}
		a.startedCalls[e.ID] = true
		a.kind = activityRunningTool
		a.tool = e.Name
	case core.EvToolResult:
		if _, exists := a.pendingToolCalls[e.ID]; !exists {
			return
		}
		delete(a.pendingToolCalls, e.ID)
		delete(a.startedCalls, e.ID)
		if len(a.pendingToolCalls) == 0 {
			a.kind = activitySendingToolResults
			a.tool = ""
			return
		}
		a.showPendingCall()
	case core.EvServerTool:
		// A provider-executed tool (the native advisor) runs inside the
		// model request; the outcome is shown in the transcript.
		if e.Phase == provider.ServerToolPhaseStart {
			a.kind = activityConsultingServerTool
			a.tool = e.Name
		} else if a.kind == activityConsultingServerTool {
			a.kind = activityWaitingForResponse
			a.tool = ""
		}
	case core.EvRetryScheduled:
		// Agent retries discard the preceding partial assistant message.
		// Its proposed tool calls cannot run, so they must not affect the
		// next successful attempt's batch accounting.
		if e.Scope == core.RetryScopeAgent {
			a.pendingToolCalls = nil
			a.toolOrder = nil
			a.startedCalls = nil
		}
		a.kind = activityRetryingRequest
		a.attempt = e.Attempt
		a.maxTries = e.MaxAttempts
		a.retryIn = e.Delay
		a.retryReason = e.Reason
	}
}
