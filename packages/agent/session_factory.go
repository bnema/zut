package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bnema/zut/packages/agent/daemon"
	"github.com/bnema/zut/packages/agent/daemonproto"
	"github.com/bnema/zut/packages/agent/mcp"
	"github.com/bnema/zut/packages/agent/scheduler"
	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/agent/tools"
	"github.com/bnema/zut/packages/core"
)

// sessionFactory implements session.Factory for the daemon: NewSessionDeps
// builds the terminal-free resources, the factory adds the daemon-scoped
// ones (per-session scheduler view, directory, deferred store), starts the
// controller and binds the late hooks. Create and the daemon's
// clear (D9, a Create) all go through build.
type sessionFactory struct {
	version string
	home    string
	engine  *scheduler.Engine
	log     *slog.Logger
	// dir is the daemon; set after daemon.New and before Run.
	dir session.Directory

	mu       sync.Mutex
	live     map[session.ID]*factoryHandle
	stopping atomic.Bool
	wg       sync.WaitGroup

	// profiles is the daemon-wide model profile store shared by every
	// session; fanout tracks the async ProfilesChanged notifications.
	profiles *modelProfileStore
	fanout   sync.WaitGroup
	// mcpPool shares stdio MCP processes across this daemon's sessions;
	// closePool stops it once every session's cleanup ran.
	mcpPool *mcp.Pool
}

// mcpPoolIdle is how long an unused shared MCP process stays alive.
const mcpPoolIdle = 10 * time.Minute

// closePool stops every shared MCP process. Call after wait.
func (f *sessionFactory) closePool() {
	if f.mcpPool != nil {
		_ = f.mcpPool.Close()
	}
}

var _ session.Factory = (*sessionFactory)(nil)

func newSessionFactory(version, home string, engine *scheduler.Engine, log *slog.Logger) *sessionFactory {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	f := &sessionFactory{version: version, home: home, engine: engine, log: log, live: make(map[session.ID]*factoryHandle),
		mcpPool: mcp.NewPool(mcpPoolIdle, log)}
	f.profiles = &modelProfileStore{onSaved: f.profilesChanged}
	return f
}

// profilesChanged notifies every live session asynchronously: Save runs on
// the saving session's actor, whose unbuffered loop cannot take a
// synchronous ProfilesChanged without deadlocking. Each notification ends
// once delivered or when its controller stops; wait drains them.
func (f *sessionFactory) profilesChanged() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.stopping.Load() {
		return
	}
	for _, h := range f.live {
		f.fanout.Add(1)
		go func(c *session.Controller) {
			defer f.fanout.Done()
			// post returns ErrClosed once the controller stops, so this never
			// outlives the session or the daemon.
			_ = c.ProfilesChanged(context.Background())
		}(h.Controller)
	}
}

// Create builds a new session with a fresh random ID.
func (f *sessionFactory) Create(ctx context.Context, spec session.CreateSpec) (session.Handle, error) {
	return f.build(ctx, spec, session.Options{ID: session.NewID()})
}

