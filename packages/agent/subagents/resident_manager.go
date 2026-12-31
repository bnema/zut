package subagents

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bnema/zut/packages/provider"
	"github.com/google/uuid"
)

// ResidentFactory is the host-owned construction boundary. It receives only
// an already-resolved non-secret specification and returns an in-process
// runtime; it never starts another zut binary.
type ResidentFactory func(ResidentChildSpec, *ResidentJournal) (ResidentRuntime, error)

type ResidentManager struct {
	// Snapshot mutation audit: map membership/recovered values advance under mu
	// in Spawn (including rollback), resumeWithTurn, Stop, and Reconcile (also
	// lease/OwnedElsewhere refresh). Child state/start/finish, journal live events
	// (usage, context, waiting, history), activity and queued-turn setters reach
	// notifyUpdate. Specs and seeded usage are fixed before child publication.
	// Runtime steers notify on admission; consumption emits journal user events,
	// and draining is followed by a terminal state update. Scheduler admission
	// affects State(), not the ResidentSnapshot projection.
	revision          atomic.Uint64
	root              string
	factory           ResidentFactory
	prepareWorkspace  func(context.Context, WorkspaceRequest) (WorkspaceHandle, error)
	mu                sync.Mutex
	lifecycleMu       sync.Mutex
	closed            bool
	children          map[string]*ResidentChild
	recovered         map[string]ResidentSnapshot
	recoveredSpec     map[string]ResidentChildSpec
	spawnedHere       map[string]bool // manager-lifetime provenance; guarded by mu
	pending           map[string]struct{}
	activeChildren    map[string]struct{}
	scheduler         *ResidentScheduler
	queueTimeout      time.Duration
	allowedRoots      []string
	dispatchMu        sync.Mutex
	onCompletion      func(ResidentCompletion) bool
	completionWaiters map[string][]chan ResidentCompletion
	onAccepted        func(ResidentChildSpec, string, string)
	onUpdate          func(string)
	onHistoryUpdate   func(string)
	onActivity        func(bool)
	onWrites          func(string, []string)
}

// Revision is a monotonic invalidation token for snapshot projections. It may
// advance more than once per operation. Read it before taking a snapshot: a
// concurrent mutation must not be stamped as already included in that snapshot.
func (m *ResidentManager) Revision() uint64 {
	if m == nil {
		return 0
	}
	return m.revision.Load()
}

// SetCompletionObserver installs the host report channel. Return true only
// when the host accepts the full report; false keeps tool waits self-contained.
func (m *ResidentManager) SetCompletionObserver(observer func(ResidentCompletion) bool) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.onCompletion = observer
	m.mu.Unlock()
}

// WatchCompletion registers for one accepted resident turn. The caller must
// register before making the turn visible, then call the returned cancel
// function if it stops waiting before completion.
func (m *ResidentManager) WatchCompletion(childID, turnID string) (<-chan ResidentCompletion, func()) {
	result := make(chan ResidentCompletion, 1)
	key := completionKey(childID, turnID)
	if m == nil || key == "" {
		close(result)
		return result, func() {}
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		close(result)
		return result, func() {}
	}
	if m.completionWaiters == nil {
		m.completionWaiters = make(map[string][]chan ResidentCompletion)
	}
	m.completionWaiters[key] = append(m.completionWaiters[key], result)
	m.mu.Unlock()
	return result, func() {
		m.mu.Lock()
		waiters := m.completionWaiters[key]
		for i, waiter := range waiters {
			if waiter == result {
				waiters = append(waiters[:i], waiters[i+1:]...)
				break
			}
		}
		if len(waiters) == 0 {
			delete(m.completionWaiters, key)
		} else {
			m.completionWaiters[key] = waiters
		}
		m.mu.Unlock()
	}
}

func (m *ResidentManager) reportCompletion(completion ResidentCompletion) {
	if m == nil {
		return
	}
	key := completionKey(completion.ChildID, completion.TurnID)
	m.mu.Lock()
	waiters := m.completionWaiters[key]
	delete(m.completionWaiters, key)
	observer := m.onCompletion
	child := m.children[completion.ChildID]
	m.mu.Unlock()
	// A dropped follow-up never ran, so it has no context of its own.
	if child != nil && !completion.NotStarted {
		live := child.Live()
		completion.Context = NewContextUsage(live.ContextUsed, live.ContextMax, live.Compactions)
	}
	// The host must accept the report before a tool wait can omit its copy.
	// Observers run without manager locks, as before.
	if observer != nil {
		completion.HostUpdate = observer(completion)
	}
	for _, waiter := range waiters {
		waiter <- completion
		close(waiter)
	}
}

// SetAcceptedObserver receives an accepted turn's ID and prompt only after
// the authoritative child.accepted record has synchronized and before it can
// be scheduled.
func (m *ResidentManager) SetAcceptedObserver(observer func(ResidentChildSpec, string, string)) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.onAccepted = observer
	m.mu.Unlock()
}

// SetUpdateObserver receives child IDs whenever their visible state or live
// projection changes. Observers run without manager or child locks and must
// return promptly.
func (m *ResidentManager) SetUpdateObserver(observer func(string)) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.onUpdate = observer
	m.mu.Unlock()
}

// SetWriteObserver receives a child ID and the files one of its tool results
// wrote, once that result is journaled. Observers run on the child's turn
// goroutine without manager or child locks and must return promptly.
func (m *ResidentManager) SetWriteObserver(observer func(childID string, paths []string)) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.onWrites = observer
	m.mu.Unlock()
}

