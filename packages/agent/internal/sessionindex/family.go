package sessionindex

import (
	"context"
	"sort"
	"time"

	"github.com/bnema/zut/packages/provider"
)

// familySet describes version groups for one immutable segment. Only hidden
// docs follow Parent links; a non-hidden doc is always a root, even when it
// has a Parent ID (a voluntary fork starts a separate family).
type familySet struct {
	docs     []docEntry
	parent   []int
	children [][]int
	byDoc    []int
	depth    []int
	families []family
	active   int
}

type family struct {
	members        []int
	order          []int // most recent version first
	current        int
	root           int // -1 for a virtual missing-parent root
	missingParent  string
	title          string
	renamed        bool
	hasFamilyTitle bool
}

type unionFind struct{ parent []int }

func newUnionFind(n int) *unionFind {
	u := &unionFind{parent: make([]int, n)}
	for i := range u.parent {
		u.parent[i] = i
	}
	return u
}

func (u *unionFind) add() int {
	i := len(u.parent)
	u.parent = append(u.parent, i)
	return i
}

func (u *unionFind) find(i int) int {
	root := i
	for u.parent[root] != root {
		root = u.parent[root]
	}
	for u.parent[i] != i {
		next := u.parent[i]
		u.parent[i] = root
		i = next
	}
	return root
}

func (u *unionFind) union(a, b int) {
	a, b = u.find(a), u.find(b)
	if a == b {
		return
	}
	if b < a {
		a, b = b, a
	}
	u.parent[b] = a
}

func docLess(docs []docEntry, a, b int) bool {
	if docs[a].Path != docs[b].Path {
		return docs[a].Path < docs[b].Path
	}
	return a < b
}

// newFamilySet resolves duplicate IDs by smallest path (then index), then
// builds membership with union-find. Missing parents are virtual nodes keyed
// by Parent ID, so orphan siblings share a family without an indexed ancestor.
func newFamilySet(docs []docEntry) *familySet {
	fs := &familySet{
		docs:     docs,
		parent:   make([]int, len(docs)),
		children: make([][]int, len(docs)),
		byDoc:    make([]int, len(docs)),
		depth:    make([]int, len(docs)),
	}
	for i := range docs {
		fs.parent[i], fs.byDoc[i], fs.depth[i] = -1, -1, -1
		if !docs[i].Excluded {
			fs.active++
		}
	}
	byID := make(map[string]int)
	for i, d := range docs {
		if d.Excluded || d.ID == "" {
			continue
		}
		if old, ok := byID[d.ID]; !ok || docLess(docs, i, old) {
			byID[d.ID] = i
		}
	}

	uf := newUnionFind(len(docs))
	missing := make(map[string]int)
	for i, d := range docs {
		if d.Excluded || !d.Hidden || d.Parent == "" {
			continue
		}
		// byID contains only indexed, non-excluded docs. A non-hidden
		// parent is included in the family but is always its root. Never
		// link a visible doc itself as a hidden descendant.
		if p, ok := byID[d.Parent]; ok {
			fs.parent[i] = p
			fs.children[p] = append(fs.children[p], i)
			uf.union(i, p)
			continue
		}
		v, ok := missing[d.Parent]
		if !ok {
			v = uf.add()
			missing[d.Parent] = v
		}
		uf.union(i, v)
	}
	for i := range fs.children {
		sort.Slice(fs.children[i], func(a, b int) bool {
			return docLess(docs, fs.children[i][a], fs.children[i][b])
		})
	}

	groups := make(map[int][]int)
	groupVirtual := make(map[int]bool)
	for i, d := range docs {
		if d.Excluded {
			continue
		}
		root := uf.find(i)
		groups[root] = append(groups[root], i)
	}
	for _, v := range missing {
		groupVirtual[uf.find(v)] = true
	}
	ordered := make([][]int, 0, len(groups))
	for _, members := range groups {
		sort.Slice(members, func(i, j int) bool { return docLess(docs, members[i], members[j]) })
		ordered = append(ordered, members)
	}
	sort.Slice(ordered, func(i, j int) bool {
		return docLess(docs, ordered[i][0], ordered[j][0])
	})
	for _, members := range ordered {
		fi := len(fs.families)
		for _, v := range members {
			fs.byDoc[v] = fi
		}
		fs.families = append(fs.families, fs.makeFamily(fi, members, groupVirtual[uf.find(members[0])]))
	}
	return fs
}

