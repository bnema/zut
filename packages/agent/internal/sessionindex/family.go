package sessionindex

import (
	"context"
	"slices"
	"sort"
	"time"

	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
)

// familySet describes version groups for one immutable segment, as linked by
// core.GroupSessionVersions. Excluded docs belong to no family.
type familySet struct {
	docs     []docEntry
	parent   []int // doc index of the version branched from, or -1
	byDoc    []int // family index, or -1
	depth    []int // parent steps to the top of the chain
	families []family
}

type family struct {
	members        []int
	order          []int // most recent version first
	current        int
	root           int // -1 when the branches' parent is not indexed
	title          string
	renamed        bool
	hasFamilyTitle bool
}

func docLess(docs []docEntry, a, b int) bool {
	if docs[a].Path != docs[b].Path {
		return docs[a].Path < docs[b].Path
	}
	return a < b
}

// newFamilySet orders families by their smallest member path and members by
// path.
func newFamilySet(docs []docEntry) *familySet {
	fs := &familySet{
		docs:   docs,
		parent: make([]int, len(docs)),
		byDoc:  make([]int, len(docs)),
		depth:  make([]int, len(docs)),
	}
	links := make([]core.SessionLink, 0, len(docs))
	linked := make([]int, 0, len(docs)) // doc index of each link
	for i, d := range docs {
		fs.parent[i], fs.byDoc[i] = -1, -1
		if !d.Excluded {
			links = append(links, core.SessionLink{Path: d.Path, ID: d.ID, Parent: d.Parent, Hidden: d.Hidden})
			linked = append(linked, i)
		}
	}
	parent, group := core.GroupSessionVersions(links)
	for i, p := range parent {
		if p >= 0 {
			fs.parent[linked[i]] = linked[p]
		}
	}

	byPath := make([]int, len(links))
	for i := range byPath {
		byPath[i] = i
	}
	sort.Slice(byPath, func(a, b int) bool { return docLess(docs, linked[byPath[a]], linked[byPath[b]]) })
	familyOf := make(map[int]int, len(links))
	for _, i := range byPath {
		v := linked[i]
		fi, ok := familyOf[group[i]]
		if !ok {
			fi = len(fs.families)
			familyOf[group[i]] = fi
			f := family{root: -1}
			if group[i] < len(links) {
				f.root = linked[group[i]]
			}
			fs.families = append(fs.families, f)
		}
		fs.byDoc[v] = fi
		for p := fs.parent[v]; p >= 0; p = fs.parent[p] {
			fs.depth[v]++
		}
		fs.families[fi].members = append(fs.families[fi].members, v)
	}
	for i := range fs.families {
		f := &fs.families[i]
		f.order = slices.Clone(f.members)
		sort.Slice(f.order, func(a, b int) bool { return fs.versionLess(f.order[a], f.order[b]) })
		f.current = f.order[0]
		f.setTitle(docs)
	}
	return fs
}

// versionLess implements current-version and Versions ordering: greatest
// LastUserAt, then closest to root, newest Updated, smallest path.
func (fs *familySet) versionLess(a, b int) bool {
	da, db := fs.docs[a], fs.docs[b]
	if !da.LastUserAt.Equal(db.LastUserAt) {
		return da.LastUserAt.After(db.LastUserAt)
	}
	if fs.depth[a] != fs.depth[b] {
		return fs.depth[a] < fs.depth[b]
	}
	if !da.Updated.Equal(db.Updated) {
		return da.Updated.After(db.Updated)
	}
	return docLess(fs.docs, a, b)
}

func (f *family) setTitle(docs []docEntry) {
	// order puts the current version first, so renaming the shown row wins.
	for _, v := range f.order {
		if docs[v].Renamed {
			f.title, f.renamed, f.hasFamilyTitle = docs[v].Title, true, true
			return
		}
	}
	if f.root >= 0 && docs[f.root].Title != "" {
		f.title, f.renamed, f.hasFamilyTitle = docs[f.root].Title, docs[f.root].Renamed, true
	}
}

// sessionDoc copies a doc before setting query-only fields; segment docs are
// shared and must never be mutated.
func (fs *familySet) sessionDoc(fi, v int) SessionDoc {
	f := &fs.families[fi]
	d := fs.docs[v].SessionDoc
	d.Versions = nil
	d.Older = v != f.current
	if f.hasFamilyTitle {
		d.Title, d.Renamed = f.title, f.renamed
	}
	if !d.Older {
		for _, other := range f.order {
			if other != v {
				d.Versions = append(d.Versions, fs.docs[other].Path)
			}
		}
	}
	return d
}

// chain returns v and its indexed ancestors, root first. A parent that is not
// indexed contributes no file and therefore no timeline rows.
func (fs *familySet) chain(v int) []int {
	out := []int{v}
	for p := fs.parent[v]; p >= 0; p = fs.parent[p] {
		out = append(out, p)
	}
	slices.Reverse(out)
	return out
}