func (m *ResidentManager) notifyWrites(childID string, paths []string) {
	m.mu.Lock()
	observer := m.onWrites
	m.mu.Unlock()
	if observer != nil {
		observer(childID, paths)
	}
}

// SetHistoryUpdateObserver receives a child ID after a finalized event is
// durably appended to its transcript. Stream deltas and state changes do not
// trigger it, so observers can safely schedule bounded history reloads.
func (m *ResidentManager) SetHistoryUpdateObserver(observer func(string)) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.onHistoryUpdate = observer
	m.mu.Unlock()
}

// SetActivityObserver receives the aggregate running-child state immediately
// and after each lifecycle transition. It does not receive stream events, so
// UI tickers can consume it without polling resident state.
func (m *ResidentManager) SetActivityObserver(observer func(active bool)) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.onActivity = observer
	active := len(m.activeChildren) > 0
	m.mu.Unlock()
	if observer != nil {
		observer(active)
	}
}

func (m *ResidentManager) notifyActivity(childID string, state ResidentState) {
	if m == nil {
		return
	}
	activeChild := state == ResidentRunning
	m.mu.Lock()
	if m.activeChildren == nil {
		m.activeChildren = make(map[string]struct{})
	}
	_, wasActive := m.activeChildren[childID]
	if activeChild {
		m.activeChildren[childID] = struct{}{}
	} else {
		delete(m.activeChildren, childID)
	}
	observer := m.onActivity
	active := len(m.activeChildren) > 0
	m.mu.Unlock()
	if wasActive != activeChild && observer != nil {
		observer(active)
	}
}

func (m *ResidentManager) notifyUpdate(childID string, historyChanged bool) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.revision.Add(1)
	observer := m.onUpdate
	historyObserver := m.onHistoryUpdate
	m.mu.Unlock()
	if observer != nil {
		observer(childID)
	}
	if historyChanged && historyObserver != nil {
		historyObserver(childID)
	}
}

// ResidentSnapshot is the manager's bounded public state projection. It
// deliberately omits prompts, provider credentials, and filesystem paths.
type ResidentSnapshot struct {
	ParentSessionID   string `json:"-"`
	ID                string
	State             ResidentState
	Profile           string
	Provider          string
	Model             string
	WorkspaceMode     WorkspaceMode
	Required          bool
	UpdatedAt         time.Time
	TurnStartedAt     time.Time
	ActivityUpdatedAt time.Time
	WaitingForModel   bool
	PendingFollowUps  int
	OwnedElsewhere    bool
	Usage             provider.Usage
	ContextUsed       int
	ContextMax        int
	Compactions       int
	Subscription      bool
	// HistoryRev changes only when finalized history is appended.
	HistoryRev uint64
}

func residentSnapshot(child *ResidentChild) ResidentSnapshot {
	if child == nil {
		return ResidentSnapshot{}
	}
	live := child.Live()
	return ResidentSnapshot{ID: child.spec.ID, ParentSessionID: child.spec.ParentSessionID, State: child.State(), Profile: child.spec.Profile,
		Provider: child.spec.Provider, Model: child.spec.Model,
		WorkspaceMode: child.spec.WorkspaceMode, Required: child.spec.Required,
		UpdatedAt: child.StateUpdatedAt(), TurnStartedAt: child.TurnStartedAt(),
		ActivityUpdatedAt: child.ActivityUpdatedAt(), WaitingForModel: live.WaitingForModel, PendingFollowUps: child.PendingFollowUps(),
		Usage: live.Usage, ContextUsed: live.ContextUsed, ContextMax: live.ContextMax, Compactions: live.Compactions, Subscription: live.Subscription,
		HistoryRev: child.HistoryRev()}
}

func NewResidentManager(root string, factory ResidentFactory) *ResidentManager {
	return NewResidentManagerWithLimit(root, 0, factory)
}

func NewResidentManagerWithLimit(root string, limit int, factory ResidentFactory) *ResidentManager {
	return NewResidentManagerWithWorkspace(root, limit, PrepareWorkspace, factory)
}

// NewResidentManagerWithPolicy applies the resident-only host policy. A zero
// queue timeout leaves accepted work queued until a scheduler slot is free.
func NewResidentManagerWithPolicy(root string, policy SubagentPolicy, factory ResidentFactory) *ResidentManager {
	return newResidentManager(root, policy, PrepareWorkspace, factory)
}

// NewResidentManagerWithWorkspace exposes the narrow allocation seam needed
// to make workspace preparation part of spawn's durable commit boundary.
func NewResidentManagerWithWorkspace(root string, limit int, prepare func(context.Context, WorkspaceRequest) (WorkspaceHandle, error), factory ResidentFactory) *ResidentManager {
	return newResidentManager(root, SubagentPolicy{MaxConcurrent: limit}, prepare, factory)
}

func newResidentManager(root string, policy SubagentPolicy, prepare func(context.Context, WorkspaceRequest) (WorkspaceHandle, error), factory ResidentFactory) *ResidentManager {
	if prepare == nil {
		prepare = PrepareWorkspace
	}
	return &ResidentManager{
		root:              root,
		factory:           factory,
		prepareWorkspace:  prepare,
		children:          make(map[string]*ResidentChild),
		recovered:         make(map[string]ResidentSnapshot),
		recoveredSpec:     make(map[string]ResidentChildSpec),
		spawnedHere:       make(map[string]bool),
		pending:           make(map[string]struct{}),
		activeChildren:    make(map[string]struct{}),
		completionWaiters: make(map[string][]chan ResidentCompletion),
		scheduler:         NewResidentScheduler(policy.MaxConcurrent),
		queueTimeout:      policy.QueueTimeout,
		allowedRoots:      append([]string(nil), policy.AllowedRoots...),
	}
}

