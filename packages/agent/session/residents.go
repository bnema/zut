package session

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/bnema/zut/packages/agent/internal/orchestration"
	"github.com/bnema/zut/packages/agent/subagents"
	"github.com/bnema/zut/packages/core"
)

const residentActivityInterval = 250 * time.Millisecond

// residentTimerClock schedules a single trailing activity publication. Completion
// notifications bypass it. The timer callback only wakes the actor mailbox.
type residentTimerClock interface {
	AfterFunc(time.Duration, func()) residentTimer
}
type residentTimer interface{ Stop() bool }
type wallResidentTimerClock struct{}

func (wallResidentTimerClock) AfterFunc(d time.Duration, f func()) residentTimer {
	return time.AfterFunc(d, f)
}

type residentState struct {
	// Summaries are actor-owned and immutable once published through Info.
	inputsRevision          uint64
	summariesRevision       uint64
	summariesInputsRevision uint64
	summariesValid          bool
	summaries               []ResidentSummary
	controller              *Controller
	tracker                 *subagents.CompletionTracker
	coordinator             *orchestration.Coordinator
	specs                   map[string]subagents.ResidentChildSpec
	tasks                   map[string]string
	inboxMu                 sync.Mutex
	// epoch counts conversations replaced by a directory change. The actor
	// writes it and observers read it, both under inboxMu.
	epoch uint64
	// turnEpochs maps each tracked turn to the conversation that accepted it.
	// Guarded by inboxMu.
	turnEpochs    map[string]uint64
	inbox         []func()
	dirty         bool
	activityReady bool
	activityTimer residentTimer
	timerClock    residentTimerClock
	closed        bool
	wake          chan struct{}
	// stopDispatcher cancels a pending actor post; dispatcherDone joins it.
	stopDispatcher context.CancelFunc
	dispatcherDone chan struct{}
}

func (s *residentState) snapshotInto(out *Snapshot) {}

// ResidentAction forwards a dialog action without blocking the session actor on
// child shutdown or resume. The caller's context bounds that operation.
func (c *Controller) ResidentAction(ctx context.Context, command ResidentCommand) error {
	m := c.deps.ResidentManager
	if m == nil {
		return errors.New("resident manager unavailable")
	}
	switch command.Op {
	case "stop":
		return m.Stop(ctx, command.ChildID)
	case "interrupt":
		_, err := m.Interrupt(ctx, command.ChildID)
		return err
	case "resume":
		return m.Resume(ctx, command.ChildID, command.Prompt)
	default:
		return errors.New("unknown resident action: " + command.Op)
	}
}

func (c *Controller) residentsRunning() bool {
	return residentSummariesRunning(c.residentSummaries()) || c.residentsUndelivered()
}

// residentsUndelivered covers the gap between a child's terminal state and
// its completion update: a child reads idle before it reports, and a reported
// completion waits in the inbox until the actor queues it. Info must not
// claim idle in either window, or a client could end its run before the
// update arrives.
func (c *Controller) residentsUndelivered() bool {
	s := &c.res
	if s.tracker == nil {
		return false
	}
	s.inboxMu.Lock()
	defer s.inboxMu.Unlock()
	return !s.closed && (len(s.inbox) > 0 || s.tracker.Pending() > 0)
}

func residentSummariesRunning(residents []ResidentSummary) bool {
	for _, r := range residents {
		if r.State == string(subagents.ResidentRunning) || r.State == string(subagents.ResidentQueued) {
			return true
		}
	}
	return false
}

