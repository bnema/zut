package modes

import (
	"context"
	"errors"
	"strings"

	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/provider"
)

func shellEscapeCommand(text string) (string, bool) {
	return ShellEscapeCommand(text)
}
func ShellEscapeCommand(text string) (string, bool) {
	trimmed := strings.TrimLeft(text, " \t")
	if !strings.HasPrefix(trimmed, "!") {
		return "", false
	}
	cmd := strings.TrimSpace(strings.TrimPrefix(trimmed, "!"))
	if cmd == "" {
		return "", false
	}
	return cmd, true
}

type shellEscapeRun struct {
	gen               uint64
	replied, hydrated bool
}

func (i *Interactive) startShellEscape(parent context.Context, cmd string) {
	i.mu.Lock()
	if i.busy || i.shellRunning {
		i.statusErr = "busy — wait for the current turn to finish before running a shell command"
		i.statusOK = ""
		i.mu.Unlock()
		i.invalidate()
		return
	}
	if parent == nil {
		parent = i.runCtx
	}
	if parent == nil {
		parent = context.Background()
	}
	port := i.port
	run := &shellEscapeRun{gen: i.sessionGen}
	ctx, cancel := context.WithCancel(parent)
	i.requestNextPromptDismissalLocked()
	i.busy = true
	i.shellRunning = true
	i.shellRun = run
	i.shellLive = "$ " + cmd + "\n\n"
	i.cancelTurn = cancel
	i.statusErr = ""
	i.statusOK = ""
	i.spin.Start()
	i.activity = agentActivity{activity: activity{kind: activityRunningShellCommand}}
	// Clear stale extension notes the same way a new turn would so the
	// screen doesn't accumulate transient state.
	i.extNotes = nil
	i.scrollOffset = 0
	i.parkedTurn = 0
	i.parkedTotal = 0
	i.helpBlock = nil
	i.mu.Unlock()
	i.invalidate()

	go func() {
		defer cancel()
		var res session.ShellResult
		err := errors.New("no session attached")
		if port != nil {
			res, err = port.RunShell(ctx, cmd)
		}

		select {
		case i.loopCalls <- func() { i.applyShellResult(run, res, err) }:
		case <-parent.Done():
		}
	}()
}

func (i *Interactive) applyShellResult(run *shellEscapeRun, res session.ShellResult, err error) {
	i.mu.Lock()
	if i.sessionGen != run.gen || i.shellRun != run {
		i.mu.Unlock()
		return
	}
	// A successful RPC says nothing about how far the subscription has
	// caught up. The context message, not the reply, replaces the overlay.
	i.cancelTurn = nil
	run.replied = err == nil
	if i.shellRunning && (err != nil || run.hydrated) {
		i.finishShellOverlayLocked()
	}
	i.statusOK, i.statusErr = "", ""
	switch {
	case errors.Is(err, session.ErrUnknownRequest):
		i.statusErr = "daemon too old for !commands; restart the daemon"
	case res.Cancelled || errors.Is(err, context.Canceled):
		i.statusErr = "shell command cancelled"
	case err != nil:
		i.statusErr = "shell command failed: " + err.Error()
	case res.IsError:
		i.statusErr = "shell command failed"
	default:
		i.statusOK = "shell command finished"
	}
	i.mu.Unlock()
	i.invalidate()
}

func (i *Interactive) shellOverlayCurrentLocked() bool {
	return i.shellRunning && i.shellRun != nil && i.shellRun.gen == i.sessionGen
}

func (i *Interactive) finishShellOverlayLocked() {
	i.clearShellOverlayLocked()
	i.busy = i.portInfo.Run == session.RunStateRunning || i.portInfo.Run == session.RunStateCompacting
	if !i.busy {
		i.activity.activity = activity{kind: activityIdle}
		i.drainChatArchiveLocked()
		if work := i.takePendingIdleWorkLocked(); len(work) > 0 {
			go runPendingIdleWork(work)
		}
	}
}

// Clear local ownership on a session switch, without draining work against
// the old session's Info. Hydration will project the new session's state.
func (i *Interactive) clearShellOverlayLocked() {
	i.shellRunning = false
	i.shellLive = ""
	i.cancelTurn = nil
}

func mainAlertReason(ctx context.Context, err, turnErr error, stop provider.StopReason, hasNext, rescue, recovering, autoCompacting bool) alertReason {
	if ctx.Err() != nil || hasNext || recovering || autoCompacting {
		return ""
	}
	if rescue {
		return alertRescueRequired
	}
	if stop == provider.StopAborted {
		return ""
	}
	if err != nil || turnErr != nil || stop == provider.StopError {
		return alertAgentError
	}
	if stop == provider.StopLength {
		return alertResponseTruncated
	}
	return alertAgentDone
}

func NormalizeAutoCompactThreshold(threshold *int) int {
	const defaultAutoCompactThreshold = 85
	if threshold == nil {
		return defaultAutoCompactThreshold
	}
	switch *threshold {
	case 0, 70, 80, 85, 90, 95:
		return *threshold
	default:
		return defaultAutoCompactThreshold
	}
}
func ShouldAutoCompact(inputTokens, contextWindow, thresholdPercent int) bool {
	if inputTokens <= 0 || contextWindow <= 0 || thresholdPercent <= 0 {
		return false
	}
	return float64(inputTokens)/float64(contextWindow) >= float64(thresholdPercent)/100
}