// Spawn commits acceptance before publishing a child or starting its runner.
func (m *ResidentManager) Spawn(ctx context.Context, spec ResidentChildSpec, task string) (*ResidentChild, error) {
	if m == nil || m.factory == nil {
		return nil, errors.New("resident manager: no factory")
	}
	m.lifecycleMu.Lock()
	defer m.lifecycleMu.Unlock()
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, errors.New("resident manager: closed")
	}
	if _, exists := m.children[spec.ID]; exists {
		m.mu.Unlock()
		return nil, errors.New("resident manager: duplicate child ID")
	}
	if _, exists := m.recovered[spec.ID]; exists {
		m.mu.Unlock()
		return nil, errors.New("resident manager: child journal already exists")
	}
	if _, exists := m.pending[spec.ID]; exists {
		m.mu.Unlock()
		return nil, errors.New("resident manager: child acceptance pending")
	}
	m.pending[spec.ID] = struct{}{}
	m.mu.Unlock()
	defer func() { m.mu.Lock(); delete(m.pending, spec.ID); m.mu.Unlock() }()
	if spec.InitialTurnID == "" {
		spec.InitialTurnID = uuid.NewString()
	}
	journal, err := OpenResidentJournal(m.root, spec.ID)
	if err != nil {
		return nil, err
	}
	workspaceRoot := strings.TrimSpace(spec.RepositoryRoot)
	if workspaceRoot == "" {
		workspaceRoot = strings.TrimSpace(spec.Workspace)
	}
	if !m.workspaceAllowed(workspaceRoot) {
		_ = journal.Close()
		return nil, errors.New("resident manager: workspace is outside allowed roots")
	}
	var workspace WorkspaceHandle
	if workspaceRoot != "" || spec.WorkspaceMode == WorkspaceWorktree {
		workspace, err = m.prepareWorkspace(ctx, WorkspaceRequest{
			Mode: spec.WorkspaceMode, RepositoryRoot: workspaceRoot, StateDir: filepath.Join(m.root, spec.ID),
			AgentID: spec.ID, Base: spec.WorkspaceBase, Capture: spec.WorkspaceCapture, AllowedRoots: m.allowedRoots,
		})
		if err != nil {
			_ = journal.Close()
			return nil, fmt.Errorf("resident manager prepare workspace: %w", err)
		}
		spec.Workspace = workspace.Dir()
		spec.WorkspaceMode = workspace.Mode()
	}
	if err := journal.Accept(spec, task); err != nil {
		if workspace != nil {
			_ = workspace.Cleanup(context.Background())
		}
		_ = journal.Close()
		return nil, err
	}
	m.mu.Lock()
	accepted := m.onAccepted
	m.mu.Unlock()
	if accepted != nil {
		accepted(spec, spec.InitialTurnID, task)
	}
	runner, err := m.factory(spec, journal)
	if err != nil {
		_ = journal.RecordFailure(spec)
		_ = journal.Close()
		m.reportCompletion(ResidentCompletion{ChildID: spec.ID, TurnID: spec.InitialTurnID, Task: task, Err: err})
		return nil, err
	}
	child := newJournaledResidentChildWithWorkspace(spec, journal, workspace, m.scheduledRunner(spec.ID, runner), m.reportCompletion)
	child.setUpdateObserver(func(historyChanged bool) { m.notifyUpdate(spec.ID, historyChanged) })
	child.setStateObserver(func(state ResidentState) { m.notifyActivity(spec.ID, state) })
	child.setWriteObserver(func(paths []string) { m.notifyWrites(spec.ID, paths) })
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		// The host already tracks the accepted turn: end it as a turn that
		// never started. Record before Close, which closes the journal.
		err := errors.New("resident manager: closed")
		_ = journal.RecordTurnInterrupted(spec, spec.InitialTurnID)
		_ = child.Close(context.Background())
		m.reportCompletion(ResidentCompletion{ChildID: spec.ID, TurnID: spec.InitialTurnID, Task: task, Err: err, NotStarted: true})
		return nil, err
	}
	m.children[spec.ID] = child
	m.spawnedHere[spec.ID] = true
	m.revision.Add(1)
	m.mu.Unlock()
	if childAccepted, err := child.resumeAccepted(ctx, spec.InitialTurnID, task); err != nil {
		m.mu.Lock()
		if m.children[spec.ID] == child {
			delete(m.children, spec.ID)
			m.revision.Add(1)
		}
		m.mu.Unlock()
		_ = child.Close(context.Background())
		if !childAccepted {
			_ = journal.RecordTurnInterrupted(spec, spec.InitialTurnID)
			m.reportCompletion(ResidentCompletion{ChildID: spec.ID, TurnID: spec.InitialTurnID, Task: task, Err: err})
		}
		return nil, err
	}
	return child, nil
}

// scheduledRuntime gates each turn on a global scheduler slot. Steering needs
// no slot: it only reaches a turn that already holds one.
type scheduledRuntime struct {
	ResidentRuntime
	run ResidentTurnRunner
}

