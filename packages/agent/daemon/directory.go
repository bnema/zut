package daemon

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/core"
)

var _ session.Directory = (*Daemon)(nil)

// List returns Info for every open session, ordered by ID.
func (d *Daemon) List(context.Context) []session.Info {
	es := d.entries()
	out := make([]session.Info, 0, len(es))
	for _, e := range es {
		out = append(out, e.h.Info())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// Tree groups open sessions by Info.RepoRoot, falling back to CWD.
func (d *Daemon) Tree(ctx context.Context) session.Tree {
	groups := map[string][]session.SessionNode{}
	var roots []string
	for _, info := range d.List(ctx) {
		root := info.RepoRoot
		if root == "" {
			root = info.CWD
		}
		if _, ok := groups[root]; !ok {
			roots = append(roots, root)
		}
		groups[root] = append(groups[root], session.SessionNode{Info: info, Residents: info.Residents})
	}
	sort.Strings(roots)
	tree := session.Tree{Workspaces: make([]session.WorkspaceNode, 0, len(roots))}
	for _, r := range roots {
		tree.Workspaces = append(tree.Workspaces, session.WorkspaceNode{RepoRoot: r, Sessions: groups[r]})
	}
	return tree
}

// maxMessagesPerPair bounds the messages two sessions may exchange, both
// directions together, until the user types in one of them.
const maxMessagesPerPair = 10

var errSendToSelf = errors.New("a session cannot send a message to itself")

// sessionPair is an unordered pair of sessions; build it with pairOf.
type sessionPair struct{ low, high session.ID }

func pairOf(a, b session.ID) sessionPair {
	if a > b {
		a, b = b, a
	}
	return sessionPair{a, b}
}

// messageBudget counts the messages of one pair since its last reset.
type messageBudget struct {
	used int
	// userInput is the latest user input of either session seen so far; a
	// later one resets used.
	userInput time.Time
}

// budgetLocked returns the budget of pair, reset when userInput is newer than
// the input it was counted from. d.mu must be held.
func (d *Daemon) budgetLocked(pair sessionPair, userInput time.Time) messageBudget {
	budget := d.budgets[pair]
	if userInput.After(budget.userInput) {
		budget = messageBudget{userInput: userInput}
	}
	return budget
}

// dropBudgetsLocked forgets the budgets of a session leaving the registry.
// d.mu must be held.
func (d *Daemon) dropBudgetsLocked(id session.ID) {
	for pair := range d.budgets {
		if pair.low == id || pair.high == id {
			delete(d.budgets, pair)
		}
	}
}

// Send validates D10 and queues text for asynchronous delivery to the
// target as an inter_session input. The sender must be attached, a target
// that is not in progress needs wake, and each pair of sessions has a message
// budget that the user's input in either one resets. Delivery never waits on
// a session loop, so a session may call Send from its own actor; a full
// delivery queue returns session.ErrBusy.
func (d *Daemon) Send(ctx context.Context, from, to session.ID, text string, wake bool) error {
	src := d.lookup(from)
	if src == nil {
		return fmt.Errorf("sender %s: %w", from, ErrUnknownSession)
	}
	info := src.h.Info()
	if info.Attach != session.AttachStateAttached {
		return session.ErrNotAttached
	}
	dst := d.lookup(to)
	if dst == nil {
		return fmt.Errorf("target %s: %w", to, ErrUnknownSession)
	}
	if from == to {
		return errSendToSelf
	}
	target := dst.h.Info()
	userInput := info.LastUserInputAt
	if target.LastUserInputAt.After(userInput) {
		userInput = target.LastUserInputAt
	}
	if !wake && !target.InProgress(d.now()) {
		// Never ask the user to wake a session the budget would refuse.
		d.mu.Lock()
		exhausted := d.budgetLocked(pairOf(from, to), userInput).used >= maxMessagesPerPair
		d.mu.Unlock()
		if exhausted {
			return session.ErrMessageBudget
		}
		return fmt.Errorf("target %s: %w", to, session.ErrTargetInactive)
	}
	// The transcript stores the sender as JSON, which rewrites invalid UTF-8;
	// the wrapper must carry the same bytes to be removable.
	title := strings.ToValidUTF8(info.Title, "\uFFFD")
	cwd := strings.ToValidUTF8(info.CWD, "\uFFFD")
	in := session.Input{
		Text:      core.SessionMessageText(core.SessionMessageSender{ID: string(from), Title: title, CWD: cwd}, text),
		HostEvent: true,
		Mode:      session.SubmitModeAuto,
		Origin:    session.InputOriginInterSession,
		From:      &session.Sender{SessionID: from, Title: title, CWD: cwd},
	}
	return d.enqueueDelivery(ctx, src, dst, userInput, in)
}

// enqueueDelivery queues in on the target's own bounded queue, starting its
// worker lazily, so a stuck target cannot delay deliveries to other targets.
// The budget is checked and consumed under the same lock as the enqueue, and
// only a queued input consumes it.
func (d *Daemon) enqueueDelivery(ctx context.Context, src, dst *entry, userInput time.Time, in session.Input) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.reg[src.id] != src {
		return fmt.Errorf("sender %s: %w", src.id, ErrUnknownSession)
	}
	if d.stoppingLocked() || d.reg[dst.id] != dst {
		return fmt.Errorf("target %s: %w", dst.id, ErrUnknownSession)
	}
	pair := pairOf(src.id, dst.id)
	budget := d.budgetLocked(pair, userInput)
	if budget.used >= maxMessagesPerPair {
		return session.ErrMessageBudget
	}
	select {
	case <-dst.h.Done():
		return fmt.Errorf("target %s: %w", dst.id, session.ErrClosed)
	default:
	}
	q := d.deliverers[dst.id]
	if q == nil {
		q = make(chan session.Input, deliveryQueueSize)
		d.deliverers[dst.id] = q
		d.goLoop(func(ctx context.Context) { d.deliveryWorker(ctx, dst, q) })
	}
	select {
	case q <- in:
		budget.used++
		d.budgets[pair] = budget
		return nil
	default:
		return fmt.Errorf("inter-session delivery queue for %s full: %w", dst.id, session.ErrBusy)
	}
}

// deliveryWorker submits queued inputs to one target until the daemon stops
// or the target ends; it unregisters its queue under d.mu before exiting so
// no input is queued to a dead worker.
func (d *Daemon) deliveryWorker(ctx context.Context, dst *entry, q chan session.Input) {
	defer func() {
		d.mu.Lock()
		if d.deliverers[dst.id] == q {
			delete(d.deliverers, dst.id)
		}
		d.mu.Unlock()
	}()
	done := dst.h.Done()
	for {
		select {
		case <-ctx.Done():
			return
		case <-done:
			return
		case in := <-q:
			sctx, cancel := context.WithTimeout(ctx, deliveryTimeout)
			if err := dst.h.Submit(sctx, in); err != nil {
				d.log.Warn("inter-session delivery failed", "session", dst.id, "err", err)
			}
			cancel()
		}
	}
}
