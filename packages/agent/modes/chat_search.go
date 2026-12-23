package modes

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/mattn/go-runewidth"

	"github.com/bnema/zut/packages/agent/internal/sessionindex"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/tui"
)

// searchReader is the Finder preview: a modal, read-only view of a session
// file opened on a search hit, without switching to that session. zut's main
// view is terminal scrollback that cannot be scrolled or restyled after
// printing, so the preview owns its own viewport. Fields are guarded by
// Interactive.mu; view is only touched by the build goroutine (one at a
// time, see building).
type searchReader struct {
	terms  []string
	view   *tui.View // loaded from the session file by the first build
	target searchReaderTarget
	// item is the previewed Finder pick (item.Key is the session file);
	// Enter opens it.
	item    finderItem
	loadErr error // first build could not read the session file
	// root is the sessions root a non-live pick must belong to.
	root string
	// focus is the display message the first build focused on; the view
	// opens there when there is no match to center on.
	focus   int
	matches []int        // display message indexes (see archive), ascending
	matched map[int]bool // matches as a set, for rendering
	cur     int          // position in matches
	ready   bool         // first build published
	// note explains the preview position (no match, stale hit, empty
	// session); shown inside the preview, never in the chat status.
	note string

	// The first build loads the session and, when it was compacted, its
	// full archived (pre-compaction) history, shown dimmed above the live
	// rows. Display indexes 0..len(archive.Rows)-1 are archived rows; live
	// message idx is len(archive.Rows)+idx. Written only by the first build
	// before it publishes; dropped with the reader.
	loadCtx context.Context
	cancel  context.CancelFunc // cancels the load; called on close
	archive core.ArchivedHistory
	// earlier is set by the first build when it read an earlier version's
	// file; like archive, it is not read before the build publishes.
	earlier bool
	sepRows map[int]bool // rows of inner compaction separators

	// Built rows, cached per width; rebuilt off the lock on resize.
	width    int
	rows     []string
	anchors  []tui.MessageAnchor
	building bool
	top      int  // first visible row
	recenter bool // place the current match near the top on next render
	page     int  // body rows of the last render, for PgUp/PgDn
}

// searchReaderTarget says where to open the reader. hit, when set, is
// resolved against the loaded transcript; otherwise focus is a message
// index (negative: the last message).
type searchReaderTarget struct {
	terms []string
	focus int
	hit   *sessionindex.HitRef
}

func (r *searchReader) Active() bool { return r != nil }

// finderViewActive reports whether the finder, its resume prompt, or the
// preview is open.
func (i *Interactive) finderViewActive() bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.finder.Active() || i.finderResume.Active() || i.searchReader.Active()
}

const searchReaderFooter = "enter open · ^n/^p match · ↑↓ PgUp/PgDn scroll · esc back"

// searchReaderMessageText returns the searchable text of a user or
// assistant message, or "" for other roles.
func searchReaderMessageText(m provider.Message) string {
	if m.Role != provider.RoleUser && m.Role != provider.RoleAssistant {
		return ""
	}
	var b strings.Builder
	for _, c := range m.Content {
		if tb, ok := c.(provider.TextBlock); ok {
			b.WriteString(tb.Text)
			b.WriteByte('\n')
		}
	}
	return b.String()
}

// searchReaderMatches reports whether every term is a prefix of some index
// token of text, mirroring the session index semantics.
func searchReaderMatches(text string, terms []string) bool {
	if text == "" || len(terms) == 0 {
		return false
	}
	found := make([]bool, len(terms))
	left := len(terms)
	sessionindex.Tokenize(text, func(tok string) {
		for k, t := range terms {
			if !found[k] && strings.HasPrefix(tok, t) {
				found[k] = true
				left--
			}
		}
	})
	return left == 0
}

