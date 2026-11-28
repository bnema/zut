package modes

import (
	"context"
	"fmt"
	"strings"

	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/core"
)

// These tags remain presentation filters for historical saved transcripts.
const goalContinueMetaKey = "zut_goal_continue"
const goalInterruptReassessMetaKey = "zut_goal_interrupt_reassess"

// portGoalCommand maps the /goal sub-forms onto the daemon's GoalCommand.
// Status and history are read from session state the client already holds.
func (i *Interactive) portGoalCommand(cmd string, parts []string) {
	var goal session.GoalCommand
	arg := ""
	if len(parts) == 2 {
		arg = strings.ToLower(parts[1])
	}
	switch {
	case len(parts) == 1 || arg == "status":
		i.showGoalStatus()
		return
	case arg == "history":
		i.showGoalHistory()
		return
	case arg == "pause" || arg == "resume" || arg == "clear":
		goal.Op = arg
	default:
		goal = session.GoalCommand{Op: "set", Objective: strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(cmd), parts[0]))}
	}
	i.portSettingsCall("goal", func(ctx context.Context, port session.Port) error {
		return port.SetGoal(ctx, goal)
	})
}

func copyGoal(g *core.SessionGoal) *core.SessionGoal {
	if g == nil {
		return nil
	}
	v := *g
	if g.TokenBudget != nil {
		b := *g.TokenBudget
		v.TokenBudget = &b
	}
	return &v
}

func goalOwner(g core.SessionGoal) core.GoalOwner {
	if g.Owner == "" {
		return core.GoalOwnerUser
	}
	return g.Owner
}

func (i *Interactive) setGoalCommandStatus(message string) {
	i.mu.Lock()
	i.statusOK, i.statusErr = message, ""
	i.mu.Unlock()
	i.invalidate()
}

// showGoalStatus renders the current goal: the full goal from the latest
// GoalEvent, else the Info summary from the snapshot.
func (i *Interactive) showGoalStatus() {
	i.mu.Lock()
	known, detail, summary := i.goalDetailKnown, copyGoal(i.goalDetail), i.portInfo.Goal
	i.mu.Unlock()
	var status string
	switch {
	case known && detail != nil:
		status = fmt.Sprintf("goal %s (%s): %s", detail.Status, goalOwner(*detail), detail.Objective)
		if detail.TokenBudget != nil {
			status += fmt.Sprintf(" (%d / %d tokens)", detail.TokensUsed, *detail.TokenBudget)
		} else if detail.TokensUsed > 0 {
			status += fmt.Sprintf(" (%d tokens)", detail.TokensUsed)
		}
		if detail.Reason != "" {
			status += " (" + detail.Reason + ")"
		}
	case !known && summary != nil:
		status = fmt.Sprintf("goal %s: %s", summary.Status, summary.Objective)
	default:
		status = "no autonomous goal"
	}
	i.setGoalCommandStatus(status)
}

// showGoalHistory renders the session's prior goal states, oldest first.
func (i *Interactive) showGoalHistory() {
	i.mu.Lock()
	history := append([]core.SessionGoal(nil), i.goalHistory...)
	i.mu.Unlock()
	if len(history) == 0 {
		i.setGoalCommandStatus("no goal history")
		return
	}
	entries := make([]string, 0, len(history))
	for _, g := range history {
		entry := fmt.Sprintf("%s (%s): %s", g.Status, goalOwner(g), g.Objective)
		if g.Reason != "" {
			entry += " (" + g.Reason + ")"
		}
		entries = append(entries, entry)
	}
	i.setGoalCommandStatus("goal history: " + strings.Join(entries, " → "))
}