// build owns the whole startup; any failure releases what was created. ctx
// is the daemon's session context: it bounds startup in NewSessionDeps and
// is the controller's lifetime.
func (f *sessionFactory) build(ctx context.Context, spec session.CreateSpec, opts session.Options) (session.Handle, error) {
	started := time.Now()
	slogger := f.log.With("session", string(opts.ID))
	timer := newStartupTimer(slogger)
	deps, cleanup, preOutput, err := newSessionDepsTimed(ctx, spec, f.version, timer, f.mcpPool)
	if err != nil {
		return nil, err
	}
	// Persist the live ID as an alias before publishing the controller.
	if store, ok := deps.SessionStore.(sessionFileStore); ok {
		store.a.mu.Lock()
		store.a.daemonID = string(opts.ID)
		err := store.a.sess.AddDaemonID(string(opts.ID))
		store.a.mu.Unlock()
		if err != nil {
			cleanup()
			return nil, fmt.Errorf("persist daemon session id: %w", err)
		}
	}
	store, err := session.NewFileDeferredStore(f.home, opts.ID)
	if err != nil {
		cleanup()
		return nil, fmt.Errorf("open deferred store: %w", err)
	}
	deps.EventEncoder = daemonproto.EventEncoder{}
	deps.DeferredStore = store
	deps.Directory = f.dir
	deps.SideChat = sideChat(spec)
	deps.Logger = f.log.With("session", string(opts.ID))
	// Hand edits to config.json apply to each new session.
	if err := f.profiles.Reload(); err != nil {
		f.log.Warn("reload model profiles", "err", err)
	}
	deps.Profiles = f.profiles
	deps.ActiveProfile = f.profiles.ActiveDefault()
	var extra []core.Tool
	// The sessions tool is built before the controller that answers its
	// questions, so the asker is published once the controller exists.
	sessionsAsker := new(atomic.Pointer[tools.QuestionAsker])
	if f.engine != nil {
		deps.Scheduler = sessionSchedule{engine: f.engine, id: string(opts.ID)}
		if daemonToolAllowed(spec.Args, tools.ScheduleToolName) {
			extra = append(extra, &tools.ScheduleTool{Engine: f.engine, SessionID: func() string { return string(opts.ID) }, Location: func() *time.Location { return time.Local }})
		}
	}
	if f.dir != nil && daemonToolAllowed(spec.Args, tools.SessionsToolName) {
		extra = append(extra, &tools.SessionsTool{Directory: sessionDirectory{dir: f.dir, from: opts.ID}, Asker: func() tools.QuestionAsker {
			if asker := sessionsAsker.Load(); asker != nil {
				return *asker
			}
			return nil
		}})
	}
	if len(extra) > 0 {
		builder := extraToolsAgentBuilder{AgentBuilder: deps.AgentBuilder, tools: extra, last: new(atomic.Pointer[core.Agent])}
		if f.dir != nil && daemonToolAllowed(spec.Args, tools.SessionsToolName) && !sideChat(spec) {
			builder.shared = sharedContext(f.dir, opts.ID)
			builder.notes = sharedNotes(f.dir, opts.ID)
		}
		deps.AgentBuilder = builder
		deps.ToolRefresher = extraToolsRefresher{ToolRefresher: deps.ToolRefresher, builder: builder}
	}
	ctrl := session.NewControllerWithOptions(ctx, deps, opts)
	h := &factoryHandle{Controller: ctrl, f: f, id: opts.ID, cleanup: cleanup, done: make(chan struct{}), preOutput: preOutput}
	if store, ok := deps.SessionStore.(sessionFileStore); ok {
		h.reconciled, h.requested = store.a.reloadDone, store.a.requested
		h.store, h.lateOpened = &store, store.a.lateOpened
	}
	confirmer, asker := ctrl.HookBindings()
	sessionsAsker.Store(&asker)
	err = BindSessionHooks(deps, ctrl.ExtensionHooks(), confirmer, asker)
	if err == nil {
		err = BindToolRefresh(deps, ctrl.RequestToolRefresh)
	}
	if err != nil {
		_ = ctrl.Close(context.Background(), "bind_failed")
		<-ctrl.Done()
		cleanup()
		return nil, err
	}
	f.mu.Lock()
	f.live[opts.ID] = h
	f.mu.Unlock()
	f.wg.Add(1)
	go h.watch()
	timer.phase("controller + hooks")
	slogger.Info("session ready", "total", time.Since(started))
	return h, nil
}

func (f *sessionFactory) lookup(id session.ID) *factoryHandle {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.live[id]
}

// runScheduler routes due tasks to their session until ctx ends. It must
// start after the daemon is ready.
func (f *sessionFactory) runScheduler(ctx context.Context) error {
	if f.engine == nil {
		return nil
	}
	f.engine.OnPersistError(func(err error) { f.log.Error("scheduler save failed", "err", err) })
	return f.engine.Run(ctx, f.executeTask)
}

