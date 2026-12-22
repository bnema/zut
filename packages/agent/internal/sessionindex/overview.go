package sessionindex

import (
	"context"

	"github.com/bnema/zut/packages/provider"
)

// Overview summarizes the timeline of one indexed session version.
type Overview struct {
	Doc SessionDoc
	// UserMsgs and AgentMsgs count indexed user and assistant messages.
	UserMsgs, AgentMsgs int
	// First is the first user message and Last the last assistant message.
	// Each is nil when the session has none or its row no longer matches
	// the file (see Snippets).
	First, Last *Snippet
}

// Overview returns the timeline overview of the indexed version at path. ok
// is false when path is not indexed or the index does not exist. It reads the
// timeline rows from the index and at most two rows from session files.
func (x *Index) Overview(ctx context.Context, path string) (ov Overview, ok bool, err error) {
	if err := ctx.Err(); err != nil {
		return Overview{}, false, err
	}
	x.mu.Lock()
	seg, err := x.currentLocked()
	if err != nil || seg == nil {
		x.mu.Unlock()
		return Overview{}, false, err
	}
	d := -1
	for i := range seg.docs {
		if seg.docs[i].Path == path && !seg.docs[i].Excluded {
			d = i
			break
		}
	}
	if d < 0 {
		x.mu.Unlock()
		return Overview{}, false, nil
	}
	fs := newFamilySet(seg.docs)
	fi := fs.byDoc[d]
	loader := &rowLoader{src: seg, cache: make(map[int][]rowEntry)}
	rows, err := fs.timeline(ctx, seg, loader, fi, d)
	x.mu.Unlock()
	if err != nil {
		return Overview{}, false, err
	}

	ov.Doc = fs.sessionDoc(fi, d)
	first, last := -1, -1
	for idx, r := range rows {
		switch r.row.Role {
		case provider.RoleUser:
			ov.UserMsgs++
			if first < 0 {
				first = idx
			}
		case provider.RoleAssistant:
			ov.AgentMsgs++
			last = idx
		}
	}
	var refs []HitRef
	for _, idx := range []int{first, last} {
		if idx < 0 {
			continue
		}
		refs = append(refs, timelineHitRef(seg, rows[idx]))
	}
	if len(refs) == 0 {
		return ov, true, nil
	}
	snippets, err := x.Snippets(ctx, refs)
	if err != nil {
		return Overview{}, false, err
	}
	for i := range snippets {
		sn := &snippets[i]
		if sn.Ref.Role == provider.RoleUser {
			ov.First = sn
		} else {
			ov.Last = sn
		}
	}
	return ov, true, nil
}
