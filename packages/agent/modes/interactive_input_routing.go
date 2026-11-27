package modes

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	sessionpkg "github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/tui"
)

func (i *Interactive) armCtrlCExit() {
	i.mu.Lock()
	i.lastCtrlC = time.Now()
	i.mu.Unlock()
}
func (i *Interactive) ctrlCExitArmed() bool {
	i.mu.Lock()
	t := i.lastCtrlC
	i.mu.Unlock()
	return !t.IsZero() && time.Since(t) <= ctrlCExitWindow
}
func (i *Interactive) clearFileSuggestQuery() {
	val := i.ed.Value()
	if idx := strings.LastIndex(val, "@"); idx >= 0 {
		i.ed.SetValue(val[:idx+1])
	}
}
func (i *Interactive) setToolExpansion(expanded bool) {
	i.mu.Lock()
	i.view.ExpandAll = expanded
	i.requestRendererClear()
	i.mu.Unlock()
	i.invalidate()
}
func (i *Interactive) toggleToolExpansion() {
	i.mu.Lock()
	expanded := !i.view.ExpandAll
	i.mu.Unlock()
	i.setToolExpansion(expanded)
}
func (i *Interactive) toggleBtwToolExpansion() {
	i.btwDialog.ToggleToolExpansion()
	i.mu.Lock()
	i.requestRendererClear()
	i.mu.Unlock()
	i.invalidate()
}
func (i *Interactive) confirmChildActive() bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.confirmChildActiveLocked()
}
func (i *Interactive) confirmChildActiveLocked() bool {
	return len(i.helpBlock) > 0 ||
		len(i.extNotes) > 0 ||
		i.questionDialog.Active() ||
		i.deferredDialog.Active() ||
		i.dialog.Active() ||
		i.modelDialog.Active() ||
		i.llamaDialog.Active() ||
		i.rescueDialog.Active() ||
		i.finder.Active() ||
		i.finderResume.Active() ||
		i.searchReader.Active() ||
		i.residentSubagentsDialog.Active() ||
		i.residentChildSession != nil ||
		i.jumpDialog.Active() ||
		i.btwDialog.Active() ||
		i.skillsDialog.Active() ||
		i.changelogDialog.Active() ||
		i.logoutDialog.Active() ||
		i.telegramDialog.Active() ||
		i.settingsDialog.Active() ||
		i.sessionOpsDialog.Active() ||
		i.sessionTreeDialog.Active() ||
		i.timeline.Active() ||
		i.extPanel.Active()
}
func (i *Interactive) restoreConfirmFocus() {
	if !i.confirmDialog.Active() || i.confirmDialog.Focused() {
		return
	}
	if !i.ed.IsEmpty() || i.confirmChildActive() {
		return
	}
	i.confirmDialog.Focus()
	i.invalidate()
}
func (i *Interactive) handleKey(ctx context.Context, k tui.Key) (done bool) {
	i.flushNextPromptDismissal()
	defer i.restoreConfirmFocus()
	// A requested quit owns lifecycle completion; do not race it with detach
	// or a second close while persistence and child cleanup finish.
	i.mu.Lock()
	closing := i.quitClosing
	i.mu.Unlock()
	if closing {
		return false
	}

	if handled, quit := i.handleDaemonExitMenu(ctx, k); handled {
		return quit
	}

	var ok bool
	if k, ok = i.prepareInputKey(k); !ok {
		return false
	}
	if i.handleDictationKey(ctx, k) {
		return false
	}

	// Dialogs consume keys while open (except ctrl+c, which always closes them).

	if i.handleConfirmDialogKey(k) {
		return false
	}
	if handled, done := i.handleAuthModelDialogKey(ctx, k); handled {
		return done
	}
	if handled, done := i.handleFinderViewKey(ctx, k); handled {
		return done
	}
	if handled, done := i.handleResidentSubagentKey(ctx, k); handled {
		return done
	}
	if handled, done := i.handlePanelKey(ctx, k); handled {
		return done
	}

	if slot := quickModelShortcutSlot(k); slot > 0 {
		i.applyQuickModelShortcut(slot)
		return false
	}

	if i.handleNextPromptKey(k) {
		return false
	}

	// The first eligible bare Escape is deliberately left to the existing
	// Escape path (which clears idle input or cancels a turn). A second tap
	// within the gesture window only gets first refusal while the cheap,
	// local eligibility rules still hold. If a turn started, a message was
	// queued, or the input became ineligible between taps, reset the detector
	// and fall through so Escape retains its normal cancellation behavior.
	// Once those rules still hold, the full tree gate owns the second tap:
	// family/read failures are fail-closed but are nevertheless consumed so
	// they cannot fall through into ordinary editor handling.
	if isUnmodifiedEscape(k) {
		now := i.sessionTreeEscapeNow()
		i.mu.Lock()
		consumed := i.doubleEscape.Consume(now)
		i.mu.Unlock()
		if consumed {
			if i.canArmSessionTreeEscape() {
				i.openSessionTree()
				return false
			}
			i.mu.Lock()
			i.doubleEscape.Reset()
			i.mu.Unlock()
		} else if i.canArmSessionTreeEscape() {
			i.mu.Lock()
			i.doubleEscape.Arm(now)
			i.mu.Unlock()
		}
	}

	if handled, done := i.handleGlobalKey(ctx, k); handled {
		return done
	}

	// Note: we intentionally do NOT gate the editor on i.busy here.
	// Typing while the agent is working is supported — submitted
	// messages steer the active turn at its next safe boundary.
	// See the submit handler below.

	if k.Kind == tui.KeyEnter && (k.Alt || k.Shift) {
		i.ed.HandleKey(k)
		return false
	}

	// A tree checkout must finish before Enter can send to the new daemon session.
	if i.portMode.Load() && k.Kind == tui.KeyEnter {
		i.mu.Lock()
		loading := i.sessionLoading
		i.mu.Unlock()
		if loading {
			return false
		}
	}

	if handled, done := i.handleSlashSuggestKey(ctx, k); handled {
		return done
	}

	if handled, done := i.handleFileSuggestKey(ctx, k); handled {
		return done
	}

	// Tab cycles model profiles when no popup is open and the token is not
	// a path. Path-like tokens keep shell-style completion (paths win);
	// plain Tab on anything else moves to the next profile slot, stopping
	// on empty slots via the model picker like Ctrl+1..9. Shift-Tab moves
	// to the previous slot. Modified chords (ctrl/alt/super) are left alone.
	if k.Kind == tui.KeyShiftTab && !k.Ctrl && !k.Alt && !k.Super && !i.suggest.Active(i.ed.Value()) && !i.fileSuggest.Active(i.ed.Value()) {
		i.inputHistoryIndex = -1
		i.cycleModelProfile(-1)
		return false
	}
	if k.Kind == tui.KeyTab && !k.Ctrl && !k.Alt && !k.Super && !k.Shift && !i.suggest.Active(i.ed.Value()) && !i.fileSuggest.Active(i.ed.Value()) {
		if i.tryPathTabComplete() {
			return false
		}
		i.inputHistoryIndex = -1
		i.cycleModelProfile(+1)
		return false
	}

	if i.inputHistoryIndex >= 0 && k.Kind != tui.KeyUp && k.Kind != tui.KeyDown {
		i.inputHistoryIndex = -1
	}

	if k.Kind == tui.KeyEsc {
		i.clipboardImages = nil
	}
	if submit := i.ed.HandleKey(k); submit {
		return i.handleSubmit(ctx)
	}
	return false
}

