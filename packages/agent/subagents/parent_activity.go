package subagents

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/bnema/zut/packages/core"
	"github.com/google/uuid"
)

// RuntimeScopePrefix marks the parent ID of children spawned by a host that had
// no session.
const RuntimeScopePrefix = "runtime:"

// ErrPruneParentOpen keeps the children of a session that is open, or that an
// open session descends from.
var ErrPruneParentOpen = errors.New("parent session is in use")

// ErrPruneOpenUnverified is the ErrPruneParentOpen of a child kept because an
// open session's lineage cannot be verified.
var ErrPruneOpenUnverified = fmt.Errorf("%w: an open session cannot be verified", ErrPruneParentOpen)

// ErrPruneParentMissing is the ErrPruneParentUnresolved of a parent that has
// no session file in the managed stores.
var ErrPruneParentMissing = fmt.Errorf("%w: it has no session file", ErrPruneParentUnresolved)

// ErrPruneParentSessionless is the ErrPruneParentUnresolved of a sessionless
// parent that may still be running.
var ErrPruneParentSessionless = fmt.Errorf("%w: it has no session", ErrPruneParentUnresolved)

// ParentResolver reports when the parent of a resident child was last active,
// counting every fork and hidden branch descending from the parent session.
// Every doubt is ErrPruneParentUnresolved, which keeps the child.
//
// Use one resolver per prune run. Not safe for concurrent use.
type ParentResolver struct {
	// SessionlessAbsent treats a "runtime:<uuid>" parent as gone. Set it only
	// when no other host can be running on this home.
	SessionlessAbsent bool
	// Unresolved counts the checks that could not verify a session parent.
	Unresolved int

	cutoff  time.Time
	lineage *core.SessionLineage
	loaded  bool
	open    []string
}

// SetOpen records the transcripts of the sessions that are open now. The check
// made before a deletion keeps the children of their lineage.
func (r *ParentResolver) SetOpen(paths []string) { r.open = paths }

// InUse returns ErrPruneParentOpen when id is an open session or an ancestor of
// one. An open transcript that cannot be read puts every parent in use, as
// ErrPruneOpenUnverified.
func (r *ParentResolver) InUse(id string) error {
	var result error
	for _, path := range r.open {
		ids, err := r.lineage.Ancestors(path)
		if err != nil {
			result = ErrPruneOpenUnverified
		} else if slices.Contains(ids, id) {
			return ErrPruneParentOpen
		}
	}
	return result
}

// NewParentResolver resolves parents in the managed session stores of home.
// Activity that no lineage accounts for (see core.SessionLineage's
// UnknownActivity) blocks every session parent when it is after cutoff.
func NewParentResolver(home string, cutoff time.Time) *ParentResolver {
	return &ParentResolver{cutoff: cutoff, lineage: core.NewSessionLineage(home)}
}

// Bind makes p use the resolver, for both its preview and its deletions.
func (r *ParentResolver) Bind(ctx context.Context, p *ResidentPruner) {
	p.ParentActivity = func(id string) (time.Time, error) {
		if isSessionless(id) {
			return r.sessionless()
		}
		if !r.loaded {
			if err := r.refresh(ctx); err != nil {
				return time.Time{}, err
			}
		}
		return r.activity(id, false)
	}
	// Each deletion lists the stores again, to find sessions created since.
	p.Prepare = func(id string) error {
		if isSessionless(id) {
			return nil
		}
		return r.refresh(ctx)
	}
	// The last check before staging only looks again at what can have changed
	// since Prepare: the directories and this parent's family.
	p.RecheckParentActivity = func(id string) (time.Time, error) {
		if isSessionless(id) {
			return r.sessionless()
		}
		if !r.lineage.Unchanged() {
			return time.Time{}, ErrPruneStale
		}
		if err := r.InUse(id); err != nil {
			return time.Time{}, err
		}
		return r.activity(id, true)
	}
}

func isSessionless(id string) bool {
	suffix, ok := strings.CutPrefix(id, RuntimeScopePrefix)
	if !ok {
		return false
	}
	parsed, err := uuid.Parse(suffix)
	return err == nil && parsed.String() == suffix
}

func (r *ParentResolver) sessionless() (time.Time, error) {
	if r.SessionlessAbsent {
		return time.Time{}, nil
	}
	// Kept by design rather than unverified: not counted.
	return time.Time{}, ErrPruneParentSessionless
}

// refresh lists the session stores. A failed listing is retried by the next
// check.
func (r *ParentResolver) refresh(ctx context.Context) error {
	err := r.lineage.Refresh(ctx)
	r.loaded = err == nil
	// Stopping says nothing about the parent.
	if ctxErr := ctx.Err(); err != nil && ctxErr != nil {
		return ctxErr
	}
	if err != nil {
		return r.unresolved()
	}
	return nil
}

// activity answers from the last listing; verify reads the headers again.
func (r *ParentResolver) activity(id string, verify bool) (time.Time, error) {
	if r.lineage.UnknownActivity().After(r.cutoff) {
		return time.Time{}, r.unresolved()
	}
	at, err := r.lineage.Activity(id, verify)
	if errors.Is(err, core.ErrSessionNotIndexed) {
		r.Unresolved++
		return time.Time{}, ErrPruneParentMissing
	}
	if err != nil {
		return time.Time{}, r.unresolved()
	}
	return at, nil
}

func (r *ParentResolver) unresolved() error {
	r.Unresolved++
	return ErrPruneParentUnresolved
}
