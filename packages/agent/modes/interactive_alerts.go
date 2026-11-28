package modes

import (
	"github.com/bnema/zut/packages/agent/extproto"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/tui"
)

// alertReason names the event, independently of the terminal's bell policy.
type alertReason string

const (
	alertAgentDone            alertReason = "agent_done"
	alertAgentError           alertReason = "agent_error"
	alertResponseTruncated    alertReason = "response_truncated"
	alertRescueRequired       alertReason = "rescue_required"
	alertAwaitingConfirmation alertReason = "awaiting_confirmation"
	alertAwaitingAnswers      alertReason = "waiting for answers"
	alertGoalBlocked          alertReason = "goal_blocked"
	alertGoalPaused           alertReason = "goal_paused"
	alertLoginAction          alertReason = "login_action"
)

// alertNeedsInput emits immediately, even while the agent is busy.
func (i *Interactive) alertNeedsInput(reason alertReason) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.alertNeedsInputLocked(reason)
}

// alertNeedsInputLocked shares the renderer's terminal output boundary.
func (i *Interactive) alertNeedsInputLocked(reason alertReason) {
	i.emitAlertLocked(extproto.AlertRequest{Kind: extproto.AlertKindBell, Reason: string(reason)})
}

// alertGoalTransitionLocked ignores loaded statuses and repeated updates.
func (i *Interactive) alertGoalTransitionLocked(previous, next core.GoalStatus) {
	if previous != core.GoalActive {
		return
	}
	switch next {
	case core.GoalBlocked:
		i.alertNeedsInputLocked(alertGoalBlocked)
	case core.GoalPaused:
		i.alertNeedsInputLocked(alertGoalPaused)
	}
}

func terminalAlertsEnabled(enabled *bool) bool {
	return enabled == nil || *enabled
}

// emitAlertLocked applies the shared terminal-alert policy. The caller must
// hold i.mu because terminal writes share the renderer's output boundary.
func (i *Interactive) emitAlertLocked(alert extproto.AlertRequest) {
	if alert.Kind != extproto.AlertKindBell || !terminalAlertsEnabled(i.cfg.TerminalAlertsEnabled) || i.cfg.Terminal == nil {
		return
	}
	_ = tui.WriteBell(i.cfg.Terminal)
}