func (i *Interactive) handleConfirmDialogKey(k tui.Key) (handled bool) {
	// Confirmation owns input by default. Pressing / deliberately moves
	// focus to the main editor without answering the pending request, so
	// slash commands and the dialogs they open can run first.
	if i.confirmDialog.Focused() {
		// Over a finder view the confirmation is what is shown; blurring it
		// would hide it behind that modal view and send "/" to an unseen
		// editor, so "/" is handled by the confirmation like any key there.
		if k.Kind == tui.KeyRune && k.Rune == '/' && !i.finderViewActive() {
			i.confirmDialog.Blur()
			i.ed.Insert("/")
			i.suggest.Reset()
			i.invalidate()
			return true
		}
		if k.Kind == tui.KeyCtrlO {
			if i.btwDialog != nil && i.btwDialog.Active() {
				i.toggleBtwToolExpansion()
			} else {
				i.toggleToolExpansion()
			}
			return true
		}
		i.confirmDialog.HandleKey(k)
		i.invalidate()
		return true
	}
	if i.confirmDialog.Active() && !i.confirmChildActive() && k.Kind == tui.KeyEsc {
		i.ed.Clear()
		i.suggest.Reset()
		i.fileSuggest.Reset()
		i.confirmDialog.Focus()
		i.invalidate()
		return true
	}
	if i.questionDialog.Active() && !i.confirmDialog.Active() {
		i.questionDialog.HandleKey(k)
		i.invalidate()
		return true
	}
	if i.deferredDialog.Active() && !i.confirmDialog.Active() {
		i.deferredDialog.HandleKey(k)
		i.invalidate()
		return true
	}
	return false
}