type rowKey struct {
	fingerprint uint64
	role        provider.Role
	time        int64
}

func makeRowKey(r *rowEntry) rowKey {
	return rowKey{fingerprint: r.Fingerprint, role: r.Role, time: encodeTime(r.Time)}
}

// timelineRow points into a slice cached by rowLoader; rows are never mutated.
type timelineRow struct {
	doc int
	row *rowEntry
}

// rowLoader caches segment rows during one query or overview.
type rowLoader struct {
	src   *segment
	cache map[int][]rowEntry
}

func (l *rowLoader) load(ctx context.Context, d int) ([]rowEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if rows, ok := l.cache[d]; ok {
		return rows, nil
	}
	rows, err := l.src.docRows(d)
	if err != nil {
		return nil, err
	}
	l.cache[d] = rows
	return rows, nil
}

// timeline returns V's indexed rows in root-to-V file order. An ancestor
// contributes the rows up to the last one its child copied, by file position:
// a message queued while the agent was replying is older than that reply, so
// its time does not tell whether it was kept. When the child copied no indexed
// row (only a compaction summary), the minimum ForkAt on the chain from V to
// that ancestor bounds the rows by time instead. Walking V-to-root makes copy
// elimination prefer the file nearer to V; duplicates within one file are
// deliberately retained.
func (fs *familySet) timeline(ctx context.Context, loader *rowLoader, v int) ([]timelineRow, error) {
	src := loader.src
	chain := fs.chain(v)
	if len(chain) == 1 {
		rows, err := loader.load(ctx, v)
		if err != nil {
			return nil, err
		}
		out := make([]timelineRow, len(rows))
		for idx := range rows {
			out[idx] = timelineRow{doc: v, row: &rows[idx]}
		}
		return out, nil
	}
	groups := make([][]timelineRow, 0, len(chain))
	seen := make(map[rowKey]bool)
	var bound time.Time
	hasBound := false
	// copied holds the rows the previous file copied from the current one.
	var copied map[rowKey]bool
	for i := len(chain) - 1; i >= 0; i-- {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		d := chain[i]
		if i < len(chain)-1 {
			forkAt := src.docs[chain[i+1]].ForkAt
			if forkAt.IsZero() {
				break // nothing is shared from this ancestor upwards
			}
			if !hasBound || forkAt.Before(bound) {
				bound, hasBound = forkAt, true
			}
		}
		rows, err := loader.load(ctx, d)
		if err != nil {
			return nil, err
		}
		lastCopied := -1
		for idx := range rows {
			if copied[makeRowKey(&rows[idx])] {
				lastCopied = idx
			}
		}
		forkID := src.first[d] + uint32(src.docs[d].ForkPoint)
		next := make(map[rowKey]bool)
		group := make([]timelineRow, 0, len(rows))
		for idx := range rows {
			r := &rows[idx]
			if i < len(chain)-1 && (lastCopied >= 0 && idx > lastCopied || lastCopied < 0 && r.Time.After(bound)) {
				continue
			}
			key := makeRowKey(r)
			// Only rows V kept count: V may leave this file before the point
			// where this file left its own parent.
			if r.MsgID < forkID {
				next[key] = true
			}
			if seen[key] {
				continue
			}
			group = append(group, timelineRow{doc: d, row: r})
		}
		// Mark after processing the whole file so identical rows inside one
		// file are not deduplicated.
		for _, r := range group {
			seen[makeRowKey(r.row)] = true
		}
		groups = append(groups, group)
		copied = next
	}
	var out []timelineRow
	for i := len(groups) - 1; i >= 0; i-- {
		out = append(out, groups[i]...)
	}
	return out, nil
}

func timelineHitRef(src *segment, r timelineRow) HitRef {
	d := src.docs[r.doc]
	row := r.row
	return HitRef{
		Path: d.Path, MsgSeq: int(row.MsgID - src.first[r.doc]), TotalMsgs: d.TotalMsgs,
		Fingerprint: row.Fingerprint, Role: row.Role, Time: row.Time, Offset: row.Offset, Len: row.Len,
	}
}

func timelineHasAllTokens(rows []timelineRow, sets []bitset) bool {
	for _, set := range sets {
		if !slices.ContainsFunc(rows, func(r timelineRow) bool { return set.has(r.row.MsgID) }) {
			return false
		}
	}
	return true
}

// familyCandidate is one result row. A family with one version is matched from
// postings alone and carries ids; its rows are loaded only if Limit keeps it.
type familyCandidate struct {
	fi, v int
	ids   []uint32
	rows  []timelineRow
}