// openSearchReader opens the preview of the Finder pick item over the
// Finder, which stays open underneath.
// Loading, matching and row building run off the input loop; the preview
// shows a loading row until they finish. Without a match it opens on the
// last message.
func (i *Interactive) openSearchReader(item finderItem, target searchReaderTarget) {
	terms, _ := sessionindex.ParseQuery(strings.Join(target.terms, " "))
	target.terms = terms
	cols, rows := i.cfg.Terminal.Size()
	width := tui.FloatingPaneMaxRect(cols, rows).ContentWidth()
	i.mu.Lock()
	// Image escapes are not text: measuring or clipping them corrupts the
	// terminal. The preview shows the text fallback.
	// It has no ctrl+o, so sub-agent reports are shown in full.
	view := &tui.View{Theme: i.view.Theme, CompactUser: i.view.CompactUser, ImageProto: tui.ImageProtocolNone, FullReports: true}
	r := &searchReader{terms: terms, view: view, target: target, item: item, root: i.sessionsRoot(), width: width, building: true}
	parent := i.runCtx
	if parent == nil {
		parent = context.Background()
	}
	r.loadCtx, r.cancel = context.WithCancel(parent)
	i.closeSearchReaderLocked()
	i.searchReader = r
	i.mu.Unlock()
	i.invalidate()
	go i.buildSearchReader(r, width, true)
}

// loadSearchReader reads r's session file into its private view, and the
// full archived history when the session was compacted (first build only).
// Indexed picks must be managed session files of this namespace, as for
// resume; live daemon picks may live elsewhere but must be regular files.
// An archive failure leaves the preview with live rows only.
func (r *searchReader) load() {
	path, earlier, err := r.previewPath()
	if err != nil {
		r.loadErr = err
		return
	}
	r.earlier = earlier
	snap, err := core.ReadSessionSnapshotContext(r.loadCtx, path)
	if err != nil {
		r.loadErr = err
		return
	}
	// A live pick opens by daemon id: the file must be that session's.
	if !earlier && r.item.Live && r.item.LiveID != "" && !slices.Contains(snap.Meta.DaemonIDs, r.item.LiveID) {
		r.loadErr = errors.New("file does not belong to the running session")
		return
	}
	r.view.Messages = filterHiddenTranscriptMessages(snap.Messages)
	r.view.PlanUpdates = core.PlanUpdateSnapshots(snap.Messages)
	if !hasCompactionSummary(r.view.Messages) {
		return
	}
	hist, err := core.ReadArchivedSessionText(r.loadCtx, path, core.ArchivedOptions{Skip: skipArchivedMessage})
	if err != nil {
		return
	}
	r.archive = hist
}

// previewPath selects the file to read. A hit can be in the file of an earlier
// version, which holds the messages from before a compaction. That file is read
// only when the session files on disk link it to the item; any other hit path
// is ignored and the item's own file is read.
func (r *searchReader) previewPath() (path string, earlier bool, err error) {
	if h := r.target.hit; h != nil && finderLiveKey(h.Path) != finderLiveKey(r.item.Key) {
		versions, err := core.ManagedSessionVersions(r.loadCtx, r.root, r.item.Key)
		if err == nil {
			for _, version := range versions {
				if finderLiveKey(version) == finderLiveKey(h.Path) {
					return version, true, nil
				}
			}
		}
	}
	return r.item.Key, false, checkPreviewPath(r.loadCtx, r.root, r.item)
}

// checkPreviewPath validates a Finder pick before the preview reads it.
func checkPreviewPath(ctx context.Context, root string, item finderItem) error {
	if item.Live {
		info, err := os.Lstat(item.Key)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return errors.New("not a regular file")
		}
		return nil
	}
	_, err := core.ManagedSessionMeta(ctx, root, item.Key)
	return err
}