func (i *Interactive) handleAuthModelDialogKey(ctx context.Context, k tui.Key) (handled, done bool) {
	i.mu.Lock()
	loginActive := i.dialog.Active()
	var loginAction loginDialogAction
	if loginActive {
		if k.Kind == tui.KeyCtrlC {
			i.dialog.Close()
			loginAction.Close = true
		} else {
			loginAction = i.dialog.HandleKey(k)
		}
	}
	i.mu.Unlock()
	if loginActive {
		act := loginAction
		if act.Close && i.cfg.AuthManager != nil {
			i.cfg.AuthManager.CancelOAuth()
		}
		if act.StartAPIKey {
			i.startAPIKeyFlow(act.Provider)
		}
		if act.StartOAuth {
			i.startOAuthFlow(act.Provider)
		}
		if act.StartManual {
			i.startManualOAuthFlow(act.Provider)
		}
		if act.SubmitCode != "" {
			i.submitManualOAuthCode(act.SubmitCode)
		}
		if act.SaveLlama {
			i.saveLlamaCPPLogin(act.LlamaURL, act.LlamaAPIKey)
		}
		if act.CopyURL {
			i.copyLoginURL(ctx)
		}
		return true, false
	}
	if i.modelDialog.Active() {
		// The renderer reads the dialog under i.mu; the actions below
		// take it themselves.
		i.mu.Lock()
		if k.Kind == tui.KeyCtrlC {
			i.modelDialog.Close()
			i.mu.Unlock()
			i.quickModelAssign = 0
			i.quickModelActivate = false
			return true, false
		}
		act := i.modelDialog.HandleKey(k)
		i.mu.Unlock()
		if act.Close {
			i.quickModelAssign = 0
			i.quickModelActivate = false
		}
		if act.ReasoningChanged && i.quickModelAssign == 0 {
			i.applyReasoningSetting(act.Reasoning)
		}
		if act.Select {
			if i.quickModelAssign > 0 {
				i.applyQuickModelSelection(i.quickModelAssign, act.Provider, act.Model)
				i.quickModelAssign = 0
			} else {
				i.applyModelSelection(act.Provider, act.Model)
			}
		}
		return true, false
	}
	if i.llamaDialog.Active() {
		i.llamaDialog.HandleKey(k)
		i.invalidate()
		return true, false
	}
	i.mu.Lock()
	if i.rescueDialog.Active() {
		if k.Kind == tui.KeyCtrlC {
			i.rescueDialog.Close()
			i.mu.Unlock()
			i.invalidate()
			return true, false
		}
		i.rescueDialog.HandleKey(k)
		i.mu.Unlock()
		i.invalidate()
		return true, false
	}
	i.mu.Unlock()
	return false, false
}

func (i *Interactive) handleFinderViewKey(ctx context.Context, k tui.Key) (handled, done bool) {
	i.mu.Lock()
	resumeActive := i.finderResume.Active()
	finderActive := i.finder.Active()
	readerActive := i.searchReader.Active()
	i.mu.Unlock()
	// Same order as redraw: keys go to the view that is shown.
	if resumeActive {
		i.handleFinderResumeKey(k)
		return true, false
	}
	if readerActive {
		i.handleSearchReaderKey(k)
		return true, false
	}
	if finderActive {
		i.handleFinderKey(ctx, k)
		return true, false
	}
	return false, false
}

func (i *Interactive) handleResidentSubagentKey(ctx context.Context, k tui.Key) (handled, done bool) {
	i.mu.Lock()
	residentDialog := i.residentSubagentsDialog
	residentDialogActive := residentDialog != nil && residentDialog.Active()
	residentSession := i.residentChildSession
	i.mu.Unlock()
	if residentDialogActive {
		if k.Kind == tui.KeyCtrlC || k.Kind == tui.KeyEsc {
			i.mu.Lock()
			if i.residentSubagentsDialog == residentDialog {
				residentDialog.Close()
			}
			i.mu.Unlock()
			i.invalidate()
			return true, false
		}
		i.mu.Lock()
		childID := residentDialog.HandleKey(k)
		i.mu.Unlock()
		if childID != "" {
			i.openResidentChildSession(childID)
		}
		i.invalidate()
		return true, false
	}
	if residentSession != nil {
		switch k.Kind {
		case tui.KeyCtrlC, tui.KeyEsc:
			i.mu.Lock()
			if i.residentChildSession == residentSession {
				i.residentChildSession = nil
			}
			i.mu.Unlock()
			residentSession.Close()
			i.setResidentChildMouseReporting(false)
		case tui.KeyPageUp:
			residentSession.Scroll(10)
		case tui.KeyPageDown:
			residentSession.Scroll(-10)
		case tui.KeyUp:
			if !residentSession.HandleNavigation(k) {
				residentSession.Scroll(1)
			}
		case tui.KeyDown:
			if !residentSession.HandleNavigation(k) {
				residentSession.Scroll(-1)
			}
		case tui.KeyMouseWheelUp:
			residentSession.Scroll(1)
		case tui.KeyMouseWheelDown:
			residentSession.Scroll(-1)
		default:
			session := residentSession
			i.mu.Lock()
			port := i.port
			i.mu.Unlock()
			if prompt, submit := session.HandleKey(k); submit {
				go func() {
					err := errors.New("resident subagents require an attached session")
					if port != nil {
						err = port.ResidentAction(ctx, sessionpkg.ResidentCommand{Op: "resume", ChildID: session.childID, Prompt: prompt})
					}
					session.FinishSubmission(err)
					i.invalidate()
				}()
			}
		}
		i.invalidate()
		return true, false
	}
	return false, false
}

