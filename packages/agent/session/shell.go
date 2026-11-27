package session

import (
	"context"
	"errors"
	"strings"

	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
)

const ShellEscapeTimeoutSeconds = 600
const MaxShellContextBytes = 64 << 10

// RunShell reserves the session on the actor but executes outside it, so
// subscribers, cancellation and busy checks remain responsive.
func (c *Controller) RunShell(ctx context.Context, command string) (ShellResult, error) {
	if strings.TrimSpace(command) == "" || len(command) > MaxShellContextBytes {
		return ShellResult{}, errors.New("shell command is empty or exceeds size limit")
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan struct{})
	var ag *core.Agent
	var rejected error
	// Admission must finish even if cancellation races the actor reservation.
	if err := c.call(context.WithoutCancel(ctx), func() {
		if rejected = ctx.Err(); rejected != nil {
			return
		}
		if c.shellCancel != nil || c.turnSeam.isBusy() || c.compactSeam.compacting() {
			rejected = ErrBusy
			return
		}
		if c.deps.ShellRunner == nil {
			rejected = errors.New("session shell runner unavailable")
			return
		}
		ag = c.turnSeam.currentAgent()
		if ag == nil {
			rejected = errors.New("session agent unavailable")
			return
		}
		c.shellCancel, c.shellDone = cancel, done
		c.cancelPrediction()
		c.publishTurnInfo()
	}); err != nil {
		return ShellResult{}, err
	}
	if rejected != nil {
		return ShellResult{}, rejected
	}
	remaining := MaxShellContextBytes
	res, runErr := c.deps.ShellRunner.RunShell(runCtx, command, func(chunk string) {
		if remaining == 0 || len(chunk) == 0 {
			return
		}
		chunk = chunk[:min(len(chunk), remaining)]
		remaining -= len(chunk)
		_ = c.post(runCtx, func() { c.publish(EvShellOutput, ShellOutputEvent{Chunk: chunk}) })
	})
	close(done) // Close waits only for execution, not for the actor finalizer.
	var output strings.Builder
	if runErr != nil {
		output.WriteString("$ " + command + "\n\n" + runErr.Error() + "\n\n[error]")
	} else {
		for _, content := range res.Content {
			if text, ok := content.(provider.TextBlock); ok {
				output.WriteString(text.Text)
			}
		}
	}
	cancelled := runCtx.Err() != nil
	if cancelled {
		output.WriteString("\n\n[cancelled]")
	}
	out := ShellResult{Output: output.String(), IsError: runErr != nil || res.IsError || cancelled, Cancelled: cancelled}
	if len(out.Output) > MaxShellContextBytes {
		const marker = "[shell output truncated]\n"
		out.Output = marker + strings.ToValidUTF8(out.Output[len(out.Output)-MaxShellContextBytes+len(marker):], "")
	}
	err := c.call(context.WithoutCancel(ctx), func() {
		c.shellCancel, c.shellDone = nil, nil
		ag.AppendUserContext(out.Output, map[string]string{ShellEscapeMetaKey: "true"})
		msgs := ag.Messages()
		if c.deps.SessionStore != nil {
			c.deps.SessionStore.FlushSession()
		}
		c.publishAgent(core.EvUserMessage{Message: msgs[len(msgs)-1]})
		c.publishTurnInfo()
		c.drainQueued()
	})
	return out, err
}
