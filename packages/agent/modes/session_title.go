package modes

import (
	"context"

	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/tui"
)

func terminalTitleEnabled(enabled *bool) bool {
	return enabled == nil || *enabled
}

func (i *Interactive) writeTerminalTitleLocked(subject string) {
	if i.cfg.Terminal == nil {
		return
	}
	subject = core.NormalizeSessionTitle(subject)
	if subject != "" && !terminalTitleEnabled(i.cfg.TerminalTitleEnabled) {
		return
	}
	display := "zut"
	if subject != "" {
		display += ": " + subject
	}
	_, _ = i.cfg.Terminal.Write([]byte(tui.SetTitle(display)))
}

func (i *Interactive) setManualSessionTitle(title string) {
	title = core.NormalizeSessionTitle(title)
	if title == "" {
		return
	}
	if i.portMode.Load() {
		i.portSettingsCall("title", func(ctx context.Context, port session.Port) error {
			return port.SetTitle(ctx, title)
		})
		return
	}
	i.mu.Lock()
	i.sessionTitle = title
	i.writeTerminalTitleLocked(title)
	onChanged := i.cfg.OnSessionTitleChanged
	i.mu.Unlock()
	if onChanged != nil {
		onChanged(title)
	}
}

func (i *Interactive) markInteractiveStarted() {
	i.mu.Lock()
	i.interactiveStarted = true
	if i.sessionTitle != "" {
		i.writeTerminalTitleLocked(i.sessionTitle)
	}
	i.mu.Unlock()
}