func (i *Interactive) handlePanelKey(ctx context.Context, k tui.Key) (handled, done bool) {
	if i.logoutDialog.Active() {
		if k.Kind == tui.KeyCtrlC {
			i.logoutDialog.Close()
			i.invalidate()
			return true, false
		}
		act := i.logoutDialog.HandleKey(k)
		if act.Select {
			i.doLogout(act.Target)
		}
		i.invalidate()
		return true, false
	}
	if i.telegramDialog.Active() {
		if k.Kind == tui.KeyCtrlC {
			i.telegramDialog.Close()
			i.invalidate()
			return true, false
		}
		act := i.telegramDialog.HandleKey(k)
		if act.Select {
			i.doTelegram(act.Action)
		}
		i.invalidate()
		return true, false
	}
	if i.settingsDialog.Active() {
		if k.Kind == tui.KeyCtrlC {
			i.settingsDialog.Close()
			i.invalidate()
			return true, false
		}
		act := i.settingsDialog.HandleKey(k)
		if act.ModelShortcutSlot > 0 {
			i.openQuickModelPicker(act.ModelShortcutSlot)
		}
		if act.Toggle {
			i.applySettingChange(act)
		}
		i.invalidate()
		return true, false
	}
	if i.timeline.Active() {
		i.handleTimelineKey(k)
		return true, false
	}
	if i.sessionOpsDialog.Active() {
		if k.Kind == tui.KeyCtrlC {
			i.sessionOpsDialog.Close()
			i.invalidate()
			return true, false
		}
		act := i.sessionOpsDialog.HandleKey(k)
		if act.Select {
			i.doSessionOp(act.Action, "")
		}
		i.invalidate()
		return true, false
	}
	if i.sessionTreeDialog.Active() {
		if k.Kind == tui.KeyCtrlC {
			i.sessionTreeDialog.Close()
			i.invalidate()
			return true, false
		}
		act := i.sessionTreeDialog.HandleKey(k)
		if act.Select {
			if act.Target.Role != "" || act.Target.SourcePath != "" || act.Target.IsBoundary() || act.Target.UserDraft != "" {
				i.applySessionTreeTarget(act.Target, act.TurnNo)
			} else {
				// Keep package embedders that still return the scalar action
				// source-compatible while the dialog migrates to Target.
				i.applySessionTreeMessageSelection(act.Path, act.MessageIdx, act.TurnNo, act.Role, act.Prompt)
			}
		}
		i.invalidate()
		return true, false
	}
	if i.extPanel.Active() {
		if k.Kind == tui.KeyCtrlC || k.Kind == tui.KeyEsc {
			if i.cfg.Extensions != nil {
				_ = i.cfg.Extensions.SendPanelClose(i.extPanel.ext, i.extPanel.id)
			}
			i.extPanel.Close()
			i.invalidate()
			return true, false
		}
		if i.cfg.Extensions != nil {
			_ = i.cfg.Extensions.SendPanelKey(i.extPanel.ext, i.extPanel.id, panelKeyName(k), panelKeyText(k))
		}
		return true, false
	}
	if i.jumpDialog.Active() {
		if k.Kind == tui.KeyCtrlC {
			i.jumpDialog.Close()
			i.pendingFork = false
			return true, false
		}
		act := i.jumpDialog.HandleKey(k)
		if act.Select {
			if i.pendingFork {
				i.applyForkSelection(act.MessageIdx)
			} else {
				i.applyJumpSelection(act.MessageIdx, act.TurnNo)
			}
		}
		// If the user dismissed the dialog without selecting, also
		// clear the pending-fork flag so a later plain /jump isn't
		// hijacked.
		if act.Close {
			i.pendingFork = false
		}
		return true, false
	}
	if i.btwDialog.Active() {
		if k.Kind == tui.KeyCtrlC {
			i.btwDialog.Close()
			i.invalidate()
			return true, false
		}
		if k.Kind == tui.KeyCtrlO {
			i.toggleBtwToolExpansion()
			return true, false
		}
		i.btwDialog.HandleKey(k, i.invalidate)
		return true, false
	}
	if i.skillsDialog.Active() {
		if k.Kind == tui.KeyCtrlC {
			i.skillsDialog.Close()
			i.invalidate()
			return true, false
		}
		if i.handleSkillPinKey(k) {
			i.invalidate()
			return true, false
		}
		i.skillsDialog.HandleKey(k)
		i.invalidate()
		return true, false
	}
	if i.changelogDialog.Active() {
		if closed := i.changelogDialog.HandleKey(k); closed {
			// User dismissed; let the parent persist the
			// LastChangelogShown marker via the close callback.
			if i.cfg.OnChangelogDismiss != nil {
				i.cfg.OnChangelogDismiss()
			}
		}
		i.invalidate()
		return true, false
	}
	return false, false
}