// executeTask submits a due task to its session as queued scheduler input.
// A task for an unknown session is cancelled, except while the daemon stops
// (shutdown does not modify saved schedules).
func (f *sessionFactory) executeTask(ctx context.Context, task scheduler.Task) error {
	h := f.lookup(session.ID(task.SessionID))
	if h == nil {
		if !f.stopping.Load() && ctx.Err() == nil && !f.registered(ctx, task.SessionID) {
			f.engine.Cancel(task.ID)
		}
		return nil
	}
	return h.Submit(ctx, session.Input{Text: task.Message, Mode: session.SubmitModeQueue, Origin: session.InputOriginScheduler})
}

// registered reports whether the daemon still lists id. A client-requested
// daemon_stop closes sessions while keeping them registered, so this guards
// that path in addition to beginStop.
func (f *sessionFactory) registered(ctx context.Context, id string) bool {
	if f.dir == nil {
		return false
	}
	for _, info := range f.dir.List(ctx) {
		if info.ID == id {
			return true
		}
	}
	return false
}

// beginStop marks the daemon as stopping: from now on a due task whose
// session is gone keeps its schedule.
func (f *sessionFactory) beginStop() { f.stopping.Store(true) }

// wait blocks until every session watcher has run its cleanup and every
// profile notification ended.
func (f *sessionFactory) wait() {
	f.wg.Wait()
	f.mu.Lock()
	f.stopping.Store(true)
	f.mu.Unlock()
	f.fanout.Wait()
}

// factoryHandle is the controller plus its assembly cleanup. Done closes
// only after cleanup ran, so the daemon never sees a session gone while its
// resources are still held.
type factoryHandle struct {
	*session.Controller
	f       *sessionFactory
	id      session.ID
	cleanup func()
	reason  atomic.Value // string
	done    chan struct{}
	// preOutput is zutfile entry.pre shell output, returned once in the
	// create response (see daemon.PreOutputSource).
	preOutput string
	// reconciled and requested back daemon.Reconciler and
	// daemon.TranscriptRequester.
	reconciled <-chan struct{}
	requested  string
	// store and lateOpened back daemon.LateTranscriptSource.
	store      *sessionFileStore
	lateOpened <-chan struct{}
}

// Reconciled implements daemon.Reconciler.
func (h *factoryHandle) Reconciled() <-chan struct{} { return h.reconciled }

// RequestedTranscript implements daemon.TranscriptRequester.
func (h *factoryHandle) RequestedTranscript() string { return h.requested }

// OwnsLaunchKey implements daemon.LaunchKeyOwner. The owner is settled while
// the session is assembled.
func (h *factoryHandle) OwnsLaunchKey(providerName string) bool {
	if providerName == "" {
		providerName = firstNonEmpty(effectiveCatalogProvider(""), "anthropic")
	}
	return h.store != nil && canonicalProvider(providerName) == canonicalProvider(h.store.a.launchProvider)
}

// SelectionSettled implements daemon.SelectionReporter. Until an agent is
// built, a provider nobody chose or zut does not know is a placeholder. One
// that disappears later stays the session's choice.
func (h *factoryHandle) SelectionSettled() bool {
	if h.store == nil {
		return true
	}
	a := h.store.a
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.live != nil || (!a.providerUnchosen && isKnownProvider(a.provider))
}

// TranscriptOpened implements daemon.LateTranscriptSource.
func (h *factoryHandle) TranscriptOpened() <-chan struct{} { return h.lateOpened }

// TranscriptPath implements daemon.LateTranscriptSource. It does not wait for
// the session actor.
func (h *factoryHandle) TranscriptPath() string {
	if h.store == nil {
		return ""
	}
	return h.store.CurrentSessionPath()
}

// ReportTranscriptError implements daemon.LateTranscriptSource.
func (h *factoryHandle) ReportTranscriptError(err error) {
	h.ExtensionHooks().Notify("session", "error", err.Error())
}

// PreOutput implements daemon.PreOutputSource. It returns the output once
// and clears it; the daemon calls it under opMu right after Create.
func (h *factoryHandle) PreOutput() string {
	out := h.preOutput
	h.preOutput = ""
	return out
}

