package modes

import (
	"strings"
	"time"

	"github.com/bnema/zut/packages/tui"
)

// Status notices render in the slot directly above the input. Both kinds
// are transient:
//
//   - An OK status, stamped the first time the renderer observes it, draws
//     solid for statusFlashSolid, muted until statusFlashTotal, then clears.
//     Progress messages (statusIsSticky) and prompts awaiting input stay
//     until their owner replaces them.
//   - An error starts its clock the first time it is painted unobscured
//     (a floating pane can cover the slot). It draws solid for
//     statusErrorSolid, then muted until the next key clears it, so an error
//     is never dismissed before the user could see it.
//
// A newer message restarts its cycle; timers only touch the message they
// stamped.
const (
	statusFlashSolid = 2500 * time.Millisecond
	statusFlashTotal = 4 * time.Second
	statusErrorSolid = 8 * time.Second
)

// noticeNow is the notice lifecycle clock; tests inject i.clock.
func (i *Interactive) noticeNow() time.Time {
	if i.clock != nil {
		return i.clock()
	}
	return time.Now()
}

// statusIsSticky reports whether msg describes ongoing work and must not
// expire on its own.
func statusIsSticky(msg string) bool {
	return strings.HasSuffix(msg, "…") || strings.HasSuffix(msg, "...") ||
		msg == "Refreshing models"
}

// statusAwaitingInputLocked reports whether the OK line is an instruction for
// a prompt that is still waiting for the user (exit menu, profile picker), so
// it must stay visible. Caller holds i.mu.
func (i *Interactive) statusAwaitingInputLocked() bool {
	return i.daemonExitMenu ||
		(strings.HasPrefix(i.statusOK, profilePickerPromptPrefix) && i.modelDialog.Active())
}

// observeStatusLocked stamps newly set OK and error statuses and schedules
// their fade (and, for OK, the clear). A status held by a waiting prompt
// starts its cycle once the prompt closes. Caller holds i.mu.
func (i *Interactive) observeStatusLocked(now time.Time) {
	i.observeErrorLocked(now)
	held := i.statusAwaitingInputLocked()
	if i.statusOK == i.statusFlashMsg && held == i.statusFlashHeld {
		return
	}
	i.statusFlashMsg = i.statusOK
	i.statusFlashAt = now
	i.statusFlashSeq++
	i.statusFlashHeld = held
	if held || i.statusOK == "" || statusIsSticky(i.statusOK) {
		return
	}
	seq := i.statusFlashSeq
	time.AfterFunc(statusFlashSolid, i.invalidate)
	time.AfterFunc(statusFlashTotal, func() {
		if i.clearFlashStatus(seq) {
			i.invalidate()
		}
	})
}

// observeErrorLocked resets the error clock when the error text changes.
// A replaced or cleared error whose notice was capped keeps its full text in
// the chat. The clock itself starts in markErrorShownLocked. Caller holds
// i.mu.
func (i *Interactive) observeErrorLocked(time.Time) {
	if i.statusErr == i.statusErrMsg {
		return
	}
	if i.statusErrMsg != "" && i.statusErrOverflow {
		i.retainedErrors = append(i.retainedErrors, i.statusErrMsg)
	}
	i.statusErrMsg = i.statusErr
	i.statusErrAt = time.Time{}
	i.statusErrOverflow = false
}

// markErrorShownLocked records that the current error was painted in the
// notice slot, unobscured, at now. The first paint starts the solid phase
// and schedules the repaint that mutes it. Caller holds i.mu.
func (i *Interactive) markErrorShownLocked(now time.Time, overflow bool) {
	if i.statusErr == "" || i.statusErr != i.statusErrMsg {
		return
	}
	i.statusErrOverflow = i.statusErrOverflow || overflow
	if !i.statusErrAt.IsZero() {
		return
	}
	i.statusErrAt = now
	time.AfterFunc(statusErrorSolid, i.invalidate)
}

