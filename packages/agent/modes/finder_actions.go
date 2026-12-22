package modes

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/mattn/go-runewidth"

	"github.com/bnema/zut/packages/agent/internal/sessionindex"
	"github.com/bnema/zut/packages/agent/internal/sessionpins"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/tui"
)

// startRename opens the inline rename field for the selected item,
// prefilled with its title.
func (m *finderModel) startRename() {
	item, ok := m.selected()
	if !ok {
		return
	}
	m.mode = finderModeRename
	m.renameKey = item.Key
	m.rename = []rune(core.NormalizeSessionTitle(item.Title))
}

// togglePin unpins the selected session right away, or opens the reason
// field to pin it.
func (m *finderModel) togglePin() finderAction {
	item, ok := m.selected()
	if !ok {
		return finderAction{}
	}
	if item.Pinned {
		return finderAction{Kind: finderActionUnpin, Item: item}
	}
	m.mode = finderModePin
	m.renameKey = item.Key
	m.rename = nil
	return finderAction{}
}

// handleRenameKey edits the rename or pin reason field. Enter returns a
// Rename or Pin action for the item the edit started on; esc and ctrl+c
// cancel.
func (m *finderModel) handleRenameKey(k tui.Key) finderAction {
	switch k.Kind {
	case tui.KeyEsc, tui.KeyCtrlC:
		m.mode, m.rename, m.renameKey = finderModeList, nil, ""
	case tui.KeyEnter:
		if k.Alt {
			break // alt+enter is the preview key, not a save
		}
		kind := finderActionRename
		if m.mode == finderModePin {
			kind = finderActionPin
		}
		title, key := string(m.rename), m.renameKey
		m.mode, m.rename, m.renameKey = finderModeList, nil, ""
		if idx := finderIndexForKey(m.items, key); idx >= 0 {
			return finderAction{Kind: kind, Item: m.items[idx], Title: title}
		}
		m.err = "session is no longer listed; nothing was saved"
	case tui.KeyBackspace:
		if n := len(m.rename); n > 0 {
			m.rename = m.rename[:n-1]
		}
	case tui.KeyCtrlU:
		m.rename = nil
	case tui.KeyCtrlW:
		end := len(m.rename)
		for end > 0 && unicode.IsSpace(m.rename[end-1]) {
			end--
		}
		for end > 0 && !unicode.IsSpace(m.rename[end-1]) {
			end--
		}
		m.rename = m.rename[:end]
	case tui.KeyPaste:
		m.rename = append(m.rename, pickerPasteRunes(k.Paste)...)
	case tui.KeyRune:
		if !k.Ctrl && !k.Alt && unicode.IsPrint(k.Rune) {
			m.rename = append(m.rename, k.Rune)
		}
	}
	if m.mode == finderModePin && len(m.rename) > sessionpins.MaxReasonRunes {
		m.rename = m.rename[:sessionpins.MaxReasonRunes]
	}
	return finderAction{}
}

const (
	finderRenameHelp = " · enter save · esc cancel"
	finderPinHelp    = " · enter pin (reason optional) · esc cancel"
)

// renderRename draws the rename or pin reason field in w cells, keeping
// the end of the text (where the caret is) visible. It returns the caret
// column.
func (m *finderModel) renderRename(th tui.Theme, w int) (string, int) {
	prompt := " rename: "
	help := finderRenameHelp
	if m.mode == finderModePin {
		prompt, help = " pin reason: ", finderPinHelp
	}
	text := string(m.rename)
	room := w - runewidth.StringWidth(prompt)
	if runewidth.StringWidth(text)+1+runewidth.StringWidth(help) > room {
		help = ""
	}
	field := max(room-runewidth.StringWidth(help)-1, 0)
	runes := m.rename
	for len(runes) > 0 && runewidth.StringWidth(string(runes)) > field {
		runes = runes[1:]
	}
	text = string(runes)
	caret := runewidth.StringWidth(prompt) + runewidth.StringWidth(text)
	pad := max(room-runewidth.StringWidth(text)-runewidth.StringWidth(help), 0)
	line := th.FGColor(th.Accent, prompt) + text + th.FGColor(th.Muted, help) + strings.Repeat(" ", pad)
	return line, caret
}