func (c familyCandidate) match(ctx context.Context, loader *rowLoader, fs *familySet) (SessionMatch, error) {
	if c.ids != nil {
		rows, err := loader.load(ctx, c.v)
		if err != nil {
			return SessionMatch{}, err
		}
		r := 0
		for _, id := range c.ids { // ids and rows are both ascending
			for r < len(rows) && rows[r].MsgID < id {
				r++
			}
			if r < len(rows) && rows[r].MsgID == id {
				c.rows = append(c.rows, timelineRow{doc: c.v, row: &rows[r]})
			}
		}
	}
	m := SessionMatch{Doc: fs.sessionDoc(c.fi, c.v), Hits: make([]HitRef, 0, len(c.rows))}
	for _, r := range c.rows {
		m.Hits = append(m.Hits, timelineHitRef(loader.src, r))
	}
	m.Count = len(m.Hits)
	return m, nil
}

// query evaluates postings first and loads rows only for families that can
// match. The loader is shared by all timelines in the query.
//
// ModeSessions returns the current version alone when it has every token, and
// otherwise the older versions that do and add hits. ModeMessages returns each
// version that adds hits.
func (fs *familySet) query(ctx context.Context, src *segment, q Query, tokens []string) (Result, error) {
	var res Result
	sets := make([]bitset, len(tokens))
	for i, token := range tokens {
		if err := ctx.Err(); err != nil {
			return Result{}, err
		}
		bs, partial, err := src.tokenBits(token)
		if err != nil {
			return Result{}, err
		}
		sets[i] = bs
		res.Partial = res.Partial || partial
	}
	// matched holds the messages that count as hits. A family can match only
	// if each required set has a message in one of its docs.
	matched := sets[0].clone()
	required := sets
	for _, set := range sets[1:] {
		if q.Mode == ModeMessages {
			matched.and(set)
		} else {
			matched.or(set)
		}
	}
	if q.Mode == ModeMessages {
		required = []bitset{matched}
	}
	found := make([]int, len(fs.families)) // leading required sets seen
	for k, set := range required {
		d := 0
		set.each(func(id uint32) { // ids ascend, so d only moves forward
			for src.first[d+1] <= id {
				d++
			}
			if fi := fs.byDoc[d]; fi >= 0 && found[fi] == k {
				found[fi]++
			}
		})
	}

	loader := &rowLoader{src: src, cache: make(map[int][]rowEntry)}
	var candidates []familyCandidate
	for fi := range fs.families {
		if err := ctx.Err(); err != nil {
			return Result{}, err
		}
		if found[fi] < len(required) {
			continue
		}
		f := &fs.families[fi]
		if len(f.members) == 1 {
			v := f.current
			if !sameCWD(q.CWD, src.docs[v].CWD) {
				continue
			}
			var ids []uint32
			for id := src.first[v]; id < src.first[v+1]; id++ {
				if matched.has(id) {
					ids = append(ids, id)
				}
			}
			candidates = append(candidates, familyCandidate{fi: fi, v: v, ids: ids})
			continue
		}
		shown := make(map[rowKey]bool)
		for i, v := range f.order { // the current version comes first
			if !sameCWD(q.CWD, src.docs[v].CWD) {
				continue
			}
			rows, err := fs.timeline(ctx, loader, v)
			if err != nil {
				return Result{}, err
			}
			if q.Mode == ModeSessions && !timelineHasAllTokens(rows, sets) {
				continue
			}
			var hits []timelineRow
			for _, r := range rows {
				if matched.has(r.row.MsgID) && !shown[makeRowKey(r.row)] {
					hits = append(hits, r)
				}
			}
			if len(hits) == 0 {
				continue
			}
			candidates = append(candidates, familyCandidate{fi: fi, v: v, rows: hits})
			if q.Mode == ModeSessions && i == 0 {
				break // a matching current version hides the older ones
			}
			// Mark after the whole version, so its identical rows all count.
			for _, r := range hits {
				shown[makeRowKey(r.row)] = true
			}
		}
	}

	sort.SliceStable(candidates, func(i, j int) bool {
		a, b := src.docs[candidates[i].v], src.docs[candidates[j].v]
		if !a.Updated.Equal(b.Updated) {
			return a.Updated.After(b.Updated)
		}
		return a.Path < b.Path
	})
	if q.Limit > 0 && len(candidates) > q.Limit {
		candidates = candidates[:q.Limit]
	}
	for _, candidate := range candidates {
		m, err := candidate.match(ctx, loader, fs)
		if err != nil {
			return Result{}, err
		}
		if m.Count > 0 {
			res.Sessions = append(res.Sessions, m)
		}
	}
	return res, nil
}

func recentFamilies(ctx context.Context, src *segment, fs *familySet, cwd string, limit int) ([]SessionDoc, error) {
	var out []SessionDoc
	for fi := range fs.families {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		f := &fs.families[fi]
		if sameCWD(cwd, src.docs[f.current].CWD) {
			out = append(out, fs.sessionDoc(fi, f.current))
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Updated.Equal(out[j].Updated) {
			return out[i].Updated.After(out[j].Updated)
		}
		return out[i].Path < out[j].Path
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}
