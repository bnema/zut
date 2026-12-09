package modes

import (
	"context"
	"os"
	"strings"

	"github.com/bnema/zut/packages/agent/internal/sessionpins"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/tui"
)

// glyphs returns the symbol set for the configured glyph mode and $TERM.
func (i *Interactive) glyphs() tui.GlyphSet {
	return tui.ResolveGlyphs(i.cfg.Glyphs, os.Getenv("TERM"))
}

// sessionPins returns the pins store of the active session namespace, or
// nil when sessions are disabled.
func (i *Interactive) sessionPins() *sessionpins.Store {
	root := i.sessionsRoot()
	if strings.TrimSpace(root) == "" {
		return nil
	}
	return sessionpins.Open(root)
}

// runPinCommand handles /pin [reason] for the current session:
//   - not pinned: pin it, with the optional reason;
//   - pinned, no reason: unpin it;
//   - pinned, with a reason: replace the reason.
func (i *Interactive) runPinCommand(args string) {
	store := i.sessionPins()
	path := i.currentSessionPath()
	if store == nil || path == "" {
		i.setFinderStatusErr("pin: this session is not saved")
		return
	}
	if _, err := os.Stat(path); err != nil {
		i.setFinderStatusErr("pin: the session is saved after its first message; send one first")
		return
	}
	pins, err := store.Load()
	if err != nil {
		i.setFinderStatusErr("pin: " + err.Error())
		return
	}
	reason := sessionpins.NormalizeReason(args)
	_, pinned := pins[sessionpins.Key(path)]
	switch {
	case pinned && reason == "":
		if err := store.Remove(path); err != nil {
			i.setFinderStatusErr("unpin: " + err.Error())
			return
		}
		i.setFinderStatusOK("session unpinned")
	case pinned:
		if _, err := store.Set(path, reason); err != nil {
			i.setFinderStatusErr("pin: " + err.Error())
			return
		}
		i.setFinderStatusOK("pin reason updated: " + reason)
	default:
		if _, err := store.Set(path, reason); err != nil {
			i.setFinderStatusErr("pin: " + err.Error())
			return
		}
		msg := "session pinned"
		if reason != "" {
			msg += ": " + reason
		}
		i.setFinderStatusOK(msg)
	}
}

// finderSetPin pins (with reason) or unpins item's session from the
// Finder and refreshes the list so pinned sessions move to the top. Pins
// live outside session files, so running sessions can be pinned too.
func (i *Interactive) finderSetPin(ctx context.Context, item finderItem, pin bool, reason string) {
	if _, err := core.ManagedSessionMeta(ctx, i.sessionsRoot(), item.Key); err != nil {
		i.setFinderStatusErr("finder: refusing to pin " + friendlyPath(item.Key) + ": " + err.Error())
		return
	}
	store := i.sessionPins()
	if store == nil {
		i.setFinderStatusErr("pin: sessions are disabled")
		return
	}
	reason = sessionpins.NormalizeReason(reason)
	var err error
	if pin {
		_, err = store.Set(item.Key, reason)
	} else {
		err = store.Remove(item.Key)
	}
	if err != nil {
		verb := "pin: "
		if !pin {
			verb = "unpin: "
		}
		i.setFinderStatusErr(verb + err.Error())
		return
	}
	i.mu.Lock()
	var act finderAction
	if i.finder != nil {
		i.finder.SetItemPin(item.Key, pin, reason)
		act = i.finder.Refresh()
	}
	i.mu.Unlock()
	if pin {
		i.setFinderStatusOK("pinned session: " + finderPinSubject(item))
	} else {
		i.setFinderStatusOK("unpinned session: " + finderPinSubject(item))
	}
	i.dispatchFinderSearch(ctx, act, 0)
}

// forgetSessionPin drops a deleted session's pin. Failures are ignored:
// readers skip pins whose file is gone and the next write prunes them.
func (i *Interactive) forgetSessionPin(path string) {
	if store := i.sessionPins(); store != nil {
		_ = store.Remove(path)
	}
}

func finderPinSubject(item finderItem) string {
	if title := strings.TrimSpace(item.Title); title != "" {
		return title
	}
	return friendlyPath(item.Key)
}