// RemoveItem drops the rows of keys (the files of one session) from the
// results, keeps the cursor on the neighbouring row, and hides keys from later
// results until ClearOverlay.
func (m *finderModel) RemoveItem(keys ...string) {
	if m.deleted == nil {
		m.deleted = map[string]bool{}
	}
	m.overlaySeq++
	selected := ""
	if item, ok := m.selected(); ok {
		selected = item.Key
	}
	for _, key := range keys {
		m.deleted[key] = true
		m.raw = finderWithout(m.raw, key)
		m.items = finderWithout(m.items, key)
	}
	for idx, item := range m.items {
		if item.Key == selected {
			m.cursor = idx // another row went away: stay on the same item
			return
		}
	}
	m.hit = 0
	m.cursor = min(m.cursor, max(len(m.items)-1, 0))
}

func finderWithout(items []finderItem, key string) []finderItem {
	out := items[:0:0]
	for _, item := range items {
		if item.Key != key {
			out = append(out, item)
		}
	}
	return out
}

// RenameItem sets the title and label of key in place and keeps them on
// later results until ClearOverlay.
func (m *finderModel) RenameItem(key, title string) {
	if m.renamed == nil {
		m.renamed = map[string]string{}
	}
	m.renamed[key] = title
	m.overlaySeq++
	finderRetitle(m.raw, key, title)
	finderRetitle(m.items, key, title)
}

func finderRetitle(items []finderItem, key, title string) {
	for idx := range items {
		if items[idx].Key != key {
			continue
		}
		project, _, ok := strings.Cut(items[idx].Label, " · ")
		if !ok {
			project = "-"
		}
		items[idx].Title = title
		items[idx].Label = project + " · " + title
	}
}

// SetItemPin updates the pin state of item and all its version paths in the
// shown rows. The caller refreshes the search afterwards so pinned rows move
// to the top.
func (m *finderModel) SetItemPin(item finderItem, pinned bool, reason string) {
	paths := append([]string{item.Key}, item.Versions...)
	if pinned {
		if m.pins == nil {
			m.pins = map[string]sessionpins.Pin{}
		}
		m.pins[sessionpins.Key(item.Key)] = sessionpins.Pin{Reason: reason}
	} else {
		for _, path := range paths {
			delete(m.pins, sessionpins.Key(path))
		}
	}
	for _, items := range [][]finderItem{m.raw, m.items} {
		for idx := range items {
			if items[idx].Key != item.Key {
				continue
			}
			items[idx].Pinned, items[idx].PinReason = pinned, reason
		}
	}
}

// applyOverlay drops deleted keys and re-applies renames to fresh results,
// which may come from an index generation older than the action.
func (m *finderModel) applyOverlay(items []finderItem) []finderItem {
	if len(m.deleted) == 0 && len(m.renamed) == 0 {
		return items
	}
	out := make([]finderItem, 0, len(items))
	for _, item := range items {
		if m.deleted[item.Key] {
			continue
		}
		out = append(out, item)
	}
	for key, title := range m.renamed {
		finderRetitle(out, key, title)
	}
	return out
}

// ClearOverlay drops overlays when no action happened after seq, the
// overlay sequence observed when the finishing index update started. It
// reports whether they were cleared.
func (m *finderModel) ClearOverlay(seq uint64) bool {
	if m.overlaySeq != seq {
		return false
	}
	m.deleted, m.renamed = nil, nil
	return true
}

// finderSessionGuard protects sessions from finder actions. It checks,
// in order:
//   - the key is a session file managed under the sessions root (the index
//     is not trusted as a path source);
//   - the active session cannot be deleted (renaming it is allowed);
//   - in port mode, the daemon live list must have loaded, and sessions
//     running there (other than this one) are not modified.
func (i *Interactive) finderSessionGuard(ctx context.Context, item finderItem, deleting bool) (current bool, err string) {
	if item.Older {
		return false, "this is an older version; rename or delete the session from its main row"
	}
	if _, merr := core.ManagedSessionMeta(ctx, i.sessionsRoot(), item.Key); merr != nil {
		return false, "finder: refusing to modify " + friendlyPath(item.Key) + ": " + merr.Error()
	}
	return i.finderSessionActiveGuard(item, deleting)
}