// Close records the reason (deciding whether schedules survive) and closes
// the controller. With an actor context (Controller.OnActor) it only requests
// the close; otherwise it waits for cleanup.
func (h *factoryHandle) Close(ctx context.Context, reason string) error {
	h.reason.CompareAndSwap(nil, reason)
	if err := h.Controller.Close(ctx, reason); err != nil {
		return err
	}
	if h.OnActor(ctx) {
		return nil
	}
	select {
	case <-h.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Done closes once the controller stopped and cleanup completed.
func (h *factoryHandle) Done() <-chan struct{} { return h.done }

func (h *factoryHandle) watch() {
	defer h.f.wg.Done()
	defer close(h.done)
	<-h.Controller.Done()
	h.f.mu.Lock()
	if h.f.live[h.id] == h {
		delete(h.f.live, h.id)
	}
	h.f.mu.Unlock()
	h.cleanup()
	reason, _ := h.reason.Load().(string)
	// Daemon shutdown preserves saved schedules without restoring sessions;
	// only an explicit close drops the session's schedules.
	if h.f.engine != nil && reason != "" && reason != daemon.ReasonDaemonStop {
		if err := h.f.engine.CancelSession(string(h.id)); err != nil {
			h.f.log.Warn("cancel session schedules", "session", h.id, "err", err)
		}
	}
}

// daemonToolAllowed mirrors runInteractive's schedulerAllowed rule for a
// daemon-scoped tool: off with --no-tools or an explicit --tools list that
// omits name.
func daemonToolAllowed(raw []string, name string) bool {
	args, err := ParseArgs(raw)
	if err != nil {
		return false
	}
	return !args.NoTools && (!args.ToolsSet && len(args.Tools) == 0 || toolListContains(args.Tools, name))
}

// sideChat reports whether spec is a side conversation (/btw), a headless
// fork that is not told what runs beside it, nor shown to other sessions'
// models.
func sideChat(spec session.CreateSpec) bool { return spec.Headless && spec.Fork != nil }

// sharedContext returns the SharedContext of session id. Tree never waits on a
// session actor, so an agent may call it from its turn. Every agent of the
// session shares the function, so what it was given survives a rebuild.
func sharedContext(dir session.Directory, id session.ID) func(context.Context) (string, string) {
	view := &parallelWorkView{viewer: id}
	return func(ctx context.Context) (string, string) {
		tree := dir.Tree(ctx, id)
		return view.block(tree, time.Now())
	}
}

// extraToolsAgentBuilder installs the daemon-scoped tools (schedule,
// sessions) on every agent the assembly builds; the daemon owns their
// backends, not the assembly.
type extraToolsAgentBuilder struct {
	session.AgentBuilder
	tools []core.Tool
	// shared is the agents' SharedContext, nil for a session without it.
	shared func(context.Context) (string, string)
	// notes is the agents' SharedNotes, set for the same sessions as shared.
	notes func(context.Context, string) (string, string)
	// last is the most recent agent, re-equipped after tool refreshes.
	last *atomic.Pointer[core.Agent]
}

func (b extraToolsAgentBuilder) install(ag *core.Agent, p, m string, err error) (*core.Agent, string, string, error) {
	if ag != nil {
		reg := ag.ToolsSnapshot()
		for _, tool := range b.tools {
			reg[tool.Name()] = tool
		}
		ag.SetTools(reg)
		// Set once, on a fresh agent: a tool refresh reinstalls on an agent
		// that may be running.
		if b.shared != nil && ag.SharedContext == nil {
			ag.SharedContext = b.shared
		}
		if b.notes != nil && ag.SharedNotes == nil {
			ag.SharedNotes = b.notes
		}
		b.last.Store(ag)
	}
	return ag, p, m, err
}

func (b extraToolsAgentBuilder) BuildAgent() (*core.Agent, string, string, error) {
	return b.install(b.AgentBuilder.BuildAgent())
}

func (b extraToolsAgentBuilder) BuildAgentFor(p, m string) (*core.Agent, string, string, error) {
	return b.install(b.AgentBuilder.BuildAgentFor(p, m))
}

func (b extraToolsAgentBuilder) BuildAgentForRescue(p, m string) (*core.Agent, string, string, error) {
	return b.install(b.AgentBuilder.BuildAgentForRescue(p, m))
}

// extraToolsRefresher re-adds the daemon-scoped tools after RefreshTools
// rebuilt the live agent's registry.
type extraToolsRefresher struct {
	session.ToolRefresher
	builder extraToolsAgentBuilder
}

func (r extraToolsRefresher) RefreshTools() error {
	err := r.ToolRefresher.RefreshTools()
	if ag := r.builder.last.Load(); ag != nil {
		reg := ag.ToolsSnapshot()
		for _, tool := range r.builder.tools {
			if _, ok := reg[tool.Name()]; !ok {
				r.builder.install(ag, "", "", nil)
				break
			}
		}
	}
	return err
}

// sessionDirectory adapts the daemon directory to tools.SessionDirectory,
// bound to the sending session and mapping the D10 guard errors.
type sessionDirectory struct {
	dir  session.Directory
	from session.ID
}

// hidden reports a session the calling one is not shown: another's side chat.
func (d sessionDirectory) hidden(info session.Info) bool {
	return info.SideChat && session.ID(info.ID) != d.from
}

func (d sessionDirectory) List(ctx context.Context) ([]tools.SessionEntry, error) {
	infos := d.dir.List(ctx)
	out := make([]tools.SessionEntry, 0, len(infos))
	now := time.Now()
	for _, info := range infos {
		if d.hidden(info) {
			continue
		}
		// Zero without any turn or input: creation says nothing about activity.
		last := info.LastUserInputAt
		if info.LastTurnEndedAt.After(last) {
			last = info.LastTurnEndedAt
		}
		out = append(out, tools.SessionEntry{ID: info.ID, Title: info.Title, CWD: info.CWD, Attach: string(info.Attach), Run: string(info.Run), Activity: info.Activity.Kind, Model: info.Model, InProgress: info.InProgress(now), LastActivity: last})
	}
	return out, nil
}

func (d sessionDirectory) Tree(ctx context.Context) (string, error) {
	tree := d.dir.Tree(ctx, d.from)
	var shown session.Tree
	for _, ws := range tree.Workspaces {
		ws.Sessions = slices.DeleteFunc(slices.Clone(ws.Sessions), func(n session.SessionNode) bool { return d.hidden(n.Info) })
		if len(ws.Sessions) > 0 {
			shown.Workspaces = append(shown.Workspaces, ws)
		}
	}
	return renderSessionTree(shown, d.from, time.Now()), nil
}

func (d sessionDirectory) Note(ctx context.Context, project, text string) (string, error) {
	name, err := d.dir.AddNote(ctx, d.from, project, text)
	if errors.Is(err, session.ErrNoteBudget) {
		return "", tools.ErrNoteBudget
	}
	return name, err
}

func (d sessionDirectory) Send(ctx context.Context, to, text string, wake bool) error {
	err := d.dir.Send(ctx, d.from, session.ID(to), text, wake)
	switch {
	case errors.Is(err, session.ErrNotAttached):
		return tools.ErrSenderDetached
	case errors.Is(err, session.ErrMessageBudget):
		return tools.ErrMessageBudget
	case errors.Is(err, session.ErrTargetInactive):
		return tools.ErrTargetInactive
	}
	return err
}

// sessionSchedule is a session.ScheduleHost scoped to one session over the
// daemon's persistent engine.
type sessionSchedule struct {
	engine *scheduler.Engine
	id     string
}

func (s sessionSchedule) Add(in scheduler.NewTaskInput) (scheduler.Task, error) {
	in.SessionID = s.id
	return s.engine.Add(in)
}

func (s sessionSchedule) Cancel(id string) bool {
	task, ok := s.engine.Get(strings.TrimSpace(id))
	if !ok || task.SessionID != s.id {
		return false
	}
	return s.engine.Cancel(task.ID)
}

func (s sessionSchedule) List() []scheduler.Task {
	var out []scheduler.Task
	for _, task := range s.engine.List() {
		if task.SessionID == s.id {
			out = append(out, task)
		}
	}
	return out
}
