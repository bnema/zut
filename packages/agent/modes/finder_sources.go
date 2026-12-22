package modes

import (
	"context"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/sahilm/fuzzy"

	"github.com/bnema/zut/packages/agent/internal/sessionindex"
	"github.com/bnema/zut/packages/agent/internal/sessionpins"
)

const (
	finderSessionLimit = 200
	// finderRecentLimit bounds the sessions fuzzy-matched by title/project.
	finderRecentLimit = 500
	finderMessageHint = "type to search messages"
)

// finderSessionSource is the "Sessions" tab: sessions containing every
// query token somewhere in their text, ranked by title fit, hits and age.
// An empty query lists pinned sessions first, then recent ones.
type finderSessionSource struct {
	index *sessionindex.Index
	now   func() time.Time
	// pins is nil when pinning is unavailable.
	pins *sessionpins.Store
}

func (*finderSessionSource) ID() string    { return "sessions" }
func (*finderSessionSource) Title() string { return "Sessions" }

func (s *finderSessionSource) Search(ctx context.Context, q finderQuery) (finderResults, error) {
	tokens, here := sessionindex.ParseQuery(q.Text)
	iq := finderIndexQuery(q, here, sessionindex.ModeSessions)
	pins := loadFinderPins(s.pins)
	if len(tokens) == 0 {
		return s.recent(ctx, iq.CWD, pins)
	}
	res, err := s.index.Query(ctx, iq)
	if err != nil {
		return finderResults{}, err
	}
	matches := res.Sessions
	fuzzyText := finderFuzzyText(q.Text)
	// Sessions whose title, project or pin reason matches but whose text
	// does not.
	candidates, err := s.titleCandidates(ctx, iq.CWD, pins)
	if err != nil {
		return finderResults{}, err
	}
	matches = append(matches, finderTitleMatches(candidates, matches, fuzzyText, pins)...)
	items := make([]finderItem, 0, len(matches))
	for _, match := range matches {
		items = append(items, finderMatchItem(match))
	}
	finderApplyPins(items, pins)
	rankFinderSessions(items, matches, fuzzyText, s.now())
	return finderResults{Items: items, Partial: res.Partial}, nil
}

// recent lists pinned sessions (oldest pin first) and then recent ones,
// newest first. Pinned sessions are listed even when they are older than
// the recent window.
func (s *finderSessionSource) recent(ctx context.Context, cwd string, pins map[string]sessionpins.Pin) (finderResults, error) {
	limit := finderSessionLimit
	if len(pins) > 0 {
		limit = 0 // pinned docs may sit outside the window
	}
	docs, err := s.index.Recent(ctx, cwd, limit)
	if err != nil {
		return finderResults{}, err
	}
	var pinned, rest []finderItem
	for _, doc := range docs {
		if _, ok := finderPin(doc.Path, doc.Versions, pins); ok {
			pinned = append(pinned, finderMatchItem(sessionindex.SessionMatch{Doc: doc}))
		} else if len(rest) < finderSessionLimit {
			rest = append(rest, finderMatchItem(sessionindex.SessionMatch{Doc: doc}))
		}
	}
	finderApplyPins(pinned, pins)
	sort.SliceStable(pinned, func(a, b int) bool {
		pa, _ := finderPin(pinned[a].Key, pinned[a].Versions, pins)
		pb, _ := finderPin(pinned[b].Key, pinned[b].Versions, pins)
		return pa.PinnedAt.Before(pb.PinnedAt)
	})
	return finderResults{Items: append(pinned, rest...)}, nil
}

// loadFinderPins reads the pins. A nil store or an unreadable pins file
// means no pins: a broken pins file must not break search. /pin and alt+p
// report the error.
func loadFinderPins(store *sessionpins.Store) map[string]sessionpins.Pin {
	if store == nil {
		return nil
	}
	pins, err := store.Load()
	if err != nil {
		return nil
	}
	return pins
}

// titleCandidates returns the docs matched by title, project or pin
// reason: the finderRecentLimit newest, plus pinned docs outside that
// window. It reads the index once.
func (s *finderSessionSource) titleCandidates(ctx context.Context, cwd string, pins map[string]sessionpins.Pin) ([]sessionindex.SessionDoc, error) {
	if len(pins) == 0 {
		return s.index.Recent(ctx, cwd, finderRecentLimit)
	}
	all, err := s.index.Recent(ctx, cwd, 0)
	if err != nil || len(all) <= finderRecentLimit {
		return all, err
	}
	out := all[:finderRecentLimit:finderRecentLimit]
	for _, doc := range all[finderRecentLimit:] {
		if _, ok := finderPin(doc.Path, doc.Versions, pins); ok {
			out = append(out, doc)
		}
	}
	return out, nil
}

// finderReasonMatches reports whether every query word occurs in reason,
// ignoring case.
func finderReasonMatches(reason, query string) bool {
	words := strings.Fields(strings.ToLower(query))
	if reason == "" || len(words) == 0 {
		return false
	}
	reason = strings.ToLower(reason)
	for _, w := range words {
		if !strings.Contains(reason, w) {
			return false
		}
	}
	return true
}

// finderPin selects the pin that represents a session: the one of key, else
// the earliest among versions (the smallest path on a tie).
func finderPin(key string, versions []string, pins map[string]sessionpins.Pin) (sessionpins.Pin, bool) {
	if pin, ok := pins[sessionpins.Key(key)]; ok {
		return pin, true
	}
	var best sessionpins.Pin
	bestKey := ""
	for _, path := range versions {
		k := sessionpins.Key(path)
		pin, ok := pins[k]
		if !ok {
			continue
		}
		if bestKey == "" || pin.PinnedAt.Before(best.PinnedAt) ||
			(pin.PinnedAt.Equal(best.PinnedAt) && k < bestKey) {
			best, bestKey = pin, k
		}
	}
	return best, bestKey != ""
}