// finderSessionActiveGuard checks active/live state without revalidating the
// file. It is repeated after the daemon re-list; filesystem changes during
// deletion are reported by finderDeleteNow with partial progress.
func (i *Interactive) finderSessionActiveGuard(item finderItem, deleting bool) (current bool, err string) {
	if cur := i.currentSessionPath(); cur != "" {
		for _, candidate := range append([]string{item.Key}, item.Versions...) {
			if filepath.Clean(cur) != filepath.Clean(candidate) || !deleting && candidate != item.Key {
				continue
			}
			if deleting && candidate != item.Key {
				return false, "cannot delete the active session; another version of this session is active: " + friendlyPath(candidate)
			}
			if deleting {
				return true, "cannot delete the active session; resume another session first"
			}
			return true, ""
		}
	}
	i.mu.Lock()
	loaded := i.finder != nil && i.finder.liveLoaded
	i.mu.Unlock()
	if !loaded {
		return false, "finder: running sessions are not known yet; try again"
	}
	if item.Live {
		if deleting {
			return false, "cannot delete a running session; close it first"
		}
		return false, "cannot rename a running session from here; attach to it first"
	}
	return false, ""
}

func (i *Interactive) setFinderStatusOK(message string) {
	i.mu.Lock()
	i.statusOK, i.statusErr = message, ""
	i.mu.Unlock()
	i.invalidate()
}

// finderRename renames item's session file with core.RenameSession,
// updates its row, and refreshes the index in the background.
func (i *Interactive) finderRename(ctx context.Context, item finderItem, title string) {
	title = core.NormalizeSessionTitle(title)
	if title == "" {
		i.setFinderStatusErr("rename: session title is empty")
		return
	}
	current, guard := i.finderSessionGuard(ctx, item, false)
	if guard != "" {
		i.setFinderStatusErr(guard)
		return
	}
	if err := core.RenameSession(item.Key, title); err != nil {
		i.setFinderStatusErr("rename: " + err.Error())
		return
	}
	if current {
		i.setManualSessionTitle(title)
	}
	i.mu.Lock()
	if i.finder != nil {
		i.finder.RenameItem(item.Key, title)
	}
	i.mu.Unlock()
	i.setFinderStatusOK("renamed session: " + title)
	i.startFinderIndexUpdate(ctx)
}

// finderDelete deletes item's session file with finderSessionGuard's
// protections. The daemon list is fetched again first so a session that
// started running since the finder opened is not deleted, and the versions are
// read from disk again: the row may predate a branch, possibly the session in
// use, that would lose the files it came from.
func (i *Interactive) finderDelete(ctx context.Context, item finderItem) {
	if _, guard := i.finderSessionGuard(ctx, item, true); guard != "" {
		i.setFinderStatusErr(guard)
		return
	}
	if len(item.Versions) > 0 {
		if guard := i.finderDeleteVersionsGuard(ctx, item); guard != "" {
			i.setFinderStatusErr(guard)
			return
		}
	}
	client := i.SessionClient()
	if client == nil {
		i.setFinderStatusErr("finder: running sessions are not known; delete refused")
		return
	}
	i.mu.Lock()
	model := i.finder
	i.mu.Unlock()
	timeout := i.sessionCallTimeout()
	go func() {
		callCtx, cancel := context.WithTimeout(ctx, timeout)
		infos, err := client.List(callCtx)
		cancel()
		var versions []string
		var versionsErr error
		if err == nil {
			versions, versionsErr = core.ManagedSessionVersions(ctx, i.sessionsRoot(), item.Key)
		}
		apply := func() {
			if err != nil {
				i.setFinderStatusErr("finder: list running sessions: " + err.Error() + "; delete refused")
				return
			}
			if versionsErr != nil {
				i.setFinderStatusErr("finder: read session versions: " + versionsErr.Error() + "; delete refused")
				return
			}
			known := map[string]bool{finderLiveKey(item.Key): true}
			for _, path := range item.Versions {
				known[finderLiveKey(path)] = true
			}
			for _, path := range versions {
				if !known[finderLiveKey(path)] {
					// The index leaves out unreadable files, so a retry
					// would never find this version in the row.
					if _, err := core.ManagedSessionMeta(ctx, i.sessionsRoot(), path); err != nil {
						i.setFinderStatusErr("delete refused: cannot read another version of this session, " + friendlyPath(path) + ": " + err.Error())
						return
					}
					i.setFinderStatusErr("delete refused: this session has a newer version; try again")
					i.startFinderIndexUpdate(ctx)
					return
				}
			}
			live := finderLiveItems(infos)
			i.mu.Lock()
			if i.finder == model && model.Active() {
				model.SetLive(live)
			}
			i.mu.Unlock()
			liveKeys := make(map[string]finderItem, len(live))
			for _, l := range live {
				liveKeys[finderLiveKey(l.Key)] = l
			}
			for _, path := range append([]string{item.Key}, item.Versions...) {
				if l, ok := liveKeys[finderLiveKey(path)]; ok {
					if path == item.Key {
						i.setFinderStatusErr("cannot delete a running session; close it first")
					} else {
						i.setFinderStatusErr("cannot delete a running session; another version of this session is running; stop it with: zut kill " + l.LiveID)
					}
					return
				}
			}
			if _, guard := i.finderSessionActiveGuard(item, true); guard != "" {
				i.setFinderStatusErr(guard)
				return
			}
			i.finderDeleteNow(ctx, item)
		}
		select {
		case i.loopCalls <- apply:
		case <-ctx.Done():
		}
	}()
}