// makeFamily chooses an indexed root, a virtual missing-parent root, or a
// deterministic cycle root. Valid trees have exactly one indexed terminal;
// the extra choices only define behavior for damaged metadata.
func (fs *familySet) makeFamily(fi int, members []int, virtual bool) family {
	f := family{members: members, root: -1}
	// Components connected only through a virtual missing-parent node must
	// remain orphans, even if another component has a visible/indexed root.
	// Determine that from the union-find membership rather than borrowing a
	// root from an unrelated component.
	var terminals, indexed []int
	for _, v := range members {
		if fs.parent[v] >= 0 {
			continue
		}
		terminals = append(terminals, v)
		if !fs.docs[v].Hidden || fs.docs[v].Parent == "" {
			indexed = append(indexed, v)
		}
		// A visible doc is a root even if malformed metadata also gives it
		// a Parent link; it must not be treated as a hidden descendant.
	}
	if virtual {
		// A virtual missing-parent component has no indexed root. Use its
		// terminal missing Parent ID (normally shared by all terminals).
		f.missingParent = fs.docs[members[0]].Parent
		for _, v := range members {
			if fs.parent[v] < 0 && fs.docs[v].Parent < f.missingParent {
				f.missingParent = fs.docs[v].Parent
			}
		}
	} else if len(indexed) > 0 {
		// Prefer a visible terminal, then a hidden doc with no Parent.
		// This is the root reached by following hidden links upward.
		f.root = indexed[0]
		for _, v := range indexed[1:] {
			if docLess(fs.docs, v, f.root) {
				f.root = v
			}
		}
	} else if len(terminals) > 0 {
		// All terminals in a normal orphan component name the same missing
		// ID. Min makes even malformed mixed metadata deterministic.
		f.missingParent = fs.docs[terminals[0]].Parent
		for _, v := range terminals[1:] {
			if fs.docs[v].Parent < f.missingParent {
				f.missingParent = fs.docs[v].Parent
			}
		}
	} else {
		f.root = fs.cycleRoot(members)
	}
	fs.setDepth(fi, &f)
	f.order = append([]int(nil), members...)
	sort.Slice(f.order, func(i, j int) bool { return fs.versionLess(f.order[i], f.order[j]) })
	f.current = f.order[0]
	f.setTitle(fs.docs)
	return f
}

// cycleRoot returns the smallest-path member of a directed cycle. If the
// component also contains trees feeding the cycle, those are not preferred.
func (fs *familySet) cycleRoot(members []int) int {
	inCycle := make(map[int]bool)
	for _, start := range members {
		seen := make(map[int]int)
		for cur := start; cur >= 0; {
			if at, ok := seen[cur]; ok {
				for v, pos := range seen {
					if pos >= at {
						inCycle[v] = true
					}
				}
				break
			}
			seen[cur] = len(seen)
			cur = fs.parent[cur]
		}
	}
	root := -1
	for v := range inCycle {
		if root < 0 || docLess(fs.docs, v, root) {
			root = v
		}
	}
	if root < 0 {
		root = members[0]
	}
	return root
}