// finderApplyPins marks pinned items and sets their reason.
func finderApplyPins(items []finderItem, pins map[string]sessionpins.Pin) {
	if len(pins) == 0 {
		return
	}
	for idx := range items {
		if pin, ok := finderPin(items[idx].Key, items[idx].Versions, pins); ok {
			items[idx].Pinned, items[idx].PinReason = true, pin.Reason
		}
	}
}

// finderTitleMatches returns docs whose "project · title" label fuzzy
// matches query with a positive score, or whose pin reason contains every
// query word, and that are not already in have.
func finderTitleMatches(docs []sessionindex.SessionDoc, have []sessionindex.SessionMatch, query string, pins map[string]sessionpins.Pin) []sessionindex.SessionMatch {
	if query == "" || len(docs) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(have))
	for _, match := range have {
		seen[match.Doc.Path] = true
	}
	labels := make([]string, len(docs))
	for idx, doc := range docs {
		labels[idx] = finderDocLabel(doc)
	}
	var out []sessionindex.SessionMatch
	for _, m := range fuzzy.Find(query, labels) {
		doc := docs[m.Index]
		if m.Score <= 0 || seen[doc.Path] {
			continue
		}
		seen[doc.Path] = true
		out = append(out, sessionindex.SessionMatch{Doc: doc})
	}
	for _, doc := range docs {
		if pin, ok := finderPin(doc.Path, doc.Versions, pins); ok && !seen[doc.Path] && finderReasonMatches(pin.Reason, query) {
			seen[doc.Path] = true
			out = append(out, sessionindex.SessionMatch{Doc: doc})
		}
	}
	return out
}

// finderMessageSource is the "Messages" tab: messages containing every
// query token, grouped by session in index order (most recent first).
type finderMessageSource struct {
	index *sessionindex.Index
	pins  *sessionpins.Store
}

func (*finderMessageSource) ID() string    { return "messages" }
func (*finderMessageSource) Title() string { return "Messages" }

func (s *finderMessageSource) Search(ctx context.Context, q finderQuery) (finderResults, error) {
	tokens, here := sessionindex.ParseQuery(q.Text)
	if len(tokens) == 0 {
		return finderResults{Hint: finderMessageHint}, nil
	}
	res, err := s.index.Query(ctx, finderIndexQuery(q, here, sessionindex.ModeMessages))
	if err != nil {
		return finderResults{}, err
	}
	items := make([]finderItem, 0, len(res.Sessions))
	for _, match := range res.Sessions {
		items = append(items, finderMatchItem(match))
	}
	finderApplyPins(items, loadFinderPins(s.pins))
	return finderResults{Items: items, Partial: res.Partial}, nil
}

func finderIndexQuery(q finderQuery, here bool, mode sessionindex.Mode) sessionindex.Query {
	iq := sessionindex.Query{Text: q.Text, Mode: mode, Limit: finderSessionLimit}
	if here {
		iq.CWD = q.CWD
	}
	return iq
}

// finderDocLabel is "project · title" for a session.
func finderDocLabel(doc sessionindex.SessionDoc) string {
	title := strings.TrimSpace(doc.Title)
	if title == "" {
		title = "(untitled)"
	}
	return sessionProject("", doc.CWD) + " · " + title
}

func finderMatchItem(match sessionindex.SessionMatch) finderItem {
	when := match.Doc.Updated
	if when.IsZero() {
		when = match.Doc.Started
	}
	item := finderItem{
		Title:    match.Doc.Title,
		Key:      match.Doc.Path,
		Label:    finderDocLabel(match.Doc),
		Detail:   formatAge(when),
		Count:    match.Count,
		Versions: append([]string(nil), match.Doc.Versions...),
		Older:    match.Doc.Older,
		Hits:     make([]finderHit, 0, len(match.Hits)),
	}
	for _, ref := range match.Hits {
		item.Hits = append(item.Hits, finderHit{Ref: ref, Role: ref.Role, Time: ref.Time})
	}
	return item
}

// finderFuzzyText is the query without the @here token, for fuzzy title
// matching.
func finderFuzzyText(text string) string {
	var fields []string
	for _, f := range strings.Fields(text) {
		if !strings.EqualFold(f, "@here") {
			fields = append(fields, f)
		}
	}
	return strings.Join(fields, " ")
}

// rankFinderSessions sorts items (parallel to matches) by
//
//	score = fuzzy + 10*log2(1+hits) + 30/(1+ageDays)
//
// where fuzzy is the sahilm/fuzzy score of the query against the item
// label ("project · title", 0 without a match). A good title match wins,
// then content density, then recency. Ties keep index order.
func rankFinderSessions(items []finderItem, matches []sessionindex.SessionMatch, query string, now time.Time) {
	labels := make([]string, len(items))
	for idx, item := range items {
		labels[idx] = item.Label
	}
	fz, _ := pickerFuzzyScores(query, labels)
	scores := make([]float64, len(items))
	for idx, item := range items {
		age := 0.0
		if updated := matches[idx].Doc.Updated; !updated.IsZero() {
			age = max(now.Sub(updated).Hours()/24, 0)
		}
		scores[idx] = float64(max(fz[idx], 0)) + 10*math.Log2(1+float64(item.Count)) + 30/(1+age)
	}
	order := make([]int, len(items))
	for idx := range order {
		order[idx] = idx
	}
	sort.SliceStable(order, func(a, b int) bool { return scores[order[a]] > scores[order[b]] })
	sorted := make([]finderItem, len(items))
	for idx, o := range order {
		sorted[idx] = items[o]
	}
	copy(items, sorted)
}