// finderDeleteVersionsGuard validates every existing family path before any
// deletion. Missing version files are skipped; all other failures refuse the
// whole operation.
func (i *Interactive) finderDeleteVersionsGuard(ctx context.Context, item finderItem) string {
	for _, path := range append([]string{item.Key}, item.Versions...) {
		if _, err := core.ManagedSessionMeta(ctx, i.sessionsRoot(), path); err != nil {
			if errors.Is(err, os.ErrNotExist) && path != item.Key {
				continue
			}
			if path != item.Key {
				return "cannot delete another version of this session: " + friendlyPath(path) + ": " + err.Error()
			}
			return "finder: refusing to modify " + friendlyPath(path) + ": " + err.Error()
		}
	}
	return ""
}

// finderDeleteNow deletes every version of a guarded session, its own file
// last, removes the row, and drops every path from pins and the index before
// refreshing the index. It stops at the first failure and reports how many
// files are already gone.
func (i *Interactive) finderDeleteNow(ctx context.Context, item finderItem) {
	paths := append([]string(nil), item.Versions...)
	paths = append(paths, item.Key) // versions first, main key last
	deleted := 0
	for _, path := range paths {
		if _, err := core.ManagedSessionMeta(ctx, i.sessionsRoot(), path); err != nil {
			if errors.Is(err, os.ErrNotExist) && path != item.Key {
				continue
			}
			i.setFinderStatusErr(fmt.Sprintf("delete session: %v (%d files already deleted)", err, deleted))
			i.startFinderIndexUpdate(ctx)
			return
		}
		if err := core.DeleteSession(path); err != nil {
			i.setFinderStatusErr(fmt.Sprintf("delete session: %v (%d files already deleted)", err, deleted))
			i.startFinderIndexUpdate(ctx)
			return
		}
		deleted++
	}
	i.mu.Lock()
	if i.finder != nil {
		i.finder.RemoveItem(paths...)
	}
	index, retry := i.finderIndex, i.finderRetryDelay
	i.mu.Unlock()
	for _, path := range paths {
		i.forgetSessionPin(ctx, path)
	}
	status := "deleted session: " + friendlyPath(item.Key)
	if deleted > 1 {
		status += fmt.Sprintf(" (%d versions)", deleted)
	}
	i.setFinderStatusOK(status)
	if index == nil {
		return
	}
	go func() {
		// ErrBusy: another writer holds the lock; retry once per path. The
		// update queued afterwards also drops files that no longer exist.
		for _, path := range paths {
			err := index.Forget(path)
			if errors.Is(err, sessionindex.ErrBusy) {
				timer := time.NewTimer(retry)
				select {
				case <-timer.C:
					_ = index.Forget(path)
				case <-ctx.Done():
					timer.Stop()
					return
				}
			}
		}
		select {
		case i.loopCalls <- func() { i.startFinderIndexUpdate(ctx) }:
		case <-ctx.Done():
		}
	}()
}