func (i *Interactive) handleGlobalKey(ctx context.Context, k tui.Key) (handled, done bool) {
	// Global keys.
	switch k.Kind {
	case tui.KeyCtrlC:
		// Child dialogs have already had the opportunity to consume Ctrl+C.
		// Preserve idle editor clearing before offering daemon lifecycle choices.
		portClear := i.port != nil && !i.busy && i.ed.IsEmpty() && i.portHasUserQueued()
		if portClear && !i.ctrlCExitArmed() && i.portClearUnsupportedGen != i.sessionGen+1 {
			i.portClearQueuedUser(ctx)
			i.armCtrlCExit()
			return true, false
		}
		if i.port != nil && (i.busy || portClear || (i.ed.IsEmpty() && len(i.queued) == 0 && (i.agent == nil || i.agent.QueuedMessageCount() == 0))) {
			i.mu.Lock()
			i.daemonExitMenu = true
			i.statusOK, i.statusErr = daemonExitPrompt, ""
			i.mu.Unlock()
			return true, false
		}
		i.mu.Lock()
		loadingSession := i.sessionLoading && !i.ordinaryPortSwitch
		i.mu.Unlock()
		if loadingSession {
			if i.port != nil {
				return true, i.portDetach()
			}
			i.markCtrlCExit()
			return true, true
		}
		// While busy: do NOT cancel the turn. ctrl+c during a
		// running turn is almost always reflex muscle memory
		// ("be quiet" in a shell) rather than a deliberate
		// decision to kill a multi-minute model call that's
		// already cost tokens. Use esc to interrupt a turn; use
		// a deliberate double-ctrl+c to exit zut entirely. First
		// press arms the exit hint, second press within
		// ctrlCExitWindow quits.
		if i.busy {
			if i.ctrlCExitArmed() {
				if i.port != nil {
					return true, i.portDetach()
				}
				i.markCtrlCExit()
				return true, true
			}
			i.mu.Lock()
			i.statusOK = "press ctrl+c again to exit, esc to cancel the turn"
			i.statusErr = ""
			i.mu.Unlock()
			i.armCtrlCExit()
			return true, false
		}
		// Idle: first press clears the editor (and any queued
		// follow-up messages); a second press within ctrlCExitWindow
		// exits. With both an empty editor and no queue the first
		// press still just arms — require a deliberate double-tap.
		hadInput := !i.ed.IsEmpty()
		if hadInput {
			i.ed.Clear()
			i.clipboardImages = nil
			i.suggest.Reset()
			i.mu.Lock()
			i.statusOK = "input cleared"
			i.statusErr = ""
			i.mu.Unlock()
			i.armCtrlCExit()
			return true, false
		}
		if i.ctrlCExitArmed() {
			if i.port != nil {
				return true, i.portDetach()
			}
			i.markCtrlCExit()
			return true, true
		}
		i.mu.Lock()
		i.statusOK = "press ctrl+c again to exit"
		i.statusErr = ""
		i.mu.Unlock()
		i.armCtrlCExit()
		return true, false
	case tui.KeyEsc:
		// Esc interrupts a running turn — but only when nothing
		// else on screen wants to consume the key first. The slash
		// popup has its own Esc behaviour (close + clear editor),
		// and transient overlays like the /help block and extension
		// notes should dismiss on Esc before we even consider the
		// turn. Without these guards, a casual Esc press after
		// running /help on a busy turn rips the turn away.
		if i.suggest.Active(i.ed.Value()) || i.fileSuggest.Active(i.ed.Value()) {
			break
		}
		i.mu.Lock()
		hadHelp := len(i.helpBlock) > 0
		hadNotes := len(i.extNotes) > 0
		if hadHelp {
			i.helpBlock = nil
		}
		if hadNotes {
			i.extNotes = nil
		}
		i.mu.Unlock()
		if hadHelp || hadNotes {
			i.invalidate()
			return true, false
		}
		if i.port != nil {
			if i.portRunning() {
				i.portSlideBackQueued(ctx, true)
				return true, false
			}
			break
		}
		i.mu.Lock()
		busyCancel := i.busy && i.cancelTurn != nil
		cancelTurn := i.cancelTurn
		var restoreQueued core.QueuedMessage
		var hasRestoreQueued bool
		if busyCancel {
			// Keep the most recently queued follow-up as an editable draft
			// instead of losing it with the cancelled turn's stale queue.
			restoreQueued, hasRestoreQueued = i.popQueuedUserMessageLocked()
		}
		i.mu.Unlock()
		if busyCancel {
			if hasRestoreQueued {
				i.restoreQueuedMessageToEditor(restoreQueued)
			}
			cancelTurn()
			// If a confirm dialog is pending, refuse it so the agent
			// goroutine unblocks and the context cancellation can
			// actually take effect.
			i.confirmDialog.CancelAll("turn cancelled")
			return true, false
		}
	case tui.KeyCtrlD:
		if i.ed.IsEmpty() && !i.busy {
			if i.port != nil {
				return true, i.portDetach()
			}
			return true, true
		}
	case tui.KeyCtrlL:
		i.requestRendererClear()
		i.invalidate()
		return true, false
	case tui.KeyPasteClipboard:
		i.pasteClipboard(ctx)
		return true, false
	case tui.KeyCtrlO:
		i.toggleToolExpansion()
		return true, false
	case tui.KeyCtrlF:
		i.openFinderShortcut(ctx)
		return true, false
	case tui.KeyCtrlR:
		i.cycleReasoningSetting()
		return true, false
	case tui.KeyPageUp:
		i.scrollBy(+i.chatPage())
		return true, false
	case tui.KeyPageDown:
		i.scrollBy(-i.chatPage())
		return true, false
	case tui.KeyUp:
		// Alt/Option+Up: pop the most recently queued ("sliding in")
		// user message (never host evidence) so the user can edit and
		// resend it. Repeated presses keep peeling messages off the
		// tail of the queue; each press *replaces* the editor
		// contents (we don't append/push). When the queue is empty
		// the keypress falls through to the normal scroll behavior.
		if k.Alt {
			if i.port != nil {
				if i.portRecall != nil && i.portRecall.gen == i.sessionGen {
					i.portSlideBackQueued(ctx, false)
					return true, false
				}
				i.mu.Lock()
				hasQueued := false
				for _, q := range i.portQueue {
					if !q.Input.HostEvent {
						hasQueued = true
						break
					}
				}
				i.mu.Unlock()
				if hasQueued {
					i.portSlideBackQueued(ctx, false)
					return true, false
				}
			}
			if i.port == nil {
				i.mu.Lock()
				message, ok := i.popQueuedUserMessageLocked()
				i.mu.Unlock()
				if ok && i.restoreQueuedMessageToEditor(message) {
					i.invalidate()
					return true, false
				}
			}
		}
		// In multi-line / wrapped input, Up first moves inside the editor.
		// At the editor's top edge, plain Up can browse input history when
		// history browsing is safe/active; otherwise it falls back to chat
		// scrolling, preserving the old single-line scroll behavior.
		if !i.suggest.Active(i.ed.Value()) && !i.fileSuggest.Active(i.ed.Value()) {
			if i.ed.MoveVertical(-1) {
				i.invalidate()
				return true, false
			}
			if !k.Alt && i.handleInputHistoryKey(k) {
				return true, false
			}
			i.scrollBy(+3)
			return true, false
		}
	case tui.KeyDown:
		if !i.suggest.Active(i.ed.Value()) && !i.fileSuggest.Active(i.ed.Value()) {
			if i.ed.MoveVertical(+1) {
				i.invalidate()
				return true, false
			}
			if !k.Alt && i.inputHistoryIndex < 0 && i.hasResidentSubagents() {
				i.runResidentSubagents(ctx, nil)
				return true, false
			}
			if !k.Alt && i.handleInputHistoryKey(k) {
				return true, false
			}
			if i.scrollOffset > 0 {
				i.scrollBy(-3)
			}
			return true, false
		}
	}
	return false, false
}