// buildSearchReaderRows renders the archived rows (dimmed, with a
// separator at each inner compaction mark) above the live snapshot. It
// returns anchors indexed by display message index, the separator rows,
// and the display indexes that render no rows.
func (r *searchReader) buildSearchReaderRows(width int) (rows []string, anchors []tui.MessageAnchor, seps map[int]bool, empty map[int]bool) {
	arch := renderArchivedRows(tui.View{Theme: r.view.Theme, FullReports: r.view.FullReports}, r.archive, 0, width)
	rows, anchors, seps, empty = arch.rows, arch.anchors, arch.seps, arch.empty
	if empty == nil {
		empty = map[int]bool{}
	}
	base := len(r.archive.Rows)
	liveRows, liveAnchors := r.view.BuildWithAnchors(width)
	for k := range r.view.Messages {
		if anchorRows(liveAnchors, len(liveRows), k) == 0 {
			empty[base+k] = true
		}
	}
	for _, a := range liveAnchors {
		anchors = append(anchors, tui.MessageAnchor{MessageIdx: base + a.MessageIdx, Row: len(rows) + a.Row})
	}
	return append(rows, liveRows...), anchors, seps, empty
}

// resolveHitInArchive returns the display index of the archived row a
// search hit points to: same MsgSeq and, when the hit carries one, same
// text fingerprint.
func resolveHitInArchive(rows []core.ArchivedRow, fp uint64, msgSeq int) (int, bool) {
	for k, row := range rows {
		if row.MsgSeq == msgSeq && (fp == 0 || core.MessageTextFingerprint(row.Message) == fp) {
			return k, true
		}
	}
	return 0, false
}

// buildSearchReader loads the session (first build), computes matches and
// rows for width on the private view (plus the archived history), then
// publishes them on the Run loop if r is still the open reader.
func (i *Interactive) buildSearchReader(r *searchReader, width int, first bool) {
	ctx := r.loadCtx
	if ctx.Err() != nil {
		return
	}
	if first {
		r.load()
	}
	if ctx.Err() != nil {
		return // closed: drop the work
	}
	var rows []string
	var anchors []tui.MessageAnchor
	var seps, empty map[int]bool
	if r.loadErr == nil {
		rows, anchors, seps, empty = r.buildSearchReaderRows(width)
	}
	if ctx.Err() != nil {
		return
	}
	var matches []int
	cur := 0
	note := ""
	if r.earlier {
		note = "from an earlier version of this session"
	}
	focus := -1
	if first && r.loadErr == nil {
		arch := r.archive.Rows
		for k, row := range arch {
			if ctx.Err() != nil {
				return
			}
			if !empty[k] && searchReaderMatches(searchReaderMessageText(row.Message), r.terms) {
				matches = append(matches, k)
			}
		}
		base := len(arch)
		msgs := r.view.Messages
		for idx, m := range msgs {
			if ctx.Err() != nil {
				return
			}
			// Messages that render no rows cannot be shown or tinted, and a
			// compaction summary renders as a separator without its text.
			if m.Meta["compaction"] == "true" || !searchReaderMatches(searchReaderMessageText(m), r.terms) || empty[base+idx] {
				continue
			}
			matches = append(matches, base+idx)
		}
		focus = base + r.target.focus
		if r.target.focus < 0 {
			focus = base + len(msgs) - 1
		}
		if h := r.target.hit; h != nil {
			// The archive first: its match is exact (MsgSeq and text), so
			// repeated text from an archived era never lands on a live row.
			if k, ok := resolveHitInArchive(arch, h.Fingerprint, h.MsgSeq); ok {
				focus = k
			} else if idx, ok := resolveHitInView(msgs, h.Fingerprint, h.MsgSeq, h.TotalMsgs); ok {
				focus = base + idx
			} else {
				// The hit is gone: open on the next other match at or after
				// where it was, else the last one; without any, the tail.
				if len(matches) > 0 {
					focus = base + max(0, len(msgs)-(h.TotalMsgs-h.MsgSeq))
				}
				note = "match is no longer in the session history"
			}
		}
		cur = len(matches) - 1
		for k, idx := range matches {
			if idx >= focus {
				cur = k
				break
			}
		}
		switch {
		case len(arch)+len(msgs) == 0:
			note = "empty session"
		case len(matches) == 0 && note == "" && len(r.terms) > 0:
			note = "no match in this session; showing the end"
		}
	}
	matched := make(map[int]bool, len(matches))
	for _, idx := range matches {
		matched[idx] = true
	}
	apply := func() {
		i.mu.Lock()
		defer i.invalidate()
		defer i.mu.Unlock()
		if i.searchReader != r {
			return
		}
		r.rows, r.anchors, r.sepRows, r.width, r.building, r.recenter = rows, anchors, seps, width, false, true
		if !first {
			return
		}
		if r.loadErr != nil {
			i.closeSearchReaderLocked()
			i.statusErr, i.statusOK = "preview: cannot read session: "+r.loadErr.Error(), ""
			return
		}
		r.ready = true
		r.matches, r.matched, r.cur, r.focus, r.note = matches, matched, cur, focus, note
	}
	select {
	case i.loopCalls <- apply:
	case <-ctx.Done():
	}
}