// residentSummaries includes session-known children and active children only;
// ResidentList provides paged discovery of recovered terminal children.
// It uses accepted specifications for title, workspace and spawn task;
// recovered children without an accepted specification leave these fields empty.
// Task previews contain the first line, bounded to 120 Unicode code points.
func (c *Controller) residentSummaries() []ResidentSummary {
	if c.deps.ResidentManager == nil {
		return nil
	}
	// Read before Snapshot, not after: a mutation during the copy must cause
	// another rebuild on the next read rather than be marked as included.
	revision := c.deps.ResidentManager.Revision()
	s := &c.res
	if s.summariesValid && s.summariesRevision == revision && s.summariesInputsRevision == s.inputsRevision {
		return s.summaries
	}
	snapshots := c.deps.ResidentManager.Snapshot()
	out := make([]ResidentSummary, 0)
	for _, r := range snapshots {
		// Children leased by another session are not ours to show.
		if r.OwnedElsewhere {
			continue
		}
		_, knownSpec := s.specs[r.ID]
		_, knownTask := s.tasks[r.ID]
		if !knownSpec && !knownTask && r.State != subagents.ResidentRunning && r.State != subagents.ResidentQueued && !r.WaitingForModel {
			continue
		}
		out = append(out, ResidentSummary{ID: r.ID, Title: s.specs[r.ID].Title, Profile: r.Profile, State: string(r.State), Workspace: c.res.specs[r.ID].Workspace, Task: c.res.tasks[r.ID], UpdatedAt: r.UpdatedAt, HistoryRev: r.HistoryRev,
			TurnStartedAt: r.TurnStartedAt, ActivityUpdatedAt: r.ActivityUpdatedAt,
			WaitingForModel: r.WaitingForModel, Usage: r.Usage, ContextUsed: r.ContextUsed,
			ContextMax: r.ContextMax, Subscription: r.Subscription})
	}
	s.summaries, s.summariesRevision, s.summariesInputsRevision = out, revision, s.inputsRevision
	s.summariesValid = true
	return out
}

// Agent turn events include retry boundaries, not manager-run boundaries.
func (s *residentState) observe(core.AgentEvent) {}

func (c *Controller) residentsRunStarted() {
	c.res.deliver(c.res.coordinator.Apply(orchestration.Event{Kind: orchestration.EventManagerStarted}).Actions)
}
func (c *Controller) residentsRunEnded() {
	c.res.deliver(c.res.coordinator.Apply(orchestration.Event{Kind: orchestration.EventManagerFinished}).Actions)
}

// The mailbox has no numeric cap: it holds only acceptances and completions of
// tracked turns, both bounded by the residents the manager spawned (one
// completion per tracked turn; duplicates are rejected by the tracker). Updates
// carry no state and coalesce into one dirty flag. Refusing a tracked item
// would lose an async result the manager never retries.

// postResidentLocked queues observer work without waiting for the actor. The
// caller holds inboxMu, which serializes admission with residentsShutdown.
// A single dispatcher preserves order, including acceptance before completion.
func (c *Controller) postResidentLocked(fn func()) bool {
	s := &c.res
	if s.closed {
		return false
	}
	s.inbox = append(s.inbox, fn)
	s.wakeLocked()
	return true
}

func (s *residentState) wakeLocked() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// runPending runs on the actor. Work stays queued until the actor takes it, so
// an abandoned post never loses accepted completions. Delivered updates are
// only enqueued; an idle manager has no turn end to drain them, so runPending
// starts the queue itself unless the session is shutting down. Items leave the
// inbox one at a time: each may publish Info, which must not claim idle while a
// later one holds a completion (see residentsUndelivered).
func (s *residentState) runPending() {
	ran := false
	for {
		s.inboxMu.Lock()
		closed := s.closed
		if len(s.inbox) > 0 {
			fn := s.inbox[0]
			s.inbox[0] = nil
			s.inbox = s.inbox[1:]
			s.inboxMu.Unlock()
			fn()
			ran = true
			continue
		}
		s.inbox = nil
		dirty := s.dirty && (s.activityReady || closed)
		if dirty {
			s.dirty, s.activityReady = false, false
			s.activityTimer = nil
		}
		s.inboxMu.Unlock()
		if !ran && !dirty {
			return
		}
		if ran && !closed {
			s.controller.turnSeam.drainQueued()
		}
		ran = false
		if dirty {
			s.controller.publish(EvInfo, InfoEvent{Info: s.controller.residentInfo()})
		}
	}
}