func (i *Interactive) handleSlashSuggestKey(ctx context.Context, k tui.Key) (handled, done bool) {
	// Slash suggestions: intercept up/down/tab/enter when the popup is visible.
	if i.suggest.Active(i.ed.Value()) {
		switch k.Kind {
		case tui.KeyUp:
			i.suggest.Up()
			return true, false
		case tui.KeyDown:
			i.suggest.Down()
			return true, false
		case tui.KeyPageUp:
			i.suggest.PageUp()
			return true, false
		case tui.KeyPageDown:
			i.suggest.PageDown()
			return true, false
		case tui.KeyTab:
			if name := i.suggest.Selection(i.ed.Value()); name != "" {
				i.ed.SetValue(name)
				i.suggest.Reset()
			}
			return true, false
		case tui.KeyEnter:
			// Enter on an ambiguous or partial slash prefix: complete to the
			// currently highlighted command and run it. That way typing
			// "/lo" + enter picks whichever of /login or /logout is selected
			// in the popup instead of submitting "/lo" as unknown. Also
			// clear the editor so the command doesn't linger after the
			// dialog opens/closes.
			if name := i.suggest.Selection(i.ed.Value()); name != "" {
				i.clearNextPromptSuggestion()
				i.ed.Clear()
				i.suggest.Reset()
				return true, i.runSlash(ctx, name)
			}
		case tui.KeyEsc:
			i.ed.Clear()
			i.suggest.Reset()
			return true, false
		}
	}
	return false, false
}

