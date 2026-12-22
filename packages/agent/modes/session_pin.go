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
	store, err := sessionpins.Open(i.sessionsRoot())
	if err != nil {
		return nil
	}
	return store
}

// removeSessionPins removes pins for item.Key and every managed version.
// Missing or otherwise unmanaged version files are skipped so a deleted old
// version cannot prevent unpinning the current session. The first real store
// error is returned.
func (i *Interactive) removeSessionPins(ctx context.Context, store *sessionpins.Store, item finderItem) error {
	paths := item.Versions
	if item.Key != "" {
		paths = append([]string{item.Key}, paths...)
	}
	for _, path := range paths {
		if _, err := core.ManagedSessionMeta(ctx, i.sessionsRoot(), path); err != nil {
			continue
		}
		if err := store.Remove(ctx, path); err != nil {
			return err
		}
	}
	return nil
}

// runPinCommand handles /pin [reason] for the current session:
//   - not pinned: pin it, with the optional reason;
//   - pinned, no reason: unpin it;
//   - pinned, with a reason: replace the reason.
func (i *Interactive) runPinCommand(ctx context.Context, args string) {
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
	if !core.SessionListable(ctx, i.sessionsRoot(), path) {
		i.setFinderStatusErr("pin: this session is not listed in /find")
		return
	}
	pins, err := store.Load()
	if err != nil {
		i.setFinderStatusErr("pin: " + err.Error())
		return
	}
	item := finderItem{Key: path}
	// Without the other versions, /pin still works on this one.
	if versions, err := core.ManagedSessionVersions(ctx, i.sessionsRoot(), path); err == nil {
		for _, version := range versions {
			if finderLiveKey(version) != finderLiveKey(path) {
				item.Versions = append(item.Versions, version)
			}
		}
	}
	reason := sessionpins.NormalizeReason(args)
	_, _, pinned := finderItemPin(item, pins)
	switch {
	case pinned && reason == "":
		if err := i.removeSessionPins(ctx, store, item); err != nil {
			i.setFinderStatusErr("unpin: " + err.Error())
			return
		}
		i.setFinderStatusOK("session unpinned")
	case pinned:
		// A reason belongs to the current path. Remove stale version pins so
		// an older reason cannot win the next family-pin lookup.
		if err := i.removeSessionPins(ctx, store, finderItem{Versions: item.Versions}); err != nil {
			i.setFinderStatusErr("pin: " + err.Error())
			return
		}
		if _, err := store.Set(ctx, path, reason); err != nil {
			i.setFinderStatusErr("pin: " + err.Error())
			return
		}
		i.setFinderStatusOK("pin reason updated: " + reason)
	default:
		if _, err := store.Set(ctx, path, reason); err != nil {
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
	verb := "pin"
	if !pin {
		verb = "unpin"
	}
	if _, err := core.ManagedSessionMeta(ctx, i.sessionsRoot(), item.Key); err != nil {
		i.setFinderStatusErr("finder: refusing to " + verb + " " + friendlyPath(item.Key) + ": " + err.Error())
		return
	}
	store := i.sessionPins()
	if store == nil {
		i.setFinderStatusErr(verb + ": sessions are disabled")
		return
	}
	reason = sessionpins.NormalizeReason(reason)
	var err error
	if pin {
		_, err = store.Set(ctx, item.Key, reason)
	} else {
		err = i.removeSessionPins(ctx, store, item)
	}
	if err != nil {
		i.setFinderStatusErr(verb + ": " + err.Error())
		return
	}
	i.mu.Lock()
	var act finderAction
	if i.finder != nil {
		i.finder.SetItemPin(item, pin, reason)
		act = i.finder.Refresh()
	}
	i.mu.Unlock()
	i.setFinderStatusOK(verb + "ned session: " + finderPinSubject(item))
	i.dispatchFinderSearch(ctx, act, 0)
}

// forgetSessionPin drops a deleted session's pin. Failures are ignored:
// pins are joined against existing sessions, and the next write prunes them.
func (i *Interactive) forgetSessionPin(ctx context.Context, path string) {
	if store := i.sessionPins(); store != nil {
		_ = store.Remove(ctx, path)
	}
}

func finderPinSubject(item finderItem) string {
	if title := strings.TrimSpace(item.Title); title != "" {
		return title
	}
	return friendlyPath(item.Key)
}
