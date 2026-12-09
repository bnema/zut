package modes

import (
	"context"
	"errors"
	"time"

	"github.com/bnema/zut/packages/agent/internal/sessionindex"
	"github.com/bnema/zut/packages/tui"
)

const (
	// finderSearchDebounce delays searches triggered by query edits so a
	// burst of keystrokes runs one search.
	finderSearchDebounce = 80 * time.Millisecond
	// finderIndexRetryDelay waits for another process's index update
	// before retrying once.
	finderIndexRetryDelay = time.Second
)

// openFinderShortcut opens the finder from ctrl+f unless another dialog
// owns the screen.
func (i *Interactive) openFinderShortcut(ctx context.Context) {
	if i.confirmChildActive() {
		return
	}
	i.openFinder(ctx)
}

// openFinder opens the finder on its first tab and starts the initial search.
func (i *Interactive) openFinder(ctx context.Context) {
	i.mu.Lock()
	disabled := i.portInfo.SessionsDisabled
	i.mu.Unlock()
	if disabled {
		i.setFinderStatusErr("sessions are disabled by --no-session")
		return
	}
	var sources []finderSource
	var err error
	if i.finderSources != nil {
		sources, err = i.finderSources()
	}
	if err != nil {
		i.setFinderStatusErr("finder: " + err.Error())
		return
	}
	if len(sources) == 0 {
		i.setFinderStatusErr("finder unavailable")
		return
	}
	pins := loadFinderPins(i.sessionPins())
	i.mu.Lock()
	i.finder = newFinderModel(i.cfg.CWD, sources...)
	i.finder.glyphs = i.glyphs()
	i.finder.pins = pins
	i.finderSnippets.reset()
	act := i.finder.Open(0)
	i.mu.Unlock()
	i.dispatchFinderSearch(ctx, act, 0)
	i.startFinderIndexUpdate(ctx)
	i.loadFinderLive(ctx)
	i.invalidate()
}

func (i *Interactive) setFinderStatusErr(message string) {
	i.mu.Lock()
	i.statusErr, i.statusOK = message, ""
	i.mu.Unlock()
	i.invalidate()
}

// closeFinder closes the finder and its preview, and cancels their
// in-flight work.
func (i *Interactive) closeFinder() {
	i.mu.Lock()
	if i.finder != nil {
		i.finder.Close()
	}
	i.closeSearchReaderLocked()
	i.finderSnippets.reset()
	i.finderCard.reset()
	cancel := i.finderCancel
	i.finderCancel = nil
	i.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// handleFinderKey routes a key to the open finder and applies its action.
func (i *Interactive) handleFinderKey(ctx context.Context, k tui.Key) {
	i.mu.Lock()
	act := i.finder.HandleKey(k)
	delay := i.finderDelay
	i.mu.Unlock()
	switch act.Kind {
	case finderActionSearch:
		i.dispatchFinderSearch(ctx, act, delay)
	case finderActionClose:
		i.closeFinder()
	case finderActionOpen:
		i.finderOpenItem(act.Item)
	case finderActionPreview:
		i.finderPreviewItem(act.Item, act.Hit)
	case finderActionRename:
		i.finderRename(ctx, act.Item, act.Title)
	case finderActionDelete:
		i.finderDelete(ctx, act.Item)
	case finderActionPin:
		i.finderSetPin(ctx, act.Item, true, act.Title)
	case finderActionUnpin:
		i.finderSetPin(ctx, act.Item, false, "")
	}
	i.requestFinderSnippets(ctx)
	i.requestFinderCard(ctx)
	i.invalidate()
}

// finderPreviewItem opens the read-only preview of item on its hit (an
// index into item.Hits, -1 for none) without switching sessions. The Finder
// stays open under it: esc returns to the list.
func (i *Interactive) finderPreviewItem(item finderItem, hit int) {
	target := searchReaderTarget{focus: -1}
	i.mu.Lock()
	if i.finder != nil {
		target.terms, _ = sessionindex.ParseQuery(i.finder.Query())
	}
	i.mu.Unlock()
	if hit >= 0 && hit < len(item.Hits) {
		if ref, ok := item.Hits[hit].Ref.(sessionindex.HitRef); ok {
			target.hit = &ref
		}
	}
	i.openSearchReader(item, target)
}

// dispatchFinderSearch cancels the previous search and runs act after
// delay on a goroutine. The result is applied on the Run loop through
// loopCalls; the model drops it when a newer search superseded it.
func (i *Interactive) dispatchFinderSearch(ctx context.Context, act finderAction, delay time.Duration) {
	if act.Kind != finderActionSearch || act.Source == nil {
		return
	}
	searchCtx, cancel := context.WithCancel(ctx)
	i.mu.Lock()
	previous := i.finderCancel
	i.finderCancel = cancel
	// gen restarts with each model, so results are tied to this one.
	model := i.finder
	i.mu.Unlock()
	if previous != nil {
		previous()
	}
	go func() {
		if delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-timer.C:
			case <-searchCtx.Done():
				timer.Stop()
				return
			}
		}
		results, err := act.Source.Search(searchCtx, act.Query)
		if searchCtx.Err() != nil {
			return
		}
		apply := func() {
			i.mu.Lock()
			applied := i.finder == model && model.ApplyResults(act.Gen, act.TabID, results, err)
			i.mu.Unlock()
			if applied {
				i.requestFinderSnippets(ctx)
				i.requestFinderCard(ctx)
				i.invalidate()
			}
		}
		select {
		case i.loopCalls <- apply:
		case <-searchCtx.Done():
		}
	}()
}

