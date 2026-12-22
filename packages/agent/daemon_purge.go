package agent

import (
	"context"
	"errors"
	"io/fs"
	"path/filepath"
	"runtime"
	"time"

	"github.com/bnema/zut/packages/agent/daemon"
	"github.com/bnema/zut/packages/agent/subagents"
)

// openSessionGate reports the open sessions and keeps that set unchanged while
// the callback runs; *daemon.Daemon implements it.
type openSessionGate interface {
	Generation() uint64
	WithOpenSessions(func(paths []string)) error
}

// purgeSummary counts the outcome of one purge pass. unverified are the
// children kept because a lineage could not be verified, missing those whose
// parent has no session file, leftover the staging entries found from earlier
// passes. A child is counted once.
type purgeSummary struct{ deleted, failed, unverified, missing, leftover int }

// kept counts the child that err keeps because of its parent, if it is one to
// report.
func (s *purgeSummary) kept(err error) {
	switch {
	case errors.Is(err, subagents.ErrPruneParentSessionless):
	case errors.Is(err, subagents.ErrPruneParentMissing):
		s.missing++
	case errors.Is(err, subagents.ErrPruneParentUnresolved), errors.Is(err, subagents.ErrPruneOpenUnverified):
		s.unverified++
	}
}

// afterFirstSession runs purge once opened closes and the channel reconciled
// then returns closes too, unless ctx ends first. Until a session is open, the
// one a client is about to resume cannot be told apart from an abandoned one.
// Its reconciliation leases each child in turn, and the purge would skip those.
func afterFirstSession(ctx context.Context, opened <-chan struct{}, reconciled func() <-chan struct{}, purge func(context.Context)) {
	select {
	case <-opened:
	case <-ctx.Done():
		return
	}
	select {
	case <-reconciled():
		purge(ctx)
	case <-ctx.Done():
	}
}

// purgeStaleResidents makes one pass of the default `zut subagents prune` over
// home while its daemon serves. The caller holds the daemon lock. Children of
// open sessions, of their ancestors and of sessionless hosts are kept.
//
// Journals and stores are read outside the gate. Inside it, a child is detached
// only if the open sessions did not change since that read, and the child's
// files, the session directories and the parent's family are as they were read.
// No session of this daemon can open in between. Nothing outlives the call.
func purgeStaleResidents(ctx context.Context, home string, gate openSessionGate) (summary purgeSummary) {
	// Windows cannot detach a child while holding its lease.
	if runtime.GOOS == "windows" {
		return summary
	}
	defaults, err := parseSubagentsPruneOptions(nil)
	if err != nil {
		return purgeSummary{failed: 1}
	}
	cutoff, err := defaults.age.cutoff(time.Now())
	if err != nil {
		return purgeSummary{failed: 1}
	}
	parents := subagents.NewParentResolver(home, cutoff)
	pruner := subagents.ResidentPruner{Root: filepath.Join(home, "subagents"), Cutoff: cutoff}
	parents.Bind(ctx, &pruner)
	var generation uint64
	prepare := pruner.Prepare
	pruner.Prepare = func(parentID string) error {
		// Read first: a session that opens during the listing must show.
		generation = gate.Generation()
		return prepare(parentID)
	}
	pruner.Guard = func(parentID string, detach func() error) error {
		var result error
		err := gate.WithOpenSessions(func(paths []string) {
			if gate.Generation() != generation {
				result = subagents.ErrPruneStale
				return
			}
			parents.SetOpen(paths)
			// Checked before the lease too: an open session's reconciliation
			// must not find its own child owned by the purge.
			if result = parents.InUse(parentID); result == nil {
				result = detach()
			}
		})
		return errors.Join(err, result)
	}
	// The scan asks once for each child it could delete; deletions are
	// counted by their result, whatever the number of attempts.
	scanning, check := true, pruner.ParentActivity
	pruner.ParentActivity = func(id string) (time.Time, error) {
		at, err := check(id)
		if scanning {
			summary.kept(err)
		}
		return at, err
	}
	candidates, notices, err := pruner.Scan(ctx)
	scanning = false
	if err != nil {
		if ctx.Err() == nil {
			summary.failed++
		}
		return summary
	}
	for _, notice := range notices {
		if errors.Is(notice, subagents.ErrPruneLeftover) {
			summary.leftover++
		}
	}
	for _, c := range candidates {
		if ctx.Err() != nil {
			break
		}
		err := pruner.Delete(ctx, c)
		switch {
		case err == nil:
			summary.deleted++
		// First: whatever it wraps, the child is no longer where it was.
		case errors.Is(err, subagents.ErrPruneIncomplete):
			summary.failed++
		case errors.Is(err, daemon.ErrStopping), ctx.Err() != nil && errors.Is(err, ctx.Err()):
			return summary
		case errors.Is(err, subagents.ErrPruneParentUnresolved), errors.Is(err, subagents.ErrPruneOpenUnverified):
			summary.kept(err)
		case errors.Is(err, subagents.ErrResidentLeaseBusy), errors.Is(err, subagents.ErrPruneKept),
			errors.Is(err, subagents.ErrPruneParentOpen),
			errors.Is(err, fs.ErrNotExist):
		default:
			summary.failed++
		}
	}
	return summary
}