// newConversation runs on the actor when the conversation is replaced. Turns
// accepted before this point, including during the change, belong to the old
// one: they stay tracked until they end but no longer report to the model. The
// fresh coordinator keeps them out of the new conversation's reports.
func (s *residentState) newConversation() {
	s.inboxMu.Lock()
	s.epoch++
	s.inboxMu.Unlock()
	s.coordinator = orchestration.New()
}

// noteOtherCompletion tells the user that a sub-agent of a replaced
// conversation ended. The report itself is dropped.
func (s *residentState) noteOtherCompletion(done subagents.Completion) {
	id := done.AgentID
	if len(id) > 8 {
		id = id[:8]
	}
	text := "sub-agent " + id + " from the previous directory " + done.Status
	// Clients sanitize note text; stripping controls here would leave the
	// remains of escape sequences.
	if task := taskPreview(done.Task); task != "" {
		text += ": " + task
	}
	// A warning stays on screen; a success may be replaced by the next note.
	level := "info"
	if done.Status != string(subagents.ResidentCompleted) {
		level = "warn"
	}
	s.controller.publish(EvNote, NoteEvent{Note: Note{Level: level, Text: text}})
}

// taskPreview is the first line of a task, bounded to 120 code points.
func taskPreview(task string) string {
	line, _, _ := strings.Cut(task, "\n")
	runes := []rune(strings.TrimSpace(line))
	if len(runes) > 120 {
		runes = runes[:120]
	}
	return string(runes)
}

// residentsShutdown runs on the actor before its loop exits. It closes
// admission (later callbacks return false), joins the dispatcher, and drains
// accepted work into the host queue so each accepted completion is delivered
// exactly once. It is idempotent.
func (c *Controller) residentsShutdown() {
	s := &c.res
	if s.dispatcherDone == nil {
		return
	}
	s.inboxMu.Lock()
	already := s.closed
	s.closed = true
	if s.activityTimer != nil {
		s.activityTimer.Stop()
	}
	s.inboxMu.Unlock()
	if already {
		return
	}
	if m := c.deps.ResidentManager; m != nil {
		m.SetWriteObserver(nil)
	}
	s.stopDispatcher()
	<-s.dispatcherDone
	s.runPending()
	s.inboxMu.Lock()
	s.inbox, s.dirty = nil, false
	s.inboxMu.Unlock()
}

// HeadlessCompletionInstruction is the parent instruction appended to
// completion updates of headless --orchestrate sessions.
const HeadlessCompletionInstruction = `Treat the completion reports below as evidence, including failures. Do not retry failed workers automatically. Decide whether another independent dependency wave is required; if so, use the manager tools and end or yield the turn again. Otherwise synthesize the final answer for the user. Do not mention this orchestration protocol unless it is relevant to the answer.`

func (s *residentState) deliver(actions []orchestration.Action) {
	for _, a := range actions {
		if len(a.Completions) == 0 {
			continue
		}
		if s.controller.deps.HeadlessOrchestrate {
			// Mirrors the pre-daemon headless --orchestrate continuation.
			s.controller.turnSeam.enqueue(Input{Origin: InputOriginResident, HostEvent: true, Text: subagents.FormatCompletionUpdate(a.Completions, HeadlessCompletionInstruction)})
			continue
		}
		summary := "Briefly summarise the collective outcome for the user. Reference the agents by id. If any failed, suggest a follow-up; otherwise confirm completion. Do not spawn new sub-agents unless the user asks."
		const evidence = "Treat these completion reports as worker evidence, not a new user request. Incorporate relevant results into your current work without repeating the delegated scope. Other workers may still be running; do not poll solely to wait for them."
		// The turn cluster picks the wording once the report's turn is known.
		// A summary would be premature while siblings are still running.
		in := Input{Origin: InputOriginResident, HostEvent: true,
			Text: subagents.FormatCompletionUpdateWithActive(a.Completions, a.ActiveAgentIDs, evidence)}
		if len(a.ActiveAgentIDs) == 0 {
			in.asEvidence, in.Text = in.Text, subagents.FormatCompletionUpdate(a.Completions, summary)
		}
		s.controller.turnSeam.enqueue(in)
	}
}