func (r scheduledRuntime) Run(ctx context.Context, prompt string) error { return r.run(ctx, prompt) }

// Close forwards to the wrapped runtime so the child can release resources
// such as language servers that the runtime owns.
func (r scheduledRuntime) Close() error { return closeResidentRuntime(r.ResidentRuntime) }

func (m *ResidentManager) scheduledRunner(childID string, runtime ResidentRuntime) ResidentRuntime {
	return scheduledRuntime{ResidentRuntime: runtime, run: m.scheduledRun(childID, runtime)}
}

func (m *ResidentManager) scheduledRun(childID string, runtime ResidentRuntime) ResidentTurnRunner {
	return func(ctx context.Context, prompt string) error {
		if ctx == nil {
			ctx = context.Background()
		}
		ticket := m.scheduler.Enqueue(childID, prompt)
		m.dispatch()
		var timeout <-chan time.Time
		var timer *time.Timer
		if m.queueTimeout > 0 {
			timer = time.NewTimer(m.queueTimeout)
			timeout = timer.C
			defer timer.Stop()
		}
		select {
		case <-ctx.Done():
			if m.scheduler.Cancel(ticket.Sequence) {
				m.dispatch()
				return ctx.Err()
			}
			// Admission won the race with cancellation. Consume the handoff
			// and release its reservation without running provider work.
			<-ticket.ready
			_ = m.scheduler.Release(childID)
			m.dispatch()
			return ctx.Err()
		case <-ticket.ready:
		case <-timeout:
			if m.scheduler.Cancel(ticket.Sequence) {
				m.dispatch()
				return fmt.Errorf("resident manager: queue timeout after %s", m.queueTimeout)
			}
			// Admission won the race with the timeout. The reservation is now
			// owned by this runner and must be released below.
			<-ticket.ready
		}
		defer func() {
			_ = m.scheduler.Release(childID)
			m.dispatch()
		}()
		return runtime.Run(ctx, prompt)
	}
}

func (m *ResidentManager) dispatch() {
	if m == nil || m.scheduler == nil {
		return
	}
	m.dispatchMu.Lock()
	defer m.dispatchMu.Unlock()
	for {
		if _, ok := m.scheduler.Admit(); !ok {
			return
		}
	}
}

// Resume synchronizes a follow-up acceptance before making it visible to the
// resident child. A disk-only child is rebuilt only for this explicit new
// prompt; reconciliation itself never constructs or replays one.
func (m *ResidentManager) Resume(ctx context.Context, childID, prompt string) error {
	_, err := m.ResumeFollowUp(ctx, childID, prompt, ResumeSteer, uuid.NewString(), nil)
	return err
}

// ResumeMode selects how a follow-up reaches a child that is running a turn.
type ResumeMode string

const (
	// ResumeSteer injects the follow-up into the running turn at its next
	// tool or model boundary. An idle child starts a new turn instead.
	ResumeSteer ResumeMode = "steer"
	// ResumeQueue runs the follow-up as a separate turn after the current one.
	ResumeQueue ResumeMode = "queue"
)

// ResumeOutcome identifies the turn that will answer a follow-up.
type ResumeOutcome struct {
	// TurnID is the new turn for a queued follow-up, or the running turn
	// that received a steered one.
	TurnID  string
	Steered bool
}

// ResumeFollowUp delivers a follow-up by mode. A steered follow-up joins the
// running turn, so it creates no new turn and no new completion. onSteered, when
// set, runs before that turn can complete so a caller can watch its completion
// without racing it. When steering is impossible, the follow-up is queued as a
// new turn named turnID.
func (m *ResidentManager) ResumeFollowUp(ctx context.Context, childID, prompt string, mode ResumeMode, turnID string, onSteered func(turnID string)) (ResumeOutcome, error) {
	if mode == "" {
		mode = ResumeSteer
	}
	if mode != ResumeSteer && mode != ResumeQueue {
		return ResumeOutcome{}, fmt.Errorf("resident manager: unknown resume mode %q", mode)
	}
	if mode == ResumeSteer && m != nil && strings.TrimSpace(prompt) != "" {
		m.lifecycleMu.Lock()
		child := m.Get(strings.TrimSpace(childID))
		if child != nil {
			steered, activeTurn, err := child.steer(ctx, prompt, onSteered)
			if err == nil && steered {
				m.lifecycleMu.Unlock()
				m.notifyUpdate(child.spec.ID, false)
				return ResumeOutcome{TurnID: activeTurn, Steered: true}, nil
			}
		}
		m.lifecycleMu.Unlock()
	}
	if strings.TrimSpace(turnID) == "" {
		turnID = uuid.NewString()
	}
	if err := m.resumeWithTurn(ctx, childID, prompt, turnID); err != nil {
		return ResumeOutcome{}, err
	}
	return ResumeOutcome{TurnID: turnID}, nil
}