// openFinderResume resumes plan directly when it ran in this directory,
// otherwise shows the resume confirmation.
func (i *Interactive) openFinderResume(plan resumePlan) {
	confirm := decideResume(plan)
	if confirm == nil {
		i.finderExecuteResume(plan, resumeChoiceResume)
		return
	}
	i.mu.Lock()
	i.finderResume = confirm
	i.mu.Unlock()
	i.invalidate()
}

// handleFinderResumeKey routes a key to the resume confirmation.
func (i *Interactive) handleFinderResumeKey(k tui.Key) {
	i.mu.Lock()
	confirm := i.finderResume
	choice := confirm.HandleKey(k)
	if choice != resumeChoiceNone {
		i.finderResume = nil
	}
	i.mu.Unlock()
	if choice == resumeChoiceCancel {
		i.finderExecuteResume(resumePlan{}, choice)
	} else if choice != resumeChoiceNone {
		i.finderExecuteResume(confirm.plan, choice)
	}
	i.invalidate()
}

// defaultFinderSources opens the session index on first use and returns
// the Sessions and Messages tabs.
func (i *Interactive) defaultFinderSources() ([]finderSource, error) {
	index, err := i.ensureFinderIndex()
	if err != nil {
		return nil, err
	}
	pins := i.sessionPins()
	return []finderSource{
		&finderSessionSource{index: index, now: time.Now, pins: pins},
		&finderMessageSource{index: index, pins: pins},
	}, nil
}

// ensureFinderIndex returns the session index, opening it on first use.
// Open runs outside i.mu; a concurrent opener's index wins.
func (i *Interactive) ensureFinderIndex() (*sessionindex.Index, error) {
	i.mu.Lock()
	index := i.finderIndex
	i.mu.Unlock()
	if index != nil {
		return index, nil
	}
	index, err := sessionindex.Open(i.sessionsRoot(), sessionindex.Options{Skip: isHiddenTranscriptMessage})
	if err != nil {
		return nil, err
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.finderIndex != nil {
		_ = index.Close()
		return i.finderIndex, nil
	}
	i.finderIndex = index
	return index, nil
}

// startFinderIndexUpdate refreshes the index in the background, shows
// progress in the finder header, and re-runs the current search when done.
// ErrBusy (another process is updating) is retried once after
// finderRetryDelay; the finder keeps searching the current generation.
func (i *Interactive) startFinderIndexUpdate(ctx context.Context) {
	i.mu.Lock()
	index := i.finderIndex
	if index == nil || i.finderUpdating {
		i.mu.Unlock()
		return
	}
	i.finderUpdating = true
	updateCtx, cancel := context.WithCancel(ctx)
	i.finderUpdateCancel = cancel
	retry := i.finderRetryDelay
	// Finder overlays (rename/delete) may clear only after an update that
	// started after them; seq records the actions this update covers.
	model := i.finder
	var seq uint64
	if model != nil {
		model.SetIndexing(true, 0, 0)
		seq = model.overlaySeq
	}
	i.mu.Unlock()

	progress := func(done, total int) {
		select {
		case i.loopCalls <- func() {
			i.mu.Lock()
			if i.finder != nil && i.finderUpdating {
				i.finder.SetIndexing(true, done, total)
			}
			i.mu.Unlock()
			i.invalidate()
		}:
		default: // progress is best-effort; never block the scan
		}
	}
	go func() {
		defer cancel()
		err := index.Update(updateCtx, progress)
		if errors.Is(err, sessionindex.ErrBusy) {
			timer := time.NewTimer(retry)
			select {
			case <-timer.C:
				err = index.Update(updateCtx, progress)
			case <-updateCtx.Done():
				timer.Stop()
				err = updateCtx.Err()
			}
		}
		finish := func() {
			i.mu.Lock()
			i.finderUpdating = false
			i.finderUpdateCancel = nil
			var act finderAction
			again := false
			if i.finder != nil {
				i.finder.SetIndexing(false, 0, 0)
				act = i.finder.Refresh()
				// An action during this update is not covered by it: keep
				// its overlay and index again.
				again = err == nil && i.finder == model && !model.ClearOverlay(seq)
			}
			i.mu.Unlock()
			if err != nil && !errors.Is(err, sessionindex.ErrBusy) && updateCtx.Err() == nil {
				i.setFinderStatusErr("finder: index update: " + err.Error())
			}
			i.dispatchFinderSearch(ctx, act, 0)
			if again {
				i.startFinderIndexUpdate(ctx)
			}
			i.invalidate()
		}
		// closeFinderIndex cancels updateCtx on shutdown, when the Run loop
		// no longer drains loopCalls.
		select {
		case i.loopCalls <- finish:
		case <-ctx.Done():
		case <-updateCtx.Done():
		}
	}()
}

// closeFinderIndex stops a running update and closes the index.
func (i *Interactive) closeFinderIndex() {
	i.mu.Lock()
	cancel := i.finderUpdateCancel
	index := i.finderIndex
	i.finderUpdateCancel = nil
	i.finderIndex = nil
	i.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if index != nil {
		_ = index.Close()
	}
}