// clearFlashStatus clears the status if it is still the one stamped as seq.
func (i *Interactive) clearFlashStatus(seq uint64) bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.statusFlashSeq != seq || i.statusOK != i.statusFlashMsg {
		return false
	}
	i.statusOK, i.statusFlashMsg = "", ""
	return true
}

// statusFlashFadedLocked reports whether the current OK status is past its
// solid phase and should render muted. Caller holds i.mu.
func (i *Interactive) statusFlashFadedLocked(now time.Time) bool {
	return i.statusOK != "" && i.statusOK == i.statusFlashMsg && !i.statusFlashHeld &&
		!statusIsSticky(i.statusOK) && now.Sub(i.statusFlashAt) >= statusFlashSolid
}

// statusErrorFadedLocked reports whether the current error has been shown
// for its whole solid phase. Caller holds i.mu.
func (i *Interactive) statusErrorFadedLocked(now time.Time) bool {
	return i.statusErr != "" && i.statusErr == i.statusErrMsg && !i.statusErrAt.IsZero() &&
		now.Sub(i.statusErrAt) >= statusErrorSolid
}

// dismissFadedErrorLocked clears a muted error. Key handling calls it before
// dispatch, so an error raised by the key itself stays visible. An error
// whose notice was capped keeps its full text in the chat. Caller holds
// i.mu.
func (i *Interactive) dismissFadedErrorLocked(now time.Time) bool {
	if !i.statusErrorFadedLocked(now) {
		return false
	}
	if i.statusErrOverflow {
		i.retainedErrors = append(i.retainedErrors, i.statusErr)
	}
	i.statusErr, i.statusErrMsg, i.statusErrOverflow = "", "", false
	i.statusErrAt = time.Time{}
	return true
}

// resetSessionNoticesLocked drops every notice and chat note that belongs to
// the previous session, so none of them is archived into the next one.
// Caller holds i.mu.
func (i *Interactive) resetSessionNoticesLocked() {
	i.extNotes, i.retainedErrors, i.shownErrors = nil, nil, nil
	i.statusErr, i.statusOK = "", ""
	i.statusErrMsg, i.statusErrOverflow = "", false
	i.statusErrAt = time.Time{}
}

// isNoticeDismissKey reports whether k is a user key that dismisses a faded
// error notice.
func isNoticeDismissKey(k tui.Key) bool {
	switch k.Kind {
	case tui.KeyMouseWheelUp, tui.KeyMouseWheelDown, tui.KeyUnknown:
		return false
	}
	return true
}

// noticeLinesLocked lays out the notice slot: the OK status, then the error
// closest to the input. errOverflow reports a capped error. Caller holds
// i.mu.
func (i *Interactive) noticeLinesLocked(now time.Time, cols int) (lines []string, errOverflow bool) {
	th := i.cfg.Theme
	if i.statusOK != "" {
		rows, _ := tui.LayoutNotice(th, tui.Notice{Kind: tui.NoticeOK, Text: i.statusOK, Faded: i.statusFlashFadedLocked(now)}, cols)
		lines = append(lines, rows...)
	}
	if i.statusErr != "" {
		var rows []string
		rows, errOverflow = tui.LayoutNotice(th, tui.Notice{Kind: tui.NoticeError, Text: i.statusErr, Faded: i.statusErrorFadedLocked(now)}, cols)
		lines = append(lines, rows...)
	}
	return lines, errOverflow
}

// errorOverflowsLocked reports whether the current error needs its full text
// in the chat: it was capped when shown, or would be at cols. Caller holds
// i.mu.
func (i *Interactive) errorOverflowsLocked(cols int) bool {
	if i.statusErr == "" {
		return false
	}
	if i.statusErr == i.statusErrMsg && i.statusErrOverflow {
		return true
	}
	_, overflow := tui.LayoutNotice(i.cfg.Theme, tui.Notice{Kind: tui.NoticeError, Text: i.statusErr}, cols)
	return overflow
}