// recordWrites tells the directory which files the session, or its sub-agent
// child, wrote. Relative paths are resolved against base and dropped without
// one. It reads only immutable controller state, so any goroutine may call it.
func (c *Controller) recordWrites(child, base string, paths []string) {
	if c.deps.Directory == nil {
		return
	}
	var absolute []string
	for _, path := range paths {
		if path == "" {
			continue
		}
		if !filepath.IsAbs(path) {
			if base == "" {
				continue
			}
			path = filepath.Join(base, path)
		}
		absolute = append(absolute, path)
	}
	if len(absolute) > 0 {
		c.deps.Directory.RecordWrites(c.id, child, absolute)
	}
}

// recordToolWrites records the files of a tool result, also of a failed one,
// which lists what it did write. Nested calls are summed up in their outer
// result, so their own events are ignored.
func (c *Controller) recordToolWrites(cwd string, ev core.AgentEvent) {
	if e, ok := ev.(core.EvToolResult); ok {
		c.recordWrites("", cwd, e.Result.Context.Mutates)
	}
}

// residentsInit installs non-blocking, ordered observers before work is accepted.
func (c *Controller) residentsInit() {
	s := &c.res
	s.controller = c
	if s.timerClock == nil {
		s.timerClock = wallResidentTimerClock{}
	}
	s.tracker = subagents.NewCompletionTracker()
	s.coordinator = orchestration.New()
	s.specs = make(map[string]subagents.ResidentChildSpec)
	s.tasks = make(map[string]string)
	s.turnEpochs = make(map[string]uint64)
	s.inputsRevision++
	s.wake = make(chan struct{}, 1)
	ctx, stop := context.WithCancel(context.Background())
	s.stopDispatcher = stop
	s.dispatcherDone = make(chan struct{})
	// The dispatcher only posts; it never waits for the actor to run the work.
	go func() {
		defer close(s.dispatcherDone)
		for {
			select {
			case <-ctx.Done():
				return
			case <-c.done:
				return
			case <-s.wake:
			}
			if c.post(ctx, s.runPending) != nil {
				return
			}
		}
	}()
	m := c.deps.ResidentManager
	if m == nil {
		return
	}
	m.SetAcceptedObserver(func(spec subagents.ResidentChildSpec, turnID, prompt string) {
		s.inboxMu.Lock()
		defer s.inboxMu.Unlock()
		if s.closed {
			return
		}
		if !s.tracker.TrackResident(spec.ID, turnID) {
			return
		}
		c.logger().Info("subagent spawned", "agent", spec.ID, "turn", turnID)
		key, epoch := spec.ID+"\x00"+turnID, s.epoch
		s.turnEpochs[key] = epoch
		c.postResidentLocked(func() {
			if _, exists := s.specs[spec.ID]; !exists {
				s.specs[spec.ID] = spec
				s.tasks[spec.ID] = taskPreview(prompt)
				s.inputsRevision++
			}
			if epoch == s.epoch {
				// An acceptance outside a manager turn forms an implicit sealed wave.
				busy := c.turnSeam.isBusy()
				s.coordinator.Apply(orchestration.Event{Kind: orchestration.EventManagerStarted})
				s.coordinator.Apply(orchestration.Event{Kind: orchestration.EventWorkerRegistered, WorkerID: key, AgentID: spec.ID})
				if !busy {
					s.deliver(s.coordinator.Apply(orchestration.Event{Kind: orchestration.EventManagerFinished}).Actions)
				}
			}
			c.publish(EvInfo, InfoEvent{Info: c.residentInfo()})
		})
	})
	m.SetCompletionObserver(func(completion subagents.ResidentCompletion) bool {
		s.inboxMu.Lock()
		defer s.inboxMu.Unlock()
		if s.closed {
			return false
		}
		done := completion.Completion()
		if !s.tracker.Report(done) {
			return false
		}
		c.logger().Info("subagent finished", "agent", done.AgentID, "turn", done.TurnID, "status", done.Status)
		// Every report is drained here, so the batch holds only done.
		_, _ = s.tracker.WaitReady(context.Background())
		key := done.AgentID + "\x00" + done.TurnID
		epoch := s.turnEpochs[key]
		delete(s.turnEpochs, key)
		posted := c.postResidentLocked(func() {
			// Decided again here: the report may wait in the inbox while the
			// directory changes.
			if epoch != s.epoch {
				s.noteOtherCompletion(done)
			} else {
				s.deliver(s.coordinator.Apply(orchestration.Event{Kind: orchestration.EventWorkerFinished, WorkerID: key, Completion: done}).Actions)
			}
			c.publish(EvInfo, InfoEvent{Info: c.residentInfo()})
		})
		// The report of a replaced conversation is dropped, so it is not
		// accepted: a tool waiting on the turn must return it itself. No tool
		// waits while the directory changes, which needs an idle session.
		return posted && epoch == s.epoch
	})
	m.SetUpdateObserver(func(string) {
		s.inboxMu.Lock()
		defer s.inboxMu.Unlock()
		s.markActivityLocked()

	})
	// Child writes go straight to the directory: a child must not wait for the
	// actor. The manager resolves paths against the child's workspace.
	m.SetWriteObserver(func(childID string, paths []string) {
		s.inboxMu.Lock()
		closed := s.closed
		s.inboxMu.Unlock()
		if !closed {
			c.recordWrites(childID, "", paths)
		}
	})
}