// resumeWithTurn queues a follow-up turn with a caller-owned ID. The ID names the
// accepted follow-up turn in its completion, so a caller that must observe the
// outcome can subscribe with WatchCompletion before the turn can finish. The
// ID must be unique per child: replay rejects a duplicate turn.accepted record,
// so reusing one makes the journal unreplayable.
func (m *ResidentManager) resumeWithTurn(ctx context.Context, childID, prompt, turnID string) error {
	if strings.TrimSpace(turnID) == "" {
		turnID = uuid.NewString()
	}
	if m == nil {
		return errors.New("resident manager: unavailable")
	}
	m.lifecycleMu.Lock()
	defer m.lifecycleMu.Unlock()
	childID = strings.TrimSpace(childID)
	prompt = strings.TrimSpace(prompt)
	if childID == "" || prompt == "" {
		return errors.New("resident manager: child ID and prompt are required")
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return errors.New("resident manager: closed")
	}
	child := m.children[childID]
	_, recovered := m.recoveredSpec[childID]
	snapshot := m.recovered[childID]
	// A recovered foreign snapshot is advisory. Its owner may have exited since
	// Reconcile; the existing-only journal open below makes the fresh check.
	if child == nil && snapshot.OwnedElsewhere {
		recovered = true
	}
	if child == nil && recovered {
		if _, pending := m.pending[childID]; pending {
			m.mu.Unlock()
			return errors.New("resident manager: child resume pending")
		}
		m.pending[childID] = struct{}{}
	}
	m.mu.Unlock()
	if child == nil && recovered {
		defer func() { m.mu.Lock(); delete(m.pending, childID); m.mu.Unlock() }()
		journal, err := openResidentJournal(m.root, childID, false)
		if err != nil {
			if errors.Is(err, ErrResidentLeaseBusy) {
				return errors.New("resident manager: child is owned by another zut process")
			}
			return err
		}
		metadata, spec, err := reconcileOwnedResidentJournal(journal)
		if err != nil {
			_ = journal.Close()
			return err
		}
		journal.ConfigureUsage(metadata.ContextMax, metadata.Subscription)

		var workspace WorkspaceHandle
		workspaceRoot := strings.TrimSpace(spec.RepositoryRoot)
		if workspaceRoot == "" {
			workspaceRoot = strings.TrimSpace(spec.Workspace)
		}
		if !m.workspaceAllowed(workspaceRoot) {
			_ = journal.Close()
			return errors.New("resident manager: workspace is outside allowed roots")
		}
		if workspaceRoot != "" || spec.WorkspaceMode == WorkspaceWorktree {
			workspace, err = m.prepareWorkspace(ctx, WorkspaceRequest{
				Mode: spec.WorkspaceMode, RepositoryRoot: workspaceRoot, StateDir: filepath.Join(m.root, childID),
				AgentID: childID, Base: spec.WorkspaceBase, Capture: spec.WorkspaceCapture, AllowedRoots: m.allowedRoots, ExistingPath: spec.Workspace,
			})
			if err != nil {
				_ = journal.Close()
				return fmt.Errorf("resident manager rebuild workspace: %w", err)
			}
			spec.Workspace = workspace.Dir()
			spec.WorkspaceMode = workspace.Mode()
		}
		runner, err := m.factory(spec, journal)
		if err != nil {
			if workspace != nil && workspace.Mode() == WorkspaceShared {
				_ = workspace.Cleanup(context.Background())
			}
			_ = journal.Close()
			return fmt.Errorf("resident manager rebuild child: %w", err)
		}
		child = newJournaledResidentChildWithWorkspace(spec, journal, workspace, m.scheduledRunner(spec.ID, runner), m.reportCompletion)
		// Continue the stopped child's revision so it only increases within
		// this process; readers would otherwise miss a reload after resume.
		child.historyRev.Store(snapshot.HistoryRev)
		child.setUpdateObserver(func(historyChanged bool) { m.notifyUpdate(spec.ID, historyChanged) })
		child.setStateObserver(func(state ResidentState) { m.notifyActivity(spec.ID, state) })
		child.setWriteObserver(func(paths []string) { m.notifyWrites(spec.ID, paths) })
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			_ = child.Close(context.Background())
			return errors.New("resident manager: closed")
		}
		m.children[childID] = child
		delete(m.recovered, childID)
		delete(m.recoveredSpec, childID)
		m.revision.Add(1)
		m.mu.Unlock()
	}
	if child == nil {
		return errors.New("resident manager: child is not live")
	}
	if child.journal == nil {
		_, err := child.resumeAccepted(ctx, turnID, prompt)
		return err
	}
	if err := child.journal.AcceptFollowUp(child.spec, turnID, prompt); err != nil {
		return err
	}
	m.mu.Lock()
	accepted := m.onAccepted
	m.mu.Unlock()
	if accepted != nil {
		accepted(child.spec, turnID, prompt)
	}
	if childAccepted, err := child.resumeAccepted(ctx, turnID, prompt); err != nil {
		if !childAccepted {
			_ = child.journal.RecordTurnInterrupted(child.spec, turnID)
			m.reportCompletion(ResidentCompletion{ChildID: child.spec.ID, TurnID: turnID, Task: prompt, Err: err})
		}
		return err
	}
	return nil
}

func (m *ResidentManager) workspaceAllowed(root string) bool {
	if len(m.allowedRoots) == 0 || strings.TrimSpace(root) == "" {
		return true
	}
	for _, allowed := range m.allowedRoots {
		if pathWithin(root, allowed) {
			return true
		}
	}
	return false
}

// Get returns the live child only. Durable children recovered from a previous
// host are intentionally not auto-resumed.
func (m *ResidentManager) Get(childID string) *ResidentChild {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.children[childID]
}

// State reports a live child's current execution state. A child with an
// accepted turn awaiting global scheduler admission is queued, even though its
// control loop has started preparing that turn.
func (m *ResidentManager) State(childID string) (ResidentState, bool) {
	child := m.Get(childID)
	if child == nil {
		return "", false
	}
	state := child.State()
	if state == ResidentRunning && m.scheduler.Pending(childID) {
		return ResidentQueued, true
	}
	return state, true
}

