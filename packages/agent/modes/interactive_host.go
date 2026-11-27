package modes

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/bnema/zut/packages/agent/extproto"
	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
)

// extensionCommandTimeout bounds invoke_extension_command: the daemon waits up
// to 30s for the extension, plus a margin for the round trip.
const extensionCommandTimeout = 35 * time.Second

// routeExtensionCommand handles a slash command that is not built in. With a
// session catalog, unknown names fail locally without an RPC; without one
// (older daemon, or none registered) the session decides. unknown is the
// caller's status line for an unknown command.
func (i *Interactive) routeExtensionCommand(head, args, unknown string) {
	name := strings.TrimPrefix(head, "/")
	i.mu.Lock()
	catalog := i.portInfo.ExtensionCommands
	i.mu.Unlock()
	if catalog != nil && !hasExtensionCommand(catalog, name) {
		i.ReportError(errors.New(unknown))
		return
	}
	parent := i.runCtx
	if parent == nil {
		parent = context.Background()
	}
	go func() {
		port := i.SessionPort()
		if port == nil {
			i.ReportError(fmt.Errorf("extension /%s: no session attached", name))
			return
		}
		ctx, cancel := context.WithTimeout(parent, extensionCommandTimeout)
		defer cancel()
		err := port.InvokeExtensionCommand(ctx, name, args)
		switch {
		case err == nil:
		case catalog == nil && unknownExtensionCommandErr(err):
			i.ReportError(errors.New(unknown))
		default:
			i.ReportError(fmt.Errorf("extension /%s: %w", name, err))
		}
	}()
}

func hasExtensionCommand(catalog []session.ExtensionCommand, name string) bool {
	for _, c := range catalog {
		if strings.EqualFold(c.Name, name) {
			return true
		}
	}
	return false
}

// unknownExtensionCommandErr reports the session's refusals for a name no
// extension registered (see session.Controller.InvokeExtensionCommand).
func unknownExtensionCommandErr(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "unknown extension command") || strings.Contains(msg, "extensions unavailable")
}

// sendPanelInput forwards a focused-panel key, or a panel_close, through the
// session. Sends are chained so keys reach the extension in typing order.
// A failed close still closes the panel locally and reports the error.
func (i *Interactive) sendPanelInput(ext, id string, key extproto.PanelKeyFromHost) {
	closing := key.Type == "panel_close"
	port := i.SessionPort()
	if port == nil {
		if closing {
			i.ClosePanel(ext, id)
		}
		return
	}
	parent := i.runCtx
	if parent == nil {
		parent = context.Background()
	}
	i.mu.Lock()
	prev := i.panelInputTail
	done := make(chan struct{})
	i.panelInputTail = done
	i.mu.Unlock()
	go func() {
		defer close(done)
		if prev != nil {
			select {
			case <-prev:
			case <-parent.Done():
				return
			}
		}
		ctx, cancel := context.WithTimeout(parent, i.sessionCallTimeout())
		defer cancel()
		err := port.ExtensionPanelInput(ctx, ext, id, key)
		if err == nil {
			return
		}
		err = fmt.Errorf("extension panel %s: %w", ext, err)
		if !closing {
			i.ReportError(err)
			return
		}
		closeLocally := func() {
			i.ClosePanel(ext, id)
			i.restoreConfirmFocus()
			i.ReportError(err)
		}
		select {
		case i.loopCalls <- closeLocally:
		default:
			i.ClosePanel(ext, id)
			i.ReportError(err)
		}
	}()
}