// messageRow returns the first row of display message idx, or 0.
func messageRow(anchors []tui.MessageAnchor, idx int) int {
	if idx >= 0 && idx < len(anchors) && anchors[idx].MessageIdx == idx {
		return anchors[idx].Row
	}
	return 0
}

// anchorRows returns how many rows message idx renders. Anchors hold one
// entry per message in order when the view has no tail limit.
func anchorRows(anchors []tui.MessageAnchor, total, idx int) int {
	if idx < 0 || idx >= len(anchors) || anchors[idx].MessageIdx != idx {
		return 0
	}
	end := total
	if idx+1 < len(anchors) {
		end = anchors[idx+1].Row
	}
	return end - anchors[idx].Row
}

// closeSearchReaderLocked closes the preview and cancels its background work.
func (i *Interactive) closeSearchReaderLocked() {
	if r := i.searchReader; r != nil && r.cancel != nil {
		r.cancel()
	}
	i.searchReader = nil
}

// handleSearchReaderKey handles a key while the preview is open. The
// preview is modal: keys it does not use are ignored. Esc returns to the
// Finder; Enter opens the previewed session like Enter in the Finder.
func (i *Interactive) handleSearchReaderKey(k tui.Key) {
	i.mu.Lock()
	r := i.searchReader
	if r == nil {
		i.mu.Unlock()
		return
	}
	page := max(1, r.page)
	switch k.Kind {
	case tui.KeyEnter:
		if k.Alt {
			break // a repeated alt+enter must not open the session
		}
		item := r.item
		i.closeSearchReaderLocked()
		i.mu.Unlock()
		i.finderOpenItem(item)
		i.invalidate()
		return
	case tui.KeyEsc, tui.KeyCtrlC:
		i.closeSearchReaderLocked()
	case tui.KeyCtrlN:
		r.step(1)
	case tui.KeyCtrlP:
		r.step(-1)
	case tui.KeyUp:
		r.top--
	case tui.KeyDown:
		r.top++
	case tui.KeyPageUp:
		r.top -= page
	case tui.KeyPageDown:
		r.top += page
	case tui.KeyHome:
		r.top = 0
	case tui.KeyEnd:
		r.top = len(r.rows)
	}
	r.clampTop(page)
	i.mu.Unlock()
	i.invalidate()
}

func (r *searchReader) clampTop(page int) {
	r.top = max(0, min(r.top, len(r.rows)-page))
}

func (r *searchReader) step(delta int) {
	n := len(r.matches)
	if n == 0 {
		return
	}
	r.cur = ((r.cur+delta)%n + n) % n
	r.recenter = true
}

func (r *searchReader) title() string {
	parts := []string{"preview"}
	if label := sanitizeSessionTreeText(r.item.Label); label != "" {
		parts = append(parts, label)
	}
	if terms := sanitizeSessionTreeText(strings.Join(r.terms, " ")); terms != "" {
		parts = append(parts, terms)
	}
	if len(r.matches) > 0 {
		parts = append(parts, fmt.Sprintf("%d/%d", r.cur+1, len(r.matches)))
	}
	return strings.Join(parts, " · ")
}