// Live returns an immutable unfinished-turn snapshot for one live child. It
// never holds the manager lock while copying the child projection.
func (m *ResidentManager) Live(childID string) (ResidentLiveSnapshot, bool) {
	if m == nil {
		return ResidentLiveSnapshot{}, false
	}
	m.mu.Lock()
	child := m.children[childID]
	m.mu.Unlock()
	if child == nil {
		return ResidentLiveSnapshot{}, false
	}
	return child.Live(), true
}

// Snapshot returns copies of the live children without holding the manager
// lock while callers render or perform I/O.
func (m *ResidentManager) Snapshot() []ResidentSnapshot {
	children, _ := m.SnapshotPage(0, -1)
	return children
}

// SnapshotPage returns a bounded, ID-sorted state projection. It avoids
// materializing live snapshots that a renderer cannot display and reports the
// total so callers can page without relying on a stale full list.
func (m *ResidentManager) SnapshotPage(offset, limit int) ([]ResidentSnapshot, int) {
	if m == nil {
		return nil, 0
	}
	if offset < 0 {
		offset = 0
	}
	m.mu.Lock()
	ids := make([]string, 0, len(m.children)+len(m.recovered))
	for id := range m.recovered {
		ids = append(ids, id)
	}
	for id := range m.children {
		if _, alreadyRecovered := m.recovered[id]; !alreadyRecovered {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	total := len(ids)
	if offset >= total || limit == 0 {
		m.mu.Unlock()
		return nil, total
	}
	end := total
	if limit > 0 && limit < end-offset {
		end = offset + limit
	}
	result := make([]ResidentSnapshot, 0, end-offset)
	// Copy only the requested recovered values and live pointers. Never take
	// a child lock while holding the manager lock.
	type liveRow struct {
		index int
		child *ResidentChild
	}
	var live []liveRow
	for _, id := range ids[offset:end] {
		if child := m.children[id]; child != nil {
			live = append(live, liveRow{index: len(result), child: child})
			result = append(result, ResidentSnapshot{})
			continue
		}
		if snapshot, ok := m.recovered[id]; ok {
			result = append(result, snapshot)
		}
	}
	m.mu.Unlock()
	for _, row := range live {
		result[row.index] = residentSnapshot(row.child)
	}
	return result, total
}

// RecentSnapshotPage returns a bounded state projection ordered by the latest
// visible state transition, newest first. It is intended for the interactive
// dashboard where operators need to identify the child that just changed.
func (m *ResidentManager) RecentSnapshotPage(offset, limit int) ([]ResidentSnapshot, int) {
	if m == nil {
		return nil, 0
	}
	if offset < 0 {
		offset = 0
	}
	m.mu.Lock()
	live := make(map[string]*ResidentChild, len(m.children))
	for id, child := range m.children {
		live[id] = child
	}
	recovered := make(map[string]ResidentSnapshot, len(m.recovered))
	for id, snapshot := range m.recovered {
		recovered[id] = snapshot
	}
	m.mu.Unlock()
	ids := make([]string, 0, len(live)+len(recovered))
	for id := range recovered {
		ids = append(ids, id)
	}
	for id := range live {
		if _, recoveredAlready := recovered[id]; !recoveredAlready {
			ids = append(ids, id)
		}
	}
	snapshots := make(map[string]ResidentSnapshot, len(ids))
	for _, id := range ids {
		if child := live[id]; child != nil {
			snapshots[id] = residentSnapshot(child)
		} else {
			snapshots[id] = recovered[id]
		}
	}
	sort.Slice(ids, func(i, j int) bool {
		left, right := snapshots[ids[i]], snapshots[ids[j]]
		if !left.UpdatedAt.Equal(right.UpdatedAt) {
			return left.UpdatedAt.After(right.UpdatedAt)
		}
		return ids[i] < ids[j]
	})
	total := len(ids)
	if offset >= total || limit == 0 {
		return nil, total
	}
	end := total
	// Compare against the remaining span so a huge limit cannot overflow.
	if limit > 0 && limit < end-offset {
		end = offset + limit
	}
	result := make([]ResidentSnapshot, 0, end-offset)
	for _, id := range ids[offset:end] {
		result = append(result, snapshots[id])
	}
	return result, total
}

// ActiveSnapshotPage returns only same-host queued and running children for
// compact activity surfaces. It deliberately exposes no prompt, transcript, or path.
func (m *ResidentManager) ActiveSnapshotPage(limit int) ([]ResidentSnapshot, int) {
	if m == nil {
		return nil, 0
	}
	m.mu.Lock()
	live := make(map[string]*ResidentChild, len(m.children))
	for id, child := range m.children {
		live[id] = child
	}
	recovered := make(map[string]ResidentSnapshot, len(m.recovered))
	for id, snapshot := range m.recovered {
		recovered[id] = snapshot
	}
	m.mu.Unlock()

	result := make([]ResidentSnapshot, 0, len(live)+len(recovered))
	for _, child := range live {
		snapshot := residentSnapshot(child)
		if snapshot.State == ResidentQueued || snapshot.State == ResidentRunning {
			result = append(result, snapshot)
		}
	}
	for id, snapshot := range recovered {
		if _, exists := live[id]; exists {
			continue
		}
		if snapshot.OwnedElsewhere {
			continue
		}
		if snapshot.State == ResidentQueued || snapshot.State == ResidentRunning {
			result = append(result, snapshot)
		}
	}
	sort.Slice(result, func(i, j int) bool {
		if !result[i].UpdatedAt.Equal(result[j].UpdatedAt) {
			return result[i].UpdatedAt.After(result[j].UpdatedAt)
		}
		return result[i].ID < result[j].ID
	})
	total := len(result)
	if limit > 0 && len(result) > limit {
		result = result[:limit]
	}
	return result, total
}

// SnapshotFor returns metadata for one child without building a dashboard
// projection. It keeps child-session headers independent of the total number
// of resident children.
func (m *ResidentManager) SnapshotFor(childID string) (ResidentSnapshot, bool) {
	if m == nil {
		return ResidentSnapshot{}, false
	}
	m.mu.Lock()
	child := m.children[childID]
	recovered, ok := m.recovered[childID]
	m.mu.Unlock()
	if child != nil {
		return residentSnapshot(child), true
	}
	return recovered, ok
}

// Reconcile discovers journals left by an earlier host, repairs their bounded
// projections, and marks queued/running work interrupted. It never creates a
// live child or replays a prompt. Incompatible journals are left untouched
// and excluded from discovery. Quarantined children are skipped silently.
// Other per-child errors are returned for callers
// to surface without hiding valid sibling journals.
func (m *ResidentManager) Reconcile() []error {
	if m == nil {
		return []error{errors.New("resident manager: unavailable")}
	}
	m.lifecycleMu.Lock()
	defer m.lifecycleMu.Unlock()
	entries, err := os.ReadDir(m.root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return []error{fmt.Errorf("resident manager read root: %w", err)}
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	m.mu.Lock()
	m.recovered = make(map[string]ResidentSnapshot)
	m.revision.Add(1)
	m.recoveredSpec = make(map[string]ResidentChildSpec)
	m.mu.Unlock()
	var errs []error
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		// The old subprocess runtime stored children beneath an "agents"
		// container. Resident children are direct entries in this root. Leave
		// that legacy state untouched: it is neither read nor migrated.
		if entry.Name() == "agents" || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		childID := entry.Name()
		m.mu.Lock()
		_, live := m.children[childID]
		_, pending := m.pending[childID]
		m.mu.Unlock()
		if live || pending {
			continue
		}
		childDir := filepath.Join(m.root, childID)
		metadata, spec, reconcileErr := reconcileResidentJournalWithSpec(childDir)
		// A purge may remove a child after the listing above.
		if reconcileErr != nil {
			if _, err := os.Lstat(childDir); errors.Is(err, os.ErrNotExist) {
				continue
			}
		}
		// Unknown journal versions cannot be resumed. Leave them on disk
		// without reporting the same incompatibility at every host startup.
		// Match the exact sentinel so a joined journal-close error is still
		// reported.
		if reconcileErr == ErrIncompatibleResidentJournal || reconcileErr == ErrQuarantinedResidentJournal {
			continue
		}
		if errors.Is(reconcileErr, ErrResidentLeaseBusy) {
			foreign, readErr := ReadResidentMetadata(filepath.Join(childDir, residentMetadataName))
			if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
				errs = append(errs, fmt.Errorf("resident child %s: read foreign metadata: %w", childID, readErr))
				continue
			}
			if readErr == nil {
				if foreign.Version != residentJournalVersion && foreign.Version != residentJournalVersionV2 {
					errs = append(errs, fmt.Errorf("resident child %s: %w", childID, ErrIncompatibleResidentJournal))
					continue
				}
				// A v3 projection can never carry the removed budget
				// state: the writer only persists live states. Treat it
				// as corruption rather than resurfacing the zombie state.
				if foreign.Version != residentJournalVersionV2 && foreign.State == ResidentState(residentV2OutcomeBudgetExhausted) {
					errs = append(errs, fmt.Errorf("resident child %s: invalid terminal state", childID))
					continue
				}
			}
			// The owner may have been a purge that has since detached the child.
			if _, err := os.Lstat(childDir); errors.Is(err, os.ErrNotExist) {
				continue
			}
			state, updatedAt := foreign.State, foreign.UpdatedAt
			if readErr != nil || state == "" {
				// Ownership begins before child.accepted is durable. Do not read
				// that live transcript merely to improve this transient snapshot.
				state, updatedAt = ResidentQueued, time.Now().UTC()
			}
			if foreign.Version == residentJournalVersionV2 && state == ResidentState(residentV2OutcomeBudgetExhausted) {
				// Historical budget stop from an older host: display it as
				// failed, never as a distinct terminal state.
				state = ResidentFailed
			}
			m.mu.Lock()
			m.recovered[childID] = ResidentSnapshot{
				ID: childID, ParentSessionID: foreign.ParentSessionID, State: state, UpdatedAt: updatedAt, OwnedElsewhere: true,
				Usage: foreign.Usage, ContextUsed: foreign.ContextUsed, ContextMax: foreign.ContextMax, Compactions: foreign.Compactions, Subscription: foreign.Subscription,
			}
			m.revision.Add(1)
			m.mu.Unlock()
			continue
		}
		if reconcileErr != nil {
			errs = append(errs, fmt.Errorf("resident child %s: %w", childID, reconcileErr))
			continue
		}
		m.mu.Lock()
		if _, live := m.children[childID]; !live {
			m.recovered[childID] = ResidentSnapshot{
				ID: childID, ParentSessionID: spec.ParentSessionID, State: metadata.State, Profile: spec.Profile, Provider: spec.Provider, Model: spec.Model,
				WorkspaceMode: spec.WorkspaceMode, Required: spec.Required, UpdatedAt: metadata.UpdatedAt,
				Usage: metadata.Usage, ContextUsed: metadata.ContextUsed, ContextMax: metadata.ContextMax, Compactions: metadata.Compactions, Subscription: metadata.Subscription,
			}
			m.recoveredSpec[childID] = spec
			m.revision.Add(1)
		}
		m.mu.Unlock()
	}
	return errs
}

// UnmetRequired returns required work that has not reached the successful idle
// boundary. Failed and interrupted work intentionally remain unmet until an
// explicit successful follow-up is accepted and completed.
func (m *ResidentManager) UnmetRequired() []ResidentSnapshot {
	all := m.Snapshot()
	result := all[:0]
	for _, snapshot := range all {
		if snapshot.Required && snapshot.State != ResidentIdle && snapshot.State != ResidentCompleted {
			result = append(result, snapshot)
		}
	}
	return result
}

// Interrupt cancels only a live child's running turn and drops its queued
// follow-ups. The child stays live with its transcript, so a later resume
// continues with full context. It reports false when no turn is running.
func (m *ResidentManager) Interrupt(ctx context.Context, childID string) (bool, error) {
	if m == nil {
		return false, errors.New("resident manager: unavailable")
	}
	m.lifecycleMu.Lock()
	defer m.lifecycleMu.Unlock()
	child := m.Get(strings.TrimSpace(childID))
	if child == nil {
		return false, errors.New("resident manager: child is not live")
	}
	interrupted, err := child.interruptTurn(ctx)
	if err != nil {
		return false, err
	}
	m.notifyUpdate(child.spec.ID, false)
	return interrupted, nil
}

// Stop cancels one live child and waits for its control loop. A disk-only
// interrupted child must be explicitly resumed by host construction instead.
func (m *ResidentManager) Stop(ctx context.Context, childID string) error {
	if m == nil {
		return errors.New("resident manager: unavailable")
	}
	m.lifecycleMu.Lock()
	defer m.lifecycleMu.Unlock()
	childID = strings.TrimSpace(childID)
	m.mu.Lock()
	child := m.children[childID]
	m.mu.Unlock()
	if child == nil {
		return errors.New("resident manager: child is not live")
	}
	if err := child.Close(ctx); err != nil {
		return err
	}
	// A stopped child has released its resident agent and journal. Retain only
	// its durable spec so an explicit follow-up can rebuild a fresh resident
	// child; keeping the closed child live would make Resume append to a closed
	// journal.
	m.mu.Lock()
	if m.children[childID] == child {
		delete(m.children, childID)
		m.recovered[childID] = residentSnapshot(child)
		m.recoveredSpec[childID] = child.spec
		m.revision.Add(1)
	}
	m.mu.Unlock()
	m.notifyUpdate(childID, false)
	return nil
}

// History reads bounded finalized resident history through the manager-owned
// state root. It accepts only a child ID, never a filesystem path.
func (m *ResidentManager) History(childID string, limit int) ([]ResidentHistoryItem, error) {
	if m == nil {
		return nil, errors.New("resident manager: unavailable")
	}
	dir, release, err := m.readableResidentDir(childID)
	if err != nil {
		return nil, err
	}
	defer release()
	return ReadResidentHistory(dir, limit)
}

// HistoryPage reads one recent-first, bounded page through the manager-owned
// state root. Public consumers identify only a child and receive an opaque
// cursor for older content.
func (m *ResidentManager) HistoryPage(childID, olderCursor string, limit int) (ResidentHistoryPage, error) {
	if m == nil {
		return ResidentHistoryPage{}, errors.New("resident manager: unavailable")
	}
	dir, release, err := m.readableResidentDir(childID)
	if err != nil {
		return ResidentHistoryPage{}, err
	}
	defer release()
	return ReadResidentHistoryPage(dir, olderCursor, limit)
}

// Result returns the bounded latest-turn projection for a resident child.
func (m *ResidentManager) Result(childID string) (ResidentResult, error) {
	if m == nil {
		return ResidentResult{}, errors.New("resident manager: unavailable")
	}
	dir, release, err := m.readableResidentDir(childID)
	if err != nil {
		return ResidentResult{}, err
	}
	defer release()
	return ReadResidentResult(filepath.Join(dir, residentResultName))
}

func (m *ResidentManager) readableResidentDir(childID string) (string, func(), error) {
	dir, err := ResidentHistoryDir(m.root, childID)
	if err != nil {
		return "", nil, err
	}
	childID = strings.TrimSpace(childID)
	m.mu.Lock()
	live := m.children[childID] != nil
	m.mu.Unlock()
	if live {
		return dir, func() {}, nil
	}
	lease, err := acquireResidentLease(dir, false)
	if err != nil {
		if errors.Is(err, ErrResidentLeaseBusy) {
			return "", nil, errors.New("resident manager: child is owned by another zut process")
		}
		return "", nil, err
	}
	return dir, func() { _ = lease.Close() }, nil
}

func (m *ResidentManager) Close(ctx context.Context) error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	m.closed = true
	children := make([]*ResidentChild, 0, len(m.children))
	for _, child := range m.children {
		children = append(children, child)
	}
	m.mu.Unlock()
	var errs []error
	for _, child := range children {
		if err := child.Close(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