func (fs *familySet) setDepth(fi int, f *family) {
	queue := make([]int, 0, len(f.members))
	if f.root >= 0 {
		fs.depth[f.root] = 0
		queue = append(queue, f.root)
	} else {
		for _, v := range f.members {
			if fs.parent[v] < 0 {
				fs.depth[v] = 0
				queue = append(queue, v)
			}
		}
	}
	for len(queue) > 0 {
		v := queue[0]
		queue = queue[1:]
		for _, child := range fs.children[v] {
			if fs.byDoc[child] != fi || fs.depth[child] >= 0 {
				continue
			}
			fs.depth[child] = fs.depth[v] + 1
			queue = append(queue, child)
		}
	}
	// Malformed components may contain nodes unreachable from the chosen
	// root. They still get deterministic tie-breaking, never a loop.
	for _, v := range f.members {
		if fs.depth[v] < 0 {
			fs.depth[v] = len(f.members) + v
		}
	}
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

func (fs *familySet) singleVersion() bool { return fs.active == len(fs.families) }

// chain returns indexed ancestors of v, root first, ending at v. The visited
// set makes damaged cycles safe. A virtual missing-parent root contributes
// no file and therefore no timeline rows.
func (fs *familySet) chain(fi, v int) []int {
	f := &fs.families[fi]
	var reverse []int
	seen := make(map[int]bool, len(f.members))
	for cur := v; cur >= 0 && len(reverse) <= len(f.members); {
		if seen[cur] {
			break
		}
		seen[cur] = true
		reverse = append(reverse, cur)
		if cur == f.root {
			break
		}
		cur = fs.parent[cur]
	}
	out := make([]int, len(reverse))
	for i := range reverse {
		out[len(reverse)-1-i] = reverse[i]
	}
	return out
}

type rowKey struct {
	fingerprint uint64
	role        provider.Role
	time        time.Time
}

func makeRowKey(r rowEntry) rowKey {
	return rowKey{fingerprint: r.Fingerprint, role: r.Role, time: r.Time.UTC().Round(0)}
}

type timelineRow struct {
	doc int
	row rowEntry
	key rowKey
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
func (fs *familySet) timeline(ctx context.Context, src *segment, loader *rowLoader, fi, v int) ([]timelineRow, error) {
	chain := fs.chain(fi, v)
	if len(chain) == 1 {
		rows, err := loader.load(ctx, v)
		if err != nil {
			return nil, err
		}
		out := make([]timelineRow, len(rows))
		for idx, r := range rows {
			out[idx] = timelineRow{doc: v, row: r, key: makeRowKey(r)}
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
		for idx, r := range rows {
			if copied[makeRowKey(r)] {
				lastCopied = idx
			}
		}
		forkID := src.first[d] + uint32(src.docs[d].ForkPoint)
		next := make(map[rowKey]bool)
		group := make([]timelineRow, 0, len(rows))
		for idx, r := range rows {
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
			group = append(group, timelineRow{doc: d, row: r, key: key})
		}
		// Mark after processing the whole file so identical rows inside one
		// file are not deduplicated.
		for _, r := range group {
			seen[r.key] = true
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

func timelineMatches(rows []timelineRow, sets []bitset, mode Mode) []timelineRow {
	var out []timelineRow
	for _, r := range rows {
		match := false
		if mode == ModeMessages {
			match = true
			for _, set := range sets {
				if !set.has(r.row.MsgID) {
					match = false
					break
				}
			}
		} else {
			for _, set := range sets {
				if set.has(r.row.MsgID) {
					match = true
					break
				}
			}
		}
		if match {
			out = append(out, r)
		}
	}
	return out
}

func timelineHasAllTokens(rows []timelineRow, sets []bitset) bool {
	for _, set := range sets {
		found := false
		for _, r := range rows {
			if set.has(r.row.MsgID) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func unseenTimelineRows(rows []timelineRow, shown map[rowKey]bool) []timelineRow {
	out := make([]timelineRow, 0, len(rows))
	for _, r := range rows {
		if !shown[r.key] {
			out = append(out, r)
		}
	}
	return out
}

func markTimelineRowsShown(shown map[rowKey]bool, rows []timelineRow) {
	for _, r := range rows {
		shown[r.key] = true
	}
}

type familyCandidate struct {
	fi, v int
	rows  []timelineRow
}

func (c familyCandidate) match(src *segment, fs *familySet) SessionMatch {
	m := SessionMatch{Doc: fs.sessionDoc(c.fi, c.v), Hits: make([]HitRef, 0, len(c.rows))}
	for _, r := range c.rows {
		m.Hits = append(m.Hits, timelineHitRef(src, r))
	}
	m.Count = len(m.Hits)
	return m
}

// runFamilyQuery evaluates postings first and loads rows only for families
// with a possible hit. The loader is shared by all timelines in the query.
func runFamilyQuery(ctx context.Context, src *segment, q Query, tokens []string, fs *familySet) (Result, error) {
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
	docOf := func(id uint32) int {
		return sort.Search(len(src.docs), func(d int) bool { return src.first[d+1] > id })
	}
	directHit := make([]bool, len(src.docs))
	if q.Mode == ModeMessages {
		hits := sets[0].clone()
		for _, set := range sets[1:] {
			hits.and(set)
		}
		hits.each(func(id uint32) { directHit[docOf(id)] = true })
	} else {
		for _, set := range sets {
			set.each(func(id uint32) { directHit[docOf(id)] = true })
		}
	}

	loader := &rowLoader{src: src, cache: make(map[int][]rowEntry)}
	var candidates []familyCandidate
	for fi := range fs.families {
		if err := ctx.Err(); err != nil {
			return Result{}, err
		}
		f := &fs.families[fi]
		hasHit := false
		for _, v := range f.members {
			hasHit = hasHit || directHit[v]
		}
		if !hasHit {
			continue
		}
		shown := make(map[rowKey]bool)
		eligible := func(v int) bool { return sameCWD(q.CWD, src.docs[v].CWD) }
		timelineFor := func(v int) ([]timelineRow, error) {
			return fs.timeline(ctx, src, loader, fi, v)
		}
		if q.Mode == ModeMessages {
			if eligible(f.current) {
				rows, err := timelineFor(f.current)
				if err != nil {
					return Result{}, err
				}
				hits := unseenTimelineRows(timelineMatches(rows, sets, q.Mode), shown)
				if len(hits) > 0 {
					candidates = append(candidates, familyCandidate{fi: fi, v: f.current, rows: hits})
					markTimelineRowsShown(shown, hits)
				}
			}
			for _, v := range f.order[1:] {
				if !eligible(v) {
					continue
				}
				rows, err := timelineFor(v)
				if err != nil {
					return Result{}, err
				}
				hits := unseenTimelineRows(timelineMatches(rows, sets, q.Mode), shown)
				if len(hits) > 0 {
					candidates = append(candidates, familyCandidate{fi: fi, v: v, rows: hits})
					markTimelineRowsShown(shown, hits)
				}
			}
			continue
		}

		// A matching current version suppresses every older row. Otherwise
		// older versions are returned in recency order with new hits only.
		if eligible(f.current) {
			rows, err := timelineFor(f.current)
			if err != nil {
				return Result{}, err
			}
			if timelineHasAllTokens(rows, sets) {
				candidates = append(candidates, familyCandidate{fi: fi, v: f.current, rows: timelineMatches(rows, sets, q.Mode)})
				continue
			}
		}
		for _, v := range f.order[1:] {
			if !eligible(v) {
				continue
			}
			rows, err := timelineFor(v)
			if err != nil {
				return Result{}, err
			}
			if !timelineHasAllTokens(rows, sets) {
				continue
			}
			hits := unseenTimelineRows(timelineMatches(rows, sets, q.Mode), shown)
			if len(hits) == 0 {
				continue
			}
			candidates = append(candidates, familyCandidate{fi: fi, v: v, rows: hits})
			markTimelineRowsShown(shown, hits)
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
	res.Sessions = make([]SessionMatch, 0, len(candidates))
	for _, candidate := range candidates {
		res.Sessions = append(res.Sessions, candidate.match(src, fs))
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