func (i *Interactive) handleFileSuggestKey(ctx context.Context, k tui.Key) (handled, done bool) {
	// File suggestions: intercept up/down/tab/enter when the @-popup is visible.
	if i.fileSuggest.Active(i.ed.Value()) {
		switch k.Kind {
		case tui.KeyUp:
			i.fileSuggest.Up()
			return true, false
		case tui.KeyDown:
			i.fileSuggest.Down()
			return true, false
		case tui.KeyRight:
			// Open selected directory. The filter the user typed picked
			// that directory at the current level; once we descend it no
			// longer applies to the directory's contents, so clear it.
			// Otherwise typing "@eda" then right would re-filter inside
			// eda/ by "eda" and show nothing.
			if i.fileSuggest.Right() {
				i.clearFileSuggestQuery()
			}
			return true, false
		case tui.KeyLeft:
			// Go back to parent directory. Clear the filter for the same
			// reason as Right: it was scoped to the level we just left.
			if i.fileSuggest.Left() {
				i.clearFileSuggestQuery()
			}
			return true, false
		case tui.KeyEnter:
			if entry, ok := i.fileSuggest.SelectedEntry(i.ed.Value()); ok {
				var chip string
				if entry.isDir {
					chip = "[dir:" + entry.rel + "/]"
				} else {
					chip = "[file:" + entry.rel + "]"
				}
				val := i.ed.Value()
				if idx := strings.LastIndex(val, "@"); idx >= 0 {
					val = val[:idx]
				}
				i.ed.SetValue(val + chip + " ")
				i.fileSuggest.Reset()
			}
			return true, false
		case tui.KeyEsc:
			val := i.ed.Value()
			if idx := strings.LastIndex(val, "@"); idx >= 0 {
				i.ed.SetValue(val[:idx])
			}
			i.fileSuggest.Reset()
			return true, false
		}
	}
	return false, false
}

func (i *Interactive) handleSubmit(ctx context.Context) (done bool) {
	// SubmitValue() expands any [pasted text #N +L lines]
	// placeholders back into their bodies; the raw Value()
	// is only what the user sees on screen.
	text := strings.TrimRight(i.ed.SubmitValue(), "\n")
	// Expand [file:name] and [dir:name/] chips to full paths.
	text = expandFileChips(text, i.cfg.CWD)
	text, images := preparePromptWithClipboardImages(text, i.clipboardImages)
	if text == "" && len(images) == 0 {
		return false
	}
	clearSubmittedInput := func() {
		i.clearNextPromptSuggestion()
		i.clipboardImages = nil
		i.ed.Clear()
		i.inputHistoryIndex = -1
		i.suggest.Reset()
		i.fileSuggest.Reset()
	}

	// Shell escapes and slash commands are text-only. An image-bearing
	// draft remains a normal provider prompt instead of silently dropping
	// its attachments.
	if len(images) == 0 {
		if cmd, ok := shellEscapeCommand(text); ok {
			clearSubmittedInput()
			i.startShellEscape(ctx, cmd)
			return false
		}
	}

	if len(images) == 0 && looksLikeSlashCommand(text) {
		clearSubmittedInput()
		head := text
		rest := ""
		if idx := strings.IndexAny(text, " \t"); idx >= 0 {
			head = text[:idx]
			rest = strings.TrimSpace(text[idx:])
		}
		if !isKnownSlashCommand(text) {
			// Try extensions before giving up. Extensions register
			// commands by bare name (no leading slash); strip it here.
			extName := strings.TrimPrefix(head, "/")
			if i.cfg.Extensions != nil && i.cfg.Extensions.HasCommand(extName) {
				go i.invokeExtensionCommand(ctx, extName, rest)
				return false
			}
			i.mu.Lock()
			i.statusErr = "unknown command " + head + " — type /help to see the list"
			i.statusOK = ""
			i.mu.Unlock()
			return false
		}
		// Slash commands run regardless of busy state. Commands that
		// would mutate the transcript or replace the agent (/clear,
		// /compact, /logout, /login, /model, /fork, /session fork)
		// cancel the active turn
		// first and wait for the goroutine to wind down so they don't
		// race with a streaming response. Safe commands (/help,
		// /jump, /find, /jail, /unjail, /exit) run immediately
		// without disturbing the active turn.
		if slashCommandCancelsTurn(text) {
			i.cancelAndWaitForIdle()
		}
		return i.runSlash(ctx, text)
	}

	clearSubmittedInput()
	i.portSubmit(ctx, text, images)
	return false
}

