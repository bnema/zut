package modes

import (
	"context"
	"errors"

	"github.com/bnema/zut/packages/agent/modes/telegram"
	"github.com/bnema/zut/packages/agent/session"
)

func (i *Interactive) openTelegramDialog() {
	items := i.telegramMenuItems()
	if len(items) == 0 {
		i.mu.Lock()
		i.statusErr = "telegram not configured. run `zut telegram-bot setup` first."
		i.mu.Unlock()
		i.invalidate()
		return
	}
	i.telegramDialog.Open(items)
	i.invalidate()
}
func (i *Interactive) telegramMenuItems() []telegramItem {
	cfg, err := telegram.LoadConfig(i.cfg.ZutHome)
	if err != nil || cfg.BotToken == "" {
		return nil
	}
	// The daemon owns the bridge; its state is not mirrored locally.
	return []telegramItem{
		{label: "connect", action: "connect", hint: "mirror dms into this session (daemon)"},
		{label: "disconnect", action: "disconnect", hint: "stop mirroring"},
	}
}
func (i *Interactive) doTelegram(action string) {
	switch action {
	case "connect", "disconnect":
		i.portTelegramBridge(action == "connect")
	default:
		i.mu.Lock()
		i.statusErr = "unknown telegram action: " + action + " (use connect or disconnect)"
		i.mu.Unlock()
		i.invalidate()
	}
}

// portTelegramBridge toggles the daemon-hosted bridge for the attached
// session off the render loop.
func (i *Interactive) portTelegramBridge(on bool) {
	label := "telegram disconnect"
	if on {
		label = "telegram connect"
	}
	client := i.SessionClient()
	id := i.SessionID()
	i.portSettingsCall(label, func(ctx context.Context, _ session.Port) error {
		if client == nil {
			return errors.New("no session client")
		}
		st, err := client.TelegramBridge(ctx, string(id), on)
		if err != nil {
			return err
		}
		msg := "telegram disconnected"
		if st.Active {
			msg = "telegram connected"
			if st.Username != "" {
				msg += " as @" + st.Username
			}
			if st.PairedUserID == 0 {
				msg += " — send /start to the bot from your phone to claim it"
			}
		}
		i.mu.Lock()
		i.statusOK = msg
		i.statusErr = ""
		i.mu.Unlock()
		i.invalidate()
		return nil
	})
}