// messageAt returns the message index owning row, or -1.
func (r *searchReader) messageAt(row int) int {
	if r.sepRows[row] {
		return -1
	}
	k := sort.Search(len(r.anchors), func(n int) bool { return r.anchors[n].Row > row }) - 1
	if k < 0 {
		return -1
	}
	return r.anchors[k].MessageIdx
}

// matchRow is the first row of the current match, or of the focused
// message without one.
func (r *searchReader) matchRow() int {
	if len(r.matches) == 0 {
		return messageRow(r.anchors, r.focus)
	}
	return messageRow(r.anchors, r.matches[r.cur])
}

// Render draws exactly height lines: header, spacer, body, footer. A width
// change starts a rebuild off the lock; the old rows show meanwhile, or a
// loading row before the first build.
func (i *Interactive) renderSearchReaderLocked(th tui.Theme, width, height int) []string {
	r := i.searchReader
	if r.ready && r.width != width && !r.building {
		r.building = true
		go i.buildSearchReader(r, width, false)
	}
	return r.Render(th, width, height)
}

// Render draws the reader from its current rows; see renderSearchReaderLocked.
func (r *searchReader) Render(th tui.Theme, width, height int) []string {
	if width < 4 || height < 1 {
		return nil
	}
	body := max(1, height-3)
	r.page = body
	title := r.title()
	if runewidth.StringWidth(title) > width-4 {
		title = runewidth.Truncate(title, max(1, width-5), "…")
	}
	lines := []string{frameHeader(th, title, width)}
	if r.note != "" {
		lines = append(lines, th.FGColor(th.Muted, pickerFit(" "+sanitizeSessionTreeText(r.note), width)))
	} else {
		lines = append(lines, strings.Repeat(" ", width))
	}
	if !r.ready {
		lines = append(lines, th.FGColor(th.Muted, pickerFit(" loading…", width)))
		for len(lines) < height-1 {
			lines = append(lines, strings.Repeat(" ", width))
		}
	} else {
		if r.recenter {
			r.top = r.matchRow() - body/4
			r.recenter = false
		}
		r.clampTop(body)
		current := -1
		if len(r.matches) > 0 {
			current = r.matches[r.cur]
		}
		for row := r.top; row < r.top+body; row++ {
			if row >= len(r.rows) {
				lines = append(lines, strings.Repeat(" ", width))
				continue
			}
			line := r.rows[row]
			if w := runewidth.StringWidth(stripANSIBytes(line)); w > width {
				line = clipStyledLine(line, width)
			} else if w < width {
				line += strings.Repeat(" ", width-w)
			}
			if msg := r.messageAt(row); r.matched[msg] {
				line, _ = tui.HighlightTerms(line, r.terms, th)
				if msg == current {
					line = tui.HighlightLine(line, th)
				}
			}
			lines = append(lines, line)
		}
	}
	lines = append(lines, th.FGColor(th.Muted, pickerFit(searchReaderFooter, width)))
	if len(lines) > height {
		lines = lines[len(lines)-height:]
	}
	return lines
}

// clipStyledLine cuts an ANSI-styled line to width display cells, keeping
// escape sequences and ending with a reset.
func clipStyledLine(line string, width int) string {
	var b strings.Builder
	w := 0
	for k := 0; k < len(line); {
		if line[k] == 0x1b && k+1 < len(line) && line[k+1] == '[' {
			j := k + 2
			for j < len(line) && (line[j] < 0x40 || line[j] > 0x7e) {
				j++
			}
			j = min(j+1, len(line))
			b.WriteString(line[k:j])
			k = j
			continue
		}
		r, size := utf8.DecodeRuneInString(line[k:])
		rw := runewidth.RuneWidth(r)
		if w+rw > width {
			break
		}
		b.WriteRune(r)
		w += rw
		k += size
	}
	b.WriteString("\x1b[0m")
	return b.String()
}