func (i *Interactive) pasteClipboard(ctx context.Context) {
	image, ok, _ := tui.ReadClipboardImage(ctx)
	if ok {
		i.mu.Lock()
		marker := fmt.Sprintf("[clipboard image #%d]", len(i.clipboardImages)+1)
		i.clipboardImages = append(i.clipboardImages, clipboardImageAttachment{
			Marker: marker,
			Image:  provider.ImageBlock{MimeType: image.MimeType, Data: image.Data},
		})
		i.ed.Insert(marker + " ")
		i.statusOK = ""
		i.statusErr = ""
		i.mu.Unlock()
		return
	}
	key, pastedText, err := resolveClipboardText(tui.Key{Kind: tui.KeyPasteClipboard}, tui.ReadClipboardText)
	i.mu.Lock()
	defer i.mu.Unlock()
	if err != nil {
		i.statusErr = "clipboard paste failed: " + err.Error()
		i.statusOK = ""
		return
	}
	if pastedText {
		i.ed.HandleKey(key)
		i.statusErr = ""
		i.statusOK = ""
		return
	}
	i.statusErr = "clipboard does not contain text or an image"
	i.statusOK = ""
}
func (i *Interactive) handleInputHistoryKey(k tui.Key) bool {
	if k.Kind != tui.KeyUp && k.Kind != tui.KeyDown {
		return false
	}
	// Do not steal normal vertical cursor movement. History browsing can only
	// start from an empty editor; once active, Up/Down keep walking
	// the ring so repeated presses work even though the editor now
	// contains the selected historical prompt.
	if i.inputHistoryIndex < 0 && !i.ed.IsEmpty() {
		return false
	}
	hist := i.inputHistory()
	if len(hist) == 0 {
		return false
	}

	if i.inputHistoryIndex < 0 {
		// Start just after the newest item so Up lands on the most
		// recent user prompt. A lone Down from an empty editor is not
		// history navigation; let the caller fall through to normal UI
		// behavior instead.
		if k.Kind != tui.KeyUp {
			return false
		}
		i.inputHistoryIndex = len(hist)
	}

	switch k.Kind {
	case tui.KeyUp:
		if i.inputHistoryIndex > 0 {
			i.inputHistoryIndex--
		}
	case tui.KeyDown:
		if i.inputHistoryIndex < len(hist) {
			i.inputHistoryIndex++
		}
	}

	if i.inputHistoryIndex >= len(hist) {
		i.ed.Clear()
	} else {
		i.ed.SetValue(hist[i.inputHistoryIndex])
	}
	return true
}
func (i *Interactive) inputHistory() []string {
	i.mu.Lock()
	msgs, _, ok := i.portTranscriptLocked()
	expanded, original := i.skillPins.expanded, i.skillPins.original
	i.mu.Unlock()
	if !ok {
		return nil
	}
	hist := make([]string, 0, len(msgs))
	for _, m := range msgs {
		if !isForkableUserMessage(m) {
			continue
		}
		text := userMessageText(m)
		if expanded != "" && text == expanded {
			text = original
		}
		if strings.TrimSpace(text) == "" {
			continue
		}
		hist = append(hist, text)
	}
	return hist
}
func userMessageText(m provider.Message) string {
	var sb strings.Builder
	for _, c := range m.Content {
		if tb, ok := c.(provider.TextBlock); ok {
			if sb.Len() > 0 {
				sb.WriteByte('\n')
			}
			sb.WriteString(tb.Text)
		}
	}
	return sb.String()
}
