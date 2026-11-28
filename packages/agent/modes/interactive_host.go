package modes

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/bnema/zut/packages/agent/extproto"
)

// extensionCommandTimeout bounds invoke_extension_command: the daemon waits up
// to 30s for the extension, plus a margin for the round trip.
const extensionCommandTimeout = 35 * time.Second

// routeExtensionCommand dispatches against the session that received the
// slash, even if the user switches sessions before the worker starts.
func (i *Interactive) routeExtensionCommand(parent context.Context, head, args string) {
	name := strings.TrimPrefix(head, "/")
	i.mu.Lock()
	port, gen := i.port, i.sessionGen
	i.mu.Unlock()
	if port == nil {
		i.ReportError(fmt.Errorf("extension /%s: no session attached", name))
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(parent, extensionCommandTimeout)
		defer cancel()
		err := port.InvokeExtensionCommand(ctx, name, args)
		switch {
		case err == nil:
		case unknownExtensionCommandErr(err):
			i.reportSessionError(gen, fmt.Errorf("unknown command %s — type /help to see the list", head))
		default:
			i.reportSessionError(gen, fmt.Errorf("extension /%s: %w", name, err))
		}
	}()
}

func (i *Interactive) reportSessionError(gen uint64, err error) {
	i.mu.Lock()
	if i.sessionGen != gen {
		i.mu.Unlock()
		return
	}
	i.statusOK, i.statusErr = "", err.Error()
	i.mu.Unlock()
	i.invalidate()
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
			i.closePanel(ext, id)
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
			i.closePanel(ext, id)
			i.restoreConfirmFocus()
			i.ReportError(err)
		}
		select {
		case i.loopCalls <- closeLocally:
		default:
			i.closePanel(ext, id)
			i.ReportError(err)
		}
	}()
}

// loopCallsCap bounds pending off-loop UI work.
const loopCallsCap = 32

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
func (i *Interactive) closePanel(extName, panelID string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.extPanel.Active() && i.extPanel.ext == extName && i.extPanel.id == panelID {
		i.extPanel.Close()
		i.invalidate()
	}
}
