package modes

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
)

// Submit sends user input to the attached session (or runs a local shell escape).
func (i *Interactive) Submit(text string) {
	if cmd, ok := shellEscapeCommand(text); ok {
		i.startShellEscape(i.runCtx, cmd)
		return
	}
	parent := i.runCtx
	if parent == nil {
		parent = context.Background()
	}
	i.portSubmit(parent, text, nil)
}

// submitStartupPre runs zutfile entry.pre like a typed submit, except that a
// prompt does not consume pinned skills: they stay pending for the user.
func (i *Interactive) submitStartupPre(text string) {
	if cmd, ok := shellEscapeCommand(text); ok {
		i.startShellEscape(i.runCtx, cmd)
		return
	}
	parent := i.runCtx
	if parent == nil {
		parent = context.Background()
	}
	i.portSubmitGenerated(parent, text)
}

// completeStartupPre applies deferred InitialInput after entry.pre finishes.
// When AutoSubmitInitial was set, the deferred prompt is submitted; otherwise
// it only pre-fills the editor (CLI-supplied prompts).
func (i *Interactive) completeStartupPre() {
	i.mu.Lock()
	if !i.awaitingStartupPre {
		i.mu.Unlock()
		return
	}
	i.awaitingStartupPre = false
	deferred := i.deferredInitialInput
	auto := i.autoSubmitDeferred
	i.deferredInitialInput = ""
	i.autoSubmitDeferred = false
	onDone := i.cfg.OnStartupPreDone
	i.mu.Unlock()
	if onDone != nil {
		onDone()
	}
	i.startupPreDone <- startupPreResult{deferred: deferred, autoSubmit: auto}
	i.invalidate()
}

// applyStartupPreResult runs on the TUI event loop so the editor remains
// single-threaded. Input entered while resources were reloading wins over the
// deferred prefill rather than being overwritten.
func (i *Interactive) applyStartupPreResult(result startupPreResult) {
	// entry.pre may have added or removed skills.
	i.mu.Lock()
	i.dropSkillListLocked()
	i.mu.Unlock()
	if result.deferred == "" {
		return
	}
	if result.autoSubmit {
		i.clearNextPromptSuggestion()
		i.Submit(result.deferred)
		return
	}
	if i.ed.IsEmpty() {
		i.ed.SetValue(result.deferred)
	}
}

// portRunning reports whether the attached session has cancellable work.
func (i *Interactive) portRunning() bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.portInfo.Run == session.RunStateRunning || i.portInfo.Run == session.RunStateCompacting
}

// portSubmit sends a user prompt to the session port without blocking the
// render loop. The resulting transcript arrives through session events.
func (i *Interactive) portSubmit(ctx context.Context, text string, images []provider.ImageBlock) {
	i.portSubmitInput(ctx, session.Input{Text: text, Images: images, Mode: session.SubmitModeAuto, Origin: session.InputOriginUser})
}

// portSubmitGenerated submits a client-generated prompt (/study, an extension
// prompt action, zutfile entry.pre) that must not consume pinned skills.
func (i *Interactive) portSubmitGenerated(ctx context.Context, text string) {
	i.portSubmitInput(ctx, session.Input{Text: text, Mode: session.SubmitModeAuto, Origin: session.InputOriginUser, NoSkillPins: true})
}

func (i *Interactive) portSubmitInput(ctx context.Context, in session.Input) {
	i.mu.Lock()
	i.requestNextPromptDismissalLocked()
	i.recordPinnedDraftLocked(in)
	i.mu.Unlock()
	i.invalidate()
	port := i.SessionPort()
	if port == nil {
		i.ReportError(errors.New("submit: no session attached"))
		return
	}
	go func() {
		if ctx == nil {
			ctx = context.Background()
		}
		callCtx, cancel := context.WithTimeout(ctx, i.sessionCallTimeout())
		defer cancel()
		if err := port.Submit(callCtx, in); err != nil {
			i.ReportError(fmt.Errorf("submit: %w", err))
		}
	}()
}

// portHasUserQueued reports whether the attached session queue holds user input.
func (i *Interactive) portHasUserQueued() bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	for _, q := range i.portQueue {
		if !q.Input.HostEvent {
			return true
		}
	}
	return false
}