func (i *Interactive) appendExtensionNote(extName, msg, level string) {
	if msg == "" {
		return
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	color := i.cfg.Theme.Muted
	switch level {
	case "warn":
		color = i.cfg.Theme.Warning
	case "error":
		color = i.cfg.Theme.Error
	case "success":
		color = i.cfg.Theme.Tool
	}
	prefix := i.cfg.Theme.FGColor(i.cfg.Theme.Accent, "["+extName+"] ")
	for _, line := range strings.Split(msg, "\n") {
		i.statusOK = "" // clear any stale ok
		i.statusErr = ""
		i.extNotes = append(i.extNotes, prefix+i.cfg.Theme.FGColor(color, line))
	}
	// Extension slash commands complete asynchronously. If their result is
	// displayed while confirmation is waiting, keep Esc assigned to the note
	// until it is dismissed rather than letting it answer the tool call.
	i.confirmDialog.Blur()
}
func (i *Interactive) SetSubagentSessionScope(_ string) {
	i.invalidate()
}
func (i *Interactive) SubmitSlash(text string) {
	i.mu.Lock()
	i.doubleEscape.Reset()
	i.mu.Unlock()
	text = strings.TrimSpace(text)
	if !strings.HasPrefix(text, "/") {
		return
	}
	i.requestNextPromptDismissal()
	if slashCommandCancelsTurn(text) {
		i.cancelAndWaitForIdle()
	}
	i.runSlash(i.runCtx, text)
	i.invalidate()
}
func (i *Interactive) SubmitOrQueue(text string, images []provider.ImageBlock) {
	i.submitOrQueue(text, images, true)
}

func (i *Interactive) submitOrQueue(text string, images []provider.ImageBlock, userInput bool) {
	i.submitOrQueueMessage(core.QueuedMessage{Text: text, Images: images}, userInput)
}
func (i *Interactive) submitOrQueueMessage(message core.QueuedMessage, userInput bool) {
	if cmd, ok := shellEscapeCommand(message.Text); ok {
		i.startShellEscape(i.runCtx, cmd)
		return
	}
	origin := session.InputOriginResident
	if userInput {
		origin = session.InputOriginUser
	}
	i.portSubmitInput(i.runCtx, session.Input{Text: message.Text, Images: message.Images, HostEvent: message.HostEvent, Mode: session.SubmitModeAuto, Origin: origin})
}

// popQueuedUserMessageLocked leaves host reports queued for the agent.
// The caller must hold i.mu, as with the queue's enqueue and teardown paths.
func (i *Interactive) popQueuedUserMessageLocked() (core.QueuedMessage, bool) {
	for index := len(i.queued) - 1; index >= 0; index-- {
		if i.queued[index].HostEvent {
			continue
		}
		message := i.queued[index]
		copy(i.queued[index:], i.queued[index+1:])
		i.queued[len(i.queued)-1] = core.QueuedMessage{}
		i.queued = i.queued[:len(i.queued)-1]
		return message, true
	}
	return core.QueuedMessage{}, false
}

func (i *Interactive) ChangelogVersion() string {
	if i.changelogDialog != nil {
		return i.changelogDialog.version
	}
	return ""
}
func (i *Interactive) CancelTurn() {
	i.mu.Lock()
	cancel := i.cancelTurn
	i.mu.Unlock()
	if cancel != nil {
		cancel()
		i.confirmDialog.CancelAll("turn cancelled")
	}
}

// Insert is the extension host hook. It may be called from any goroutine,
// so the edit is applied on the Run loop. The HostHooks contract has no
// error return; a full queue is reported in the status line instead.
func (i *Interactive) Insert(text string) {
	if err := i.queueEditorInsert(text); err != nil {
		i.ReportError(fmt.Errorf("extension insert: %w", err))
	}
}

// loopCallsCap bounds pending off-loop editor mutations.
const loopCallsCap = 32

// errLoopCallsFull is returned when the Run loop has too many pending calls.
var errLoopCallsFull = errors.New("input loop busy, insert dropped")

// queueEditorInsert schedules text to be inserted at the cursor by the Run
// loop, which owns i.ed. It never blocks.
func (i *Interactive) queueEditorInsert(text string) error {
	select {
	case i.loopCalls <- func() {
		i.ed.Insert(text)
		i.invalidate()
	}:
		return nil
	default:
		return errLoopCallsFull
	}
}
func (i *Interactive) Display(extName, text string) {
	i.appendExtensionNote(extName, text, "info")
	i.invalidate()
}
func (i *Interactive) ReportError(err error) {
	if err == nil {
		return
	}
	i.mu.Lock()
	i.statusOK = ""
	i.statusErr = err.Error()
	i.mu.Unlock()
	i.invalidate()
}
func (i *Interactive) SetStatus(extName, key, level, text string) {
	if strings.TrimSpace(extName) == "" || strings.TrimSpace(key) == "" {
		return
	}
	i.mu.Lock()
	if i.extStatuses == nil {
		i.extStatuses = map[string]map[string]extensionStatus{}
	}
	if strings.TrimSpace(text) == "" {
		if items := i.extStatuses[extName]; items != nil {
			delete(items, key)
			if len(items) == 0 {
				delete(i.extStatuses, extName)
			}
		}
	} else {
		if i.extStatuses[extName] == nil {
			i.extStatuses[extName] = map[string]extensionStatus{}
		}
		i.extStatuses[extName][key] = extensionStatus{Level: level, Text: text}
	}
	i.mu.Unlock()
	i.invalidate()
}
func (i *Interactive) SetWidget(extName, id, position, title string, lines []string) {
	if strings.TrimSpace(extName) == "" || strings.TrimSpace(id) == "" {
		return
	}
	position = extproto.NormalizeWidgetPosition(position)
	i.mu.Lock()
	if i.extWidgets == nil {
		i.extWidgets = map[string]map[string]extensionWidget{}
	}
	if i.extWidgets[extName] == nil {
		i.extWidgets[extName] = map[string]extensionWidget{}
	}
	i.extWidgets[extName][id] = extensionWidget{
		Position: position,
		Title:    title,
		Lines:    append([]string(nil), lines...),
	}
	i.mu.Unlock()
	i.invalidate()
}
func (i *Interactive) ClearWidget(extName, id string) {
	i.mu.Lock()
	if items := i.extWidgets[extName]; items != nil {
		delete(items, id)
		if len(items) == 0 {
			delete(i.extWidgets, extName)
		}
	}
	i.mu.Unlock()
	i.invalidate()
}
func (i *Interactive) ClearExtensionChrome(extName string) {
	if strings.TrimSpace(extName) == "" {
		return
	}
	marker := "[" + extName + "] "
	i.mu.Lock()
	changed := false
	if _, ok := i.extStatuses[extName]; ok {
		delete(i.extStatuses, extName)
		changed = true
	}
	if _, ok := i.extWidgets[extName]; ok {
		delete(i.extWidgets, extName)
		changed = true
	}
	if len(i.extNotes) > 0 {
		kept := i.extNotes[:0:0]
		for _, line := range i.extNotes {
			if strings.Contains(line, marker) {
				changed = true
				continue
			}
			kept = append(kept, line)
		}
		i.extNotes = kept
	}
	if i.extPanel != nil && i.extPanel.Active() && i.extPanel.ext == extName {
		i.extPanel.Close()
		changed = true
	}
	i.mu.Unlock()
	if changed {
		i.invalidate()
	}
}
func (i *Interactive) OpenPanel(extName string, spec extproto.PanelSpec) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.extPanel.Open(extName, spec.ID, spec.Title, spec.Lines, spec.Footer)
	i.confirmDialog.Blur()
	i.invalidate()
}
func (i *Interactive) UpdatePanel(extName, panelID, title string, lines []string, footer string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.extPanel.Active() && i.extPanel.ext == extName && i.extPanel.id == panelID {
		i.extPanel.Update(title, lines, footer)
		i.invalidate()
	}
}
func (i *Interactive) ClosePanel(extName, panelID string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.extPanel.Active() && i.extPanel.ext == extName && i.extPanel.id == panelID {
		i.extPanel.Close()
		i.invalidate()
	}
}