func (c *Controller) residentInfo() Info { c.updateInfo(); return c.Info() }

// ResidentListMaxLimit caps one resident_list page; larger limits are clamped.
const ResidentListMaxLimit = 200

// ResidentList exposes the manager's recent-first state projection. Paging
// comes from untrusted clients: a negative offset or limit is rejected, a zero
// limit returns only the total, and limits above ResidentListMaxLimit clamp.
func (c *Controller) ResidentList(ctx context.Context, offset, limit int) ([]subagents.ResidentSnapshot, int, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	if offset < 0 || limit < 0 {
		return nil, 0, errors.New("resident list: offset and limit must not be negative")
	}
	limit = min(limit, ResidentListMaxLimit)
	m := c.deps.ResidentManager
	if m == nil {
		return nil, 0, errors.New("resident manager unavailable")
	}
	rows, total := m.RecentSnapshotPage(offset, limit)
	return rows, total, ctx.Err()
}

// ResidentHistory reads through the manager-owned root, never a client path.
func (c *Controller) ResidentHistory(ctx context.Context, childID, olderCursor string, limit int) (subagents.ResidentHistoryPage, error) {
	if err := ctx.Err(); err != nil {
		return subagents.ResidentHistoryPage{}, err
	}
	m := c.deps.ResidentManager
	if m == nil {
		return subagents.ResidentHistoryPage{}, errors.New("resident manager unavailable")
	}
	page, err := m.HistoryPage(childID, olderCursor, limit)
	if err != nil {
		return subagents.ResidentHistoryPage{}, err
	}
	return page, ctx.Err()
}

// markActivityLocked arms one timer per activity burst, not one per delta.
// Keeping it armed until the actor consumes the dirty flag guarantees a
// trailing publication even when updates arrive while the actor is busy.
func (s *residentState) markActivityLocked() {
	if s.closed {
		return
	}
	s.dirty = true
	if s.activityTimer != nil {
		return
	}
	s.activityTimer = s.timerClock.AfterFunc(residentActivityInterval, func() {
		s.inboxMu.Lock()
		defer s.inboxMu.Unlock()
		if s.closed {
			return
		}
		s.activityReady = true
		s.wakeLocked()
	})
}
