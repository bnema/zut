package modes

import (
	"strings"
	"time"

	"github.com/bnema/zut/packages/tui"
)

// Status notices render in the slot directly above the input. Both kinds
// are transient, observed by the renderer the first time it sees a new
// message:
//
//   - An OK status draws solid for statusFlashSolid, muted until
//     statusFlashTotal, then clears. Progress messages (statusIsSticky) and
//     prompts awaiting input stay until their owner replaces them.
//   - An error draws solid for statusErrorSolid, then muted until the next
//     user key clears it, so an error is never lost while the user looks
//     away.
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

func (i *Interactive) observeErrorLocked(now time.Time) {
	if i.statusErr == i.statusErrMsg {
		return
	}
	i.statusErrMsg = i.statusErr
	i.statusErrAt = now
	if i.statusErr != "" {
		time.AfterFunc(statusErrorSolid, i.invalidate)
	}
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

// statusErrorFadedLocked reports whether the current error is past its solid
// phase. Caller holds i.mu.
func (i *Interactive) statusErrorFadedLocked(now time.Time) bool {
	return i.statusErr != "" && i.statusErr == i.statusErrMsg && now.Sub(i.statusErrAt) >= statusErrorSolid
}

// dismissFadedErrorLocked clears a muted error. Key handling calls it before
// dispatch, so an error raised by the key itself stays visible. Caller holds
// i.mu.
func (i *Interactive) dismissFadedErrorLocked(now time.Time) bool {
	if !i.statusErrorFadedLocked(now) {
		return false
	}
	// The notice slot only showed the start of a long error; keep the full
	// text in the notes area (cleared like other notes) once it leaves.
	if tui.NoticeOverflows(tui.Notice{Kind: tui.NoticeError, Text: i.statusErr}, i.lastCols()) {
		i.extNotes = append(i.extNotes, renderReloadErrors(i.cfg.Theme, []string{tui.SanitizePlainText(i.statusErr)}, i.lastCols())...)
	}
	i.statusErr, i.statusErrMsg = "", ""
	return true
}

// noticeLinesLocked renders the notice slot: the OK status, then the error
// closest to the input. Caller holds i.mu.
func (i *Interactive) noticeLinesLocked(now time.Time, cols int) []string {
	th := i.cfg.Theme
	var out []string
	if i.statusOK != "" {
		out = append(out, tui.RenderNotice(th, tui.Notice{Kind: tui.NoticeOK, Text: i.statusOK, Faded: i.statusFlashFadedLocked(now)}, cols)...)
	}
	if i.statusErr != "" {
		out = append(out, tui.RenderNotice(th, tui.Notice{Kind: tui.NoticeError, Text: i.statusErr, Faded: i.statusErrorFadedLocked(now)}, cols)...)
	}
	return out
}