// portClearQueuedUser is the port-mode Ctrl+C queue clear. Host events stay
// queued in the session; the QueueEvent it publishes refreshes portQueue.
// An older daemon gets a status hint
// and is remembered for this session so later presses reach the exit menu.
func (i *Interactive) portClearQueuedUser(ctx context.Context) {
	port := i.SessionPort()
	gen := i.sessionGen
	if ctx == nil {
		ctx = context.Background()
	}
	go func() {
		callCtx, cancel := context.WithTimeout(ctx, i.sessionCallTimeout())
		err := port.ClearQueuedUser(callCtx)
		cancel()
		select {
		case i.loopCalls <- func() {
			if gen != i.sessionGen {
				return
			}
			i.mu.Lock()
			switch {
			case err == nil:
				i.statusOK, i.statusErr = "queue cleared", ""
			case errors.Is(err, session.ErrUnknownRequest):
				i.portClearUnsupportedGen = gen + 1
				i.statusOK, i.statusErr = "", "daemon too old to clear the queue; run \"zut daemon restart\""
			default:
				i.statusOK, i.statusErr = "", fmt.Sprintf("clear queue: %v", err)
			}
			i.mu.Unlock()
			i.invalidate()
		}:
		case <-ctx.Done():
		}
	}()
}

type portRecallOperation struct {
	gen            uint64
	port           session.Port
	abortRequested bool
}

// portSlideBackQueued runs on the input loop. The worker retrieves before
// aborting, and all editor changes are applied by the loop for this session only.
func (i *Interactive) portSlideBackQueued(ctx context.Context, abort bool) {
	if op := i.portRecall; op != nil && op.gen == i.sessionGen {
		if abort {
			op.abortRequested = true
		}
		return
	}
	op := &portRecallOperation{gen: i.sessionGen, port: i.SessionPort(), abortRequested: abort}
	i.portRecall = op
	text := i.ed.Value()
	images := slices.Clone(i.clipboardImages)
	if ctx == nil {
		ctx = context.Background()
	}
	go func() {
		callCtx, cancel := context.WithTimeout(ctx, i.sessionCallTimeout())
		in, err := op.port.SlideBackQueued(callCtx)
		cancel()
		select {
		case i.loopCalls <- func() {
			if op.gen == i.sessionGen && i.portRecall == op {
				if err != nil && !errors.Is(err, session.ErrUnknownRequest) {
					i.ReportError(fmt.Errorf("slide back queued: %w", err))
				}
				if err == nil && (in.Text != "" || len(in.Images) > 0) {
					message := core.QueuedMessage{Text: in.Text, Images: in.Images}
					if i.ed.Value() == text && reflect.DeepEqual(i.clipboardImages, images) {
						i.restoreQueuedMessageToEditor(message)
					} else {
						i.appendRecalledMessageToEditor(message)
					}
					i.invalidate()
				}
			}
			if op.abortRequested {
				go func() {
					callCtx, cancel := context.WithTimeout(ctx, i.sessionCallTimeout())
					defer cancel()
					if err := op.port.Abort(callCtx); err != nil {
						i.ReportError(fmt.Errorf("abort: %w", err))
					}
				}()
			}
			if i.portRecall == op {
				i.portRecall = nil
			}
		}:
		case <-ctx.Done():
		}
	}()
}

// appendRecalledMessageToEditor preserves current input and attachment markers.
func (i *Interactive) appendRecalledMessageToEditor(message core.QueuedMessage) {
	text := i.ed.Value()
	if text != "" {
		text += "\n"
	}
	text += message.Text
	for _, image := range message.Images {
		n := 1
		marker := fmt.Sprintf("[clipboard image #%d]", n)
		for strings.Contains(text, marker) {
			n++
			marker = fmt.Sprintf("[clipboard image #%d]", n)
		}
		if text != "" {
			text += " "
		}
		text += marker
		i.clipboardImages = append(i.clipboardImages, clipboardImageAttachment{Marker: marker, Image: image})
	}
	i.ed.SetValue(text)
	i.inputHistoryIndex = -1
}
