package modes

import (
	"context"
	"time"

	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/tui"
)

// nextPromptTimeout bounds one best-effort prediction request.
const nextPromptTimeout = 20 * time.Second

// nextPromptSuggestionsEnabled reports whether next prompt suggestions are
// on. nil means disabled: the feature is opt-in because every prediction is
// an extra model request.
func nextPromptSuggestionsEnabled(enabled *bool) bool {
	return enabled != nil && *enabled
}

// Locking: i.ed is owned by the Run loop. The functions below that touch it
// run on the Run loop (key handling, settings toggles, session events,
// loopCalls); the request goroutine only posts its result through
// i.loopCalls. nextPromptVersion and nextPromptCancel are guarded by i.mu.

// invalidateNextPromptLocked drops any in-flight prediction so a late
// result is ignored. The caller holds i.mu.
func (i *Interactive) invalidateNextPromptLocked() {
	i.nextPromptVersion++
	if i.nextPromptCancel != nil {
		i.nextPromptCancel()
		i.nextPromptCancel = nil
	}
}

// dismissNextPromptLocked invalidates the request and clears the stored ghost. The
// caller holds i.mu on the Run loop.
func (i *Interactive) dismissNextPromptLocked() {
	i.invalidateNextPromptLocked()
	i.clearNextPromptGhostLocked()
}

// clearNextPromptGhostLocked also updates the published editor under the
// renderer's lock, so a queued redraw reads the cleared view even before
// the next full editor publication.
func (i *Interactive) clearNextPromptGhostLocked() {
	i.nextPromptDismissPending = false
	if i.ed != nil {
		i.ed.SetGhost("")
	}
	if i.edView != nil {
		i.edView.SetGhost("")
	}
}

// requestNextPromptDismissal is safe off-loop. Cancel the prediction now,
// then wake the Run loop to clear the editor before its next publication.
func (i *Interactive) requestNextPromptDismissal() {
	i.mu.Lock()
	i.requestNextPromptDismissalLocked()
	i.mu.Unlock()
	i.invalidate()
}

func (i *Interactive) requestNextPromptDismissalLocked() {
	i.invalidateNextPromptLocked()
	i.nextPromptDismissPending = true
}

func (i *Interactive) flushNextPromptDismissal() {
	i.mu.Lock()
	if i.nextPromptDismissPending {
		i.clearNextPromptGhostLocked()
	}
	i.mu.Unlock()
}

// clearNextPromptSuggestion invalidates any request and removes the stored
// ghost text. Run loop only; the caller must not hold i.mu.
func (i *Interactive) clearNextPromptSuggestion() {
	i.mu.Lock()
	i.dismissNextPromptLocked()
	i.mu.Unlock()
}

// nextPromptTurnEndedCleanly reports whether end finished without error,
// cancellation, abort, or truncation.
func nextPromptTurnEndedCleanly(end *core.EvTurnEnd) bool {
	return end != nil && end.Err == nil && end.Stop == provider.StopEnd
}

// nextPromptEligibleLocked reports whether the UI can receive a suggestion,
// independently of whether the input buffer is empty. The caller holds i.mu
// on the Run loop.
func (i *Interactive) nextPromptEligibleLocked() bool {
	return nextPromptSuggestionsEnabled(i.cfg.NextPromptSuggestionsEnabled) &&
		i.port != nil &&
		i.ed != nil &&
		!i.busy &&
		!i.autoCompacting &&
		!i.sessionLoading &&
		!i.shellRunning &&
		len(i.portQueue) == 0 &&
		len(i.portPending) == 0 &&
		!i.confirmDialog.Active() &&
		!i.confirmChildActiveLocked()
}

// maybeRequestNextPromptLocked starts a prediction after a clean turn end
// when the UI is idle and the input is empty. The caller holds i.mu on the
// Run loop. Errors are ignored: suggestions are best effort.
func (i *Interactive) maybeRequestNextPromptLocked(end *core.EvTurnEnd) {
	i.invalidateNextPromptLocked()
	if i.nextPromptDismissPending {
		i.clearNextPromptGhostLocked()
	}
	if !nextPromptTurnEndedCleanly(end) || !i.nextPromptEligibleLocked() || !i.ed.IsEmpty() {
		return
	}
	parent := i.runCtx
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, nextPromptTimeout)
	i.nextPromptCancel = cancel
	version := i.nextPromptVersion
	port := i.port
	finished := i.nextPromptFinished
	go func() {
		defer cancel()
		if finished != nil {
			defer finished()
		}
		text, err := port.PredictNextPrompt(ctx)
		// A cancelled request never posts, even if the port still answered:
		// select would otherwise pick randomly between the send and Done.
		if err != nil || text == "" || ctx.Err() != nil {
			return
		}
		apply := func() { i.applyNextPrompt(version, text) }
		select {
		case i.loopCalls <- apply:
		case <-ctx.Done():
		}
	}()
}

// applyNextPrompt stores text when it still belongs to the current request
// and the UI is still eligible. The editor hides it while input is non-empty.
// Run loop only.
func (i *Interactive) applyNextPrompt(version uint64, text string) {
	i.mu.Lock()
	if version != i.nextPromptVersion {
		i.mu.Unlock()
		return
	}
	ok := i.nextPromptEligibleLocked()
	i.invalidateNextPromptLocked()
	if ok {
		i.ed.SetGhost(text)
	}
	i.mu.Unlock()
	if ok {
		i.invalidate()
	}
}

func isNextPromptAcceptKey(k tui.Key) bool {
	return k.Kind == tui.KeyTab && !k.Ctrl && !k.Alt && !k.Super && !k.Shift
}

// handleNextPromptKey lets the main input accept (Tab) or dismiss (Escape)
// a shown ghost. It reports whether it consumed the key. Run loop only.
func (i *Interactive) handleNextPromptKey(k tui.Key) bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.nextPromptDismissPending {
		i.clearNextPromptGhostLocked()
		return false
	}
	// Ghost() is empty once text is typed, so slash and @ popups, which
	// need typed text, always keep Tab.
	if i.sessionLoading || i.ed == nil || i.ed.Ghost() == "" {
		return false
	}
	switch {
	case isNextPromptAcceptKey(k):
		i.ed.AcceptGhost()
	case isUnmodifiedEscape(k):
		i.dismissNextPromptLocked()
		i.doubleEscape.Reset()
	default:
		return false
	}
	i.invalidate()
	return true
}

// nextPromptGhostStyle renders the ghost in the theme's muted color.
func nextPromptGhostStyle(th tui.Theme) func(string) string {
	return func(s string) string { return th.FGColor(th.Muted, s) }
}
