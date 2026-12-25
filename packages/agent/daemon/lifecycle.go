package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bnema/zut/packages/agent/daemonproto"
	"github.com/bnema/zut/packages/agent/internal/flock"
	"github.com/bnema/zut/packages/agent/session"
)

// ErrUnknownSession reports a request for a session the daemon does not own.
var ErrUnknownSession = errors.New("unknown session")

// ErrStopping reports a request received while the daemon shuts down.
var ErrStopping = errors.New("daemon is stopping")

// Close and attach reasons published through Handle.Close / Handle.SetAttach.
const (
	ReasonCleared            = "cleared"
	ReasonDaemonStop         = "daemon_stop"
	ReasonIdleGC             = "idle_gc"
	ReasonClientDetached     = "client_detached"
	ReasonClientDisconnected = "client_disconnected"
)

const defaultStopTimeout = 10 * time.Second

const shutdownFlushTimeout = 2 * time.Second

// Options configures Run. Home and SocketPath are required.
type Options struct {
	// SocketPath is the AF_UNIX listen path (see DefaultSocketPath).
	SocketPath string
	// Home is $ZUT_HOME; daemon metadata lives in Home/daemon.
	Home string
	// IdleGC is the D7 idle duration (daemon.idle_gc_hours); 0 disables GC.
	IdleGC time.Duration
	// GCInterval defaults to DefaultGCInterval.
	GCInterval time.Duration
	// StopTimeout bounds closing all sessions at shutdown (default 10s).
	StopTimeout time.Duration
	// Version is reported by hello and daemon_status.
	Version string
	// Logger defaults to a discarding logger; see OpenLog.
	Logger *slog.Logger
	// Clock defaults to time.Now; it drives GC idle accounting.
	Clock func() time.Time
	// Ready, when non-nil, is closed once startup cleanup finishes and the socket listens.
	Ready chan<- struct{}
}

var errRunTwice = errors.New("daemon: Run called twice")

// Run takes the daemon lock (ErrAlreadyRunning if held), writes the PID
// file, removes stale daemon session metadata, and listens with an empty registry.
// It serves until ctx ends or a client sends daemon_stop. Shutdown stops
// accepting, cancels subscriptions, closes sessions, notifies subscribers, then
// closes client connections and releases all locks.
func (d *Daemon) Run(ctx context.Context, opts Options) error {
	if opts.Home == "" || opts.SocketPath == "" {
		return errors.New("daemon: Home and SocketPath are required")
	}
	if !d.ran.CompareAndSwap(false, true) {
		return errRunTwice
	}
	t := time.Now()
	lock, err := acquireDaemonLock(opts.Home)
	if err != nil {
		return err
	}
	defer lock.Close()
	lockDur := time.Since(t)
	if opts.GCInterval <= 0 {
		opts.GCInterval = DefaultGCInterval
	}
	if opts.StopTimeout <= 0 {
		opts.StopTimeout = defaultStopTimeout
	}
	runCtx, stop := context.WithCancel(ctx)
	defer stop()
	d.mu.Lock()
	d.opts = opts
	if opts.Logger != nil {
		d.log = opts.Logger
	}
	d.ctx, d.stop = runCtx, stop
	d.sessCtx, d.sessCancel = context.WithCancel(context.WithoutCancel(ctx))
	d.started = time.Now()
	d.mu.Unlock()
	defer d.sessCancel()
	d.log.Debug("startup phase", "phase", "acquire lock", "duration", lockDur)

	t = time.Now()
	if err := writePID(opts.Home); err != nil {
		return err
	}
	defer os.Remove(pidPath(opts.Home))
	d.log.Debug("startup phase", "phase", "write pid", "duration", time.Since(t))
	t = time.Now()
	ln, err := listenSocket(opts.SocketPath, zutOwnedSocketDirs(opts.Home))
	if err != nil {
		return err
	}
	defer ln.close()
	d.log.Debug("startup phase", "phase", "socket listen", "duration", time.Since(t))
	d.log.Info("daemon started", "pid", os.Getpid(), "version", opts.Version)
	pprofAddr, pprofDone := startPprof(runCtx, os.Getenv("ZUT_DAEMON_PPROF"), d.log)

	pprofPath := filepath.Join(opts.Home, "daemon.pprof")
	// Clear stale discovery data even when profiling is disabled or fails.
	if err := os.Remove(pprofPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		d.log.Warn("remove pprof address file", "err", err)
	}
	if pprofAddr != "" {
		if err := writeFileAtomic(pprofPath, []byte(pprofAddr+"\n")); err != nil {
			d.log.Warn("write pprof address file", "err", err)
		}
		defer func() {
			if err := os.Remove(pprofPath); err != nil && !errors.Is(err, os.ErrNotExist) {
				d.log.Warn("remove pprof address file", "err", err)
			}
		}()
	}

	t = time.Now()
	d.cleanupPreviousSessions()
	removeExpiredNotes(opts.Home, d.now(), d.log)
	d.log.Debug("startup phase", "phase", "cleanup previous sessions", "duration", time.Since(t))
	d.goLoop(d.gcLoop)
	d.goLoop(func(ctx context.Context) { d.acceptLoop(ctx, ln) })
	if opts.Ready != nil {
		close(opts.Ready)
	}
	<-runCtx.Done()
	_ = ln.Close()
	d.shutdown()
	<-pprofDone
	d.log.Info("daemon stopped")
	return nil
}

func (d *Daemon) goLoop(fn func(context.Context)) {
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		fn(d.ctx)
	}()
}

// Stop requests a graceful shutdown; Run returns once it completes.
func (d *Daemon) Stop() {
	d.mu.Lock()
	stop := d.stop
	d.mu.Unlock()
	if stop != nil {
		stop()
	}
}

// shutdown persists session closure before flushing terminal notifications.
// Clients remain connected until the bounded flush finishes.
func (d *Daemon) shutdown() {
	d.mu.Lock()
	d.stopping = true
	clients := make([]*client, 0, len(d.clients))
	for _, c := range d.clients {
		clients = append(clients, c)
	}
	d.mu.Unlock()

	d.opMu.Lock()
	subscriptions := make(map[*client][]session.ID, len(clients))
	for _, c := range clients {
		c.mu.Lock()
		for id, cancel := range c.subs {
			subscriptions[c] = append(subscriptions[c], id)
			cancel()
			delete(c.subs, id)
		}
		c.mu.Unlock()
	}
	ctx, cancel := context.WithTimeout(context.Background(), d.stopTimeout())
	// Close every session concurrently so the stop timeout bounds the whole
	// shutdown rather than each session in turn.
	var closing sync.WaitGroup
	for _, e := range d.entries() {
		d.mu.Lock()
		controlled := d.controller[e.id] != nil
		delete(d.controller, e.id)
		d.mu.Unlock()
		closing.Add(1)
		go func() {
			defer closing.Done()
			if controlled {
				e.h.SetAttach(ctx, session.AttachStateDetached, ReasonDaemonStop)
			}
			if err := e.h.Close(ctx, ReasonDaemonStop); err != nil {
				d.log.Warn("close session on stop", "session", e.id, "err", err)
			}
			_ = e.lock.Close()
		}()
	}
	closing.Wait()
	cancel()

	var notifying sync.WaitGroup
	for _, c := range clients {
		notifying.Add(1)
		go func() {
			defer notifying.Done()
			for _, id := range subscriptions[c] {
				if err := c.conn.Notify(daemonproto.ClosedNotification{Type: "closed", Session: id, Reason: ReasonDaemonStop}); err != nil {
					return
				}
			}
		}()
	}
	flushed := make(chan struct{})
	go func() { notifying.Wait(); close(flushed) }()
	timer := time.NewTimer(shutdownFlushTimeout)
	select {
	case <-flushed:
	case <-timer.C:
	}
	timer.Stop()
	for _, c := range clients {
		c.close()
	}
	// Closing connections unblocks any Notify still waiting on a write.
	<-flushed
	d.sessCancel()
	d.opMu.Unlock()
	d.wg.Wait()
}

func (d *Daemon) isStopping() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.stoppingLocked()
}

// stoppingLocked reports whether the daemon refuses new work. Run cancels
// d.ctx before shutdown sets d.stopping, so a canceled context counts too.
// d.mu must be held.
func (d *Daemon) stoppingLocked() bool {
	return d.ctx == nil || d.stopping || d.ctx.Err() != nil
}

// cleanupPreviousSessions removes metadata owned only by previous daemon sessions.
// Transcripts and schedules live elsewhere and remain untouched.
func (d *Daemon) cleanupPreviousSessions() {
	if err := os.Remove(statePath(d.opts.Home)); err != nil && !errors.Is(err, os.ErrNotExist) {
		d.log.Warn("remove previous daemon state", "err", err)
	}
	if err := os.RemoveAll(filepath.Join(stateDir(d.opts.Home), "sessions")); err != nil {
		d.log.Warn("remove previous daemon session directories", "err", err)
	}
}

// TranscriptRequester is optionally implemented by session handles that were
// asked for a transcript named by their launch args rather than the spec.
type TranscriptRequester interface {
	RequestedTranscript() string
}

// Reconciler is optionally implemented by session handles that reconcile stored
// sub-agents in the background; the channel closes when that is done.
type Reconciler interface {
	Reconciled() <-chan struct{}
}

// LaunchKeyOwner is optionally implemented by session handles that know which
// provider the launch --api-key, --base-url and --insecure were given for.
type LaunchKeyOwner interface {
	// OwnsLaunchKey reports whether providerName is that provider. An empty
	// name stands for the provider a launch without --provider uses now.
	OwnsLaunchKey(providerName string) bool
}

// SelectionReporter is optionally implemented by session handles whose
// provider and model may be a placeholder.
type SelectionReporter interface {
	// SelectionSettled reports whether they are the session's own.
	SelectionSettled() bool
}

// LateTranscriptSource is optionally implemented by session handles that may
// open their transcript after they are registered, such as a launch without
// credentials.
type LateTranscriptSource interface {
	// TranscriptOpened closes once such a transcript exists.
	TranscriptOpened() <-chan struct{}
	// TranscriptPath is the transcript the session writes now.
	TranscriptPath() string
	// ReportTranscriptError tells the session's user about err.
	ReportTranscriptError(err error)
}

// PreOutputSource is optionally implemented by session handles that captured
// zutfile entry.pre output during creation.
type PreOutputSource interface {
	PreOutput() string
}

// create builds a new session; callers must not hold opMu.
func (d *Daemon) create(spec session.CreateSpec) (session.Info, error) {
	data, err := d.createData(spec)
	return data.Info, err
}

// createData is create plus the entry.pre output for the create response.
func (d *Daemon) createData(spec session.CreateSpec) (daemonproto.CreateData, error) {
	d.opMu.Lock()
	defer d.opMu.Unlock()
	h, err := d.createHandleLocked(spec)
	if err != nil {
		return daemonproto.CreateData{}, err
	}
	data := daemonproto.CreateData{Info: h.Info()}
	if src, ok := h.(PreOutputSource); ok {
		data.PreOutput = src.PreOutput()
	}
	return data, nil
}

func (d *Daemon) createLocked(spec session.CreateSpec) (session.Info, error) {
	h, err := d.createHandleLocked(spec)
	if err != nil {
		return session.Info{}, err
	}
	return h.Info(), nil
}

func (d *Daemon) createHandleLocked(spec session.CreateSpec) (session.Handle, error) {
	if d.isStopping() {
		return nil, ErrStopping
	}
	spec, err := d.forkSpec(spec)
	if err != nil {
		return nil, err
	}
	// Lock files are named after the path as spelled, so sessions of this
	// daemon are matched by resolved path first.
	if id := d.sessionOn(spec.ResumePath); id != "" {
		return nil, sessionOpenError{id}
	}
	pre, err := lockSessionFile(spec.ResumePath)
	if err != nil {
		return nil, err
	}
	h, err := d.factory.Create(d.sessCtx, spec)
	if err != nil {
		_ = pre.Close()
		return nil, err
	}
	info := h.Info()
	lock := pre
	if info.SessionPath != "" && info.SessionPath != spec.ResumePath {
		var l *flock.Lock
		if id := d.sessionOn(info.SessionPath); id != "" {
			err = sessionOpenError{id}
		} else {
			l, err = lockSessionFile(info.SessionPath)
		}
		if err != nil {
			_ = pre.Close()
			d.closeHandle(h, "session_lock_failed")
			return nil, err
		}
		_ = pre.Close()
		lock = l
	}
	cwd := spec.CWD
	if cwd == "" {
		cwd = info.CWD
	}
	requested := spec.ResumePath
	if src, ok := h.(TranscriptRequester); ok && src.RequestedTranscript() != "" {
		requested = src.RequestedTranscript()
	}
	if err := d.register(h, session.CreateSpec{CWD: cwd, Env: spec.Env, Args: spec.Args, Headless: spec.Headless, Zutfile: spec.Zutfile.WithoutPre(), NoAdvisor: spec.NoAdvisor, Jail: spec.Jail}, requested, lock); err != nil {
		return nil, err
	}
	return h, nil
}

// sessionOn returns the open session that writes or has locked the transcript
// at path, or "". Callers hold opMu.
func (d *Daemon) sessionOn(path string) session.ID {
	want := normParentPath(path)
	if want == "" {
		return ""
	}
	for _, e := range d.entries() {
		if e.parentPath == want || (e.lock != nil && normParentPath(strings.TrimSuffix(e.lock.Path(), ".lock")) == want) {
			return e.id
		}
	}
	return ""
}

func (d *Daemon) closeHandle(h session.Handle, reason string) {
	ctx, cancel := context.WithTimeout(context.Background(), defaultStopTimeout)
	defer cancel()
	if err := h.Close(ctx, reason); err != nil {
		d.log.Warn("close session", "reason", reason, "err", err)
	}
}

// register adds h to the registry and starts its exit watcher. Callers hold opMu.
func (d *Daemon) register(h session.Handle, s session.CreateSpec, requested string, lock *flock.Lock) error {
	id := session.ID(h.Info().ID)
	d.mu.Lock()
	if id == "" || d.reg[id] != nil {
		d.mu.Unlock()
		_ = lock.Close()
		d.closeHandle(h, "duplicate_id")
		return fmt.Errorf("session id %q is empty or already registered", id)
	}
	e := &entry{parentPath: normParentPath(h.Info().SessionPath), requestedPath: normParentPath(requested), id: id, h: h, spec: s, lock: lock, detachedAt: d.now()}
	d.reg[id] = e
	d.mu.Unlock()
	d.generation.Add(1)
	d.openedOnce.Do(func() {
		if r, ok := h.(Reconciler); ok {
			d.reconciled = r.Reconciled()
		} else {
			done := make(chan struct{})
			close(done)
			d.reconciled = done
		}
		close(d.opened)
	})
	d.goLoop(func(ctx context.Context) { d.watch(ctx, e) })
	if src, ok := h.(LateTranscriptSource); ok {
		opened := src.TranscriptOpened()
		d.goLoop(func(ctx context.Context) { d.watchTranscript(ctx, e, src, opened) })
	}
	return nil
}

// watch unregisters a session when it ends on its own. CloseReason is final
// after Done, and unlike Subscribe cannot lose the reason under buffer pressure.
func (d *Daemon) watch(ctx context.Context, e *entry) {
	select {
	case <-ctx.Done():
	case <-e.h.Done():
		d.forget(e, e.h.CloseReason())
	}
}

// watchTranscript takes up the transcript a session opens after it was
// registered. It runs on a daemon goroutine, never
// on the session actor, which lifecycle operations wait for under opMu.
func (d *Daemon) watchTranscript(ctx context.Context, e *entry, src LateTranscriptSource, opened <-chan struct{}) {
	select {
	case <-ctx.Done():
		return
	case <-e.h.Done():
		return
	case <-opened:
	}
	d.opMu.Lock()
	defer d.opMu.Unlock()
	if d.isStopping() || d.lookup(e.id) != e {
		return
	}
	if err := d.moveTranscript(e, src.TranscriptPath()); err != nil {
		d.log.Warn("lock new session file", "session", e.id, "err", err)
		src.ReportTranscriptError(fmt.Errorf("lock session file: %w", err))
	}
}

// moveTranscript records that e now writes path: it registers it as the live
// fork parent and moves the file lock there. The old lock is released even
// when the new one cannot be taken, so the registry never points at a closed
// file. It returns why path is not locked. Callers hold opMu.
func (d *Daemon) moveTranscript(e *entry, path string) error {
	parentPath := normParentPath(path)
	if parentPath == e.parentPath {
		return nil
	}
	d.generation.Add(1)
	// A transcript requested at launch is locked before it exists.
	if e.lock != nil && normParentPath(strings.TrimSuffix(e.lock.Path(), ".lock")) == parentPath {
		e.parentPath = parentPath
		return nil
	}
	lock, lockErr := lockSessionFile(path)
	old := e.lock
	e.lock, e.parentPath = lock, parentPath
	if err := old.Close(); err != nil {
		d.log.Warn("release previous session file lock", "session", e.id, "err", err)
	}
	return lockErr
}

// forget drops a session that ended on its own (for example /exit).
func (d *Daemon) forget(e *entry, reason string) {
	d.opMu.Lock()
	defer d.opMu.Unlock()
	if d.isStopping() {
		return
	}
	d.mu.Lock()
	if d.reg[e.id] != e {
		d.mu.Unlock()
		return
	}
	delete(d.reg, e.id)
	delete(d.controller, e.id)
	d.dropBudgetsLocked(e.id)
	d.dropWorkLocked(e.id)
	d.mu.Unlock()
	d.generation.Add(1)
	_ = e.lock.Close()
	d.notifyClosed(e.id, "", reason)
}

// attach subscribes c to id after afterSeq; a controlling attach replaces
// the previous controller, which receives detached_by_other (D5).
func (d *Daemon) attach(c *client, id session.ID, afterSeq uint64, controlling bool) (session.Info, error) {
	d.opMu.Lock()
	defer d.opMu.Unlock()
	if d.isStopping() {
		return session.Info{}, ErrStopping
	}
	e := d.lookup(id)
	if e == nil {
		return session.Info{}, ErrUnknownSession
	}
	if err := c.subscribe(e, afterSeq); err != nil {
		return session.Info{}, err
	}
	if controlling {
		d.takeControl(c, e)
	}
	return e.h.Info(), nil
}

func (d *Daemon) takeControl(c *client, e *entry) {
	d.mu.Lock()
	prev := d.controller[e.id]
	d.controller[e.id] = c
	d.mu.Unlock()
	if prev == c {
		return
	}
	if prev != nil {
		prev.cancelSub(e.id)
		prev.enqueue(daemonproto.DetachedByOtherNotification{Type: "detached_by_other", Session: e.id})
	}
	e.h.SetAttach(context.Background(), session.AttachStateAttached, "")
}

// detach releases control (if held by c) and ends c's subscription. The
// session's SetAttach(Detached) runs synchronously, before the detach request
// is answered, so a client sees the session detached once Detach returns.
func (d *Daemon) detach(c *client, id session.ID, reason string) error {
	d.opMu.Lock()
	defer d.opMu.Unlock()
	e := d.lookup(id)
	if e == nil {
		return ErrUnknownSession
	}
	c.cancelSub(id)
	d.releaseControl(c, e, reason)
	return nil
}

func (d *Daemon) releaseControl(c *client, e *entry, reason string) {
	d.mu.Lock()
	if d.controller[e.id] != c {
		d.mu.Unlock()
		return
	}
	delete(d.controller, e.id)
	e.detachedAt = d.now()
	d.mu.Unlock()
	e.h.SetAttach(context.Background(), session.AttachStateDetached, reason)
}

// clientGone detaches every session controlled by a disconnected client.
func (d *Daemon) clientGone(c *client) {
	d.mu.Lock()
	delete(d.clients, c.id)
	d.mu.Unlock()
	d.opMu.Lock()
	defer d.opMu.Unlock()
	if d.isStopping() {
		return
	}
	for _, e := range d.entries() {
		d.releaseControl(c, e, ReasonClientDisconnected)
	}
}

// closeSession ends id explicitly and removes it from the registry. Control is
// checked under opMu so a concurrent takeover cannot slip in between.
func (d *Daemon) closeSession(c *client, id session.ID, reason string) error {
	d.opMu.Lock()
	defer d.opMu.Unlock()
	if err := c.checkControl(id); err != nil {
		return err
	}
	return d.closeLocked(id, reason, "")
}

func (d *Daemon) closeLocked(id session.ID, reason string, successor session.ID) error {
	d.mu.Lock()
	e := d.reg[id]
	if e == nil {
		d.mu.Unlock()
		return ErrUnknownSession
	}
	delete(d.reg, id)
	delete(d.controller, id)
	d.dropBudgetsLocked(id)
	d.dropWorkLocked(id)
	d.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), d.stopTimeout())
	err := e.h.Close(ctx, reason)
	cancel()
	d.generation.Add(1)
	_ = e.lock.Close()
	d.notifyClosed(id, successor, reason)
	return err
}

// notifyClosed ends every old-session subscription, not just the controller's.
// Callers hold opMu, so attach/detach cannot race the subscriber snapshot.
func (d *Daemon) notifyClosed(id session.ID, successor session.ID, reason string) {
	d.mu.Lock()
	clients := make([]*client, 0, len(d.clients))
	for _, c := range d.clients {
		clients = append(clients, c)
	}
	d.mu.Unlock()
	for _, c := range clients {
		c.mu.Lock()
		cancel, subscribed := c.subs[id]
		delete(c.subs, id)
		c.mu.Unlock()
		if subscribed {
			cancel()
			c.enqueue(daemonproto.ClosedNotification{Type: "closed", Session: id, Successor: successor, Reason: reason})
		}
	}
}

func (d *Daemon) stopTimeout() time.Duration {
	if v := d.stopOverride.Load(); v > 0 {
		return time.Duration(v)
	}
	if d.opts.StopTimeout > 0 {
		return d.opts.StopTimeout
	}
	return defaultStopTimeout
}

// changeCWD serializes the workspace switch and lock handoff with fork,
// resume, and close operations. Like create, it holds opMu across the agent
// rebuild, so other lifecycle operations wait for it; that keeps the path and
// lock registry consistent.
func (d *Daemon) changeCWD(ctx context.Context, c *client, id session.ID, path string) error {
	d.opMu.Lock()
	defer d.opMu.Unlock()
	if d.isStopping() {
		return ErrStopping
	}
	if err := c.checkControl(id); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	e := d.lookup(id)
	// Once admitted, wait for the outcome even if the client disconnects.
	// ChangeCWD can also report a tool refresh error after switching files.
	err := e.h.ChangeCWD(context.WithoutCancel(ctx), path)
	defer d.generation.Add(1)
	if lockErr := d.moveTranscript(e, e.h.Info().SessionPath); lockErr != nil {
		d.log.Warn("lock session file after changing directory", "session", id, "err", lockErr)
		if err != nil {
			return fmt.Errorf("%w; directory changed, but lock session file: %w", err, lockErr)
		}
		return fmt.Errorf("directory changed, but lock session file: %w", lockErr)
	}
	return err
}

// clear implements D9: create a successor with the same launch configuration
// and current provider/model/reasoning, close the old session with reason
// cleared and move the controlling client to the successor. The successor
// identity reaches the client through the closed notification and result.
func (d *Daemon) clear(c *client, id session.ID) (session.Info, error) {
	d.opMu.Lock()
	defer d.opMu.Unlock()
	if err := c.checkControl(id); err != nil {
		return session.Info{}, err
	}
	e := d.lookup(id)
	if e == nil {
		return session.Info{}, ErrUnknownSession
	}
	old := e.h.Info()
	cwd := old.CWD
	if cwd == "" {
		cwd = e.spec.CWD
	}
	spec := session.CreateSpec{CWD: cwd, Env: e.spec.Env, Args: clearArgs(e.spec.Args, old, e.h), Headless: e.spec.Headless, Zutfile: e.spec.Zutfile.WithoutPre(), NoAdvisor: e.spec.NoAdvisor, Jail: liveJail(old, e.spec.Jail)}
	info, err := d.createLocked(spec)
	if err != nil {
		return session.Info{}, err
	}
	next := d.lookup(session.ID(info.ID))
	d.mu.Lock()
	ctrl := d.controller[id]
	d.mu.Unlock()
	if err := d.closeLocked(id, ReasonCleared, next.id); err != nil {
		d.log.Warn("close cleared session", "session", id, "err", err)
	}
	if ctrl != nil {
		if err := ctrl.subscribe(next, 0); err != nil {
			d.log.Warn("subscribe successor", "session", next.id, "err", err)
		}
		d.takeControl(ctrl, next)
	}
	return next.h.Info(), nil
}

// forkSpec makes a fork inherit the launch policy of the live session whose
// transcript it branches: cwd, args (--no-yolo, --tools, extensions, sandbox
// and model flags), env and zutfile permissions. A fork only inherits:
// client-supplied args, env and zutfile are replaced, never merged, so a fork
// cannot widen its parent's policy. When no live session owns the parent
// path the policy is unknown and the fork is rejected.
func (d *Daemon) forkSpec(spec session.CreateSpec) (session.CreateSpec, error) {
	if spec.Fork == nil {
		return spec, nil
	}
	if spec.ResumePath != "" {
		return session.CreateSpec{}, fmt.Errorf("fork cannot include resume_path: %w", session.ErrInvalidFork)
	}
	want := normParentPath(spec.Fork.ParentPath)
	var parent *entry
	var info session.Info
	for _, e := range d.entries() {
		i := e.h.Info()
		if e.parentPath != "" && e.parentPath == want {
			parent, info = e, i
			break
		}
	}
	if parent == nil {
		return session.CreateSpec{}, session.ErrForkParentNotFound
	}
	fork := *spec.Fork
	fork.ParentPath = parent.parentPath
	fork.ParentFile, _ = os.Stat(parent.parentPath)
	if fork.ParentFile == nil {
		return session.CreateSpec{}, fmt.Errorf("parent transcript unavailable: %w", session.ErrInvalidFork)
	}
	spec.Fork = &fork
	spec.CWD = info.CWD
	if spec.CWD == "" {
		spec.CWD = parent.spec.CWD
	}
	spec.Args = clearArgs(parent.spec.Args, info, parent.h)
	spec.Env = append([]string(nil), parent.spec.Env...)
	spec.Zutfile = parent.spec.Zutfile.WithoutPre()
	// NoAdvisor only narrows: a fork keeps the client's opt-out and the
	// parent's.
	spec.NoAdvisor = spec.NoAdvisor || parent.spec.NoAdvisor
	// Like the other launch policy, the jail comes from the parent's live
	// state, not from the client.
	spec.Jail = liveJail(info, parent.spec.Jail)
	return spec, nil
}

// liveJail is a successor's jail: the predecessor's live sandbox lock, else
// (older session without Info.Jailed) the jail it was created with.
func liveJail(info session.Info, created *bool) *bool {
	src := info.Jailed
	if src == nil {
		src = created
	}
	if src == nil {
		return nil
	}
	v := *src
	return &v
}

// NormalizeSessionPath returns the form in which the daemon compares
// transcript paths; a relative path is resolved against the process directory.
func NormalizeSessionPath(p string) string { return normParentPath(p) }

// normParentPath resolves symlinks when the path exists and always cleans it.
func normParentPath(p string) string {
	if p == "" {
		return ""
	}
	if !filepath.IsAbs(p) {
		if cwd, err := os.Getwd(); err == nil {
			p = cwd + string(filepath.Separator) + p
		}
	}
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return filepath.Clean(p)
}

// keepsLaunchKey reports whether the launch key and endpoint of args belong to
// providerName. A handle that does not know the owner keeps them unless args
// name another provider.
func keepsLaunchKey(args []string, providerName string, h session.Handle) bool {
	if owner, ok := h.(LaunchKeyOwner); ok {
		return owner.OwnsLaunchKey(providerName)
	}
	named := ""
	for i := 0; i < len(args) && args[i] != "--"; i++ {
		switch {
		case args[i] == "--provider" && i+1 < len(args):
			named = args[i+1]
			i++
		case takesValue(args[i]):
			i++
		}
	}
	return named == "" || strings.EqualFold(strings.TrimSpace(named), providerName)
}

// takesValue reports whether the launch flag consumes the next argument,
// whatever it looks like.
func takesValue(flag string) bool {
	switch flag {
	case "--provider", "--model", "--reasoning", "--session", "--api-key", "--base-url",
		"--system-prompt", "--append-system-prompt", "--ext", "-e", "--temperature",
		"--stats", "--cwd", "--tools", "--max-steps":
		return true
	}
	return false
}

// withoutFlags removes the named launch flags, with their values, from args up
// to the "--" terminator.
func withoutFlags(args []string, names ...string) []string {
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			return append(out, args[i:]...)
		}
		drop := slices.Contains(names, a)
		// --resume takes an optional value.
		resume := drop && (a == "-r" || a == "--resume") && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-")
		if !drop {
			out = append(out, a)
		}
		// A value goes with its flag, even one that reads as a flag.
		if (resume || takesValue(a)) && i+1 < len(args) {
			i++
			if !drop {
				out = append(out, args[i])
			}
		}
	}
	return out
}

// withFlags adds flags ahead of any "--" terminator, so they stay flags.
func withFlags(args []string, flags ...string) []string {
	at := 0
	for at < len(args) && args[at] != "--" {
		if takesValue(args[at]) {
			at++
		}
		at++
	}
	at = min(at, len(args))
	return slices.Concat(args[:at], flags, args[at:])
}

// selectionSettled reports whether the provider and model of h are its own. A
// handle that cannot tell is taken at its word.
func selectionSettled(h session.Handle) bool {
	reporter, ok := h.(SelectionReporter)
	return !ok || reporter.SelectionSettled()
}

// successorArgs aims args at the provider and model of the session described
// by info and h. The launch key, endpoint and TLS setting stay only with the
// provider they were given for. A placeholder selection is not made explicit.
func successorArgs(args []string, info session.Info, h session.Handle) []string {
	settled := selectionSettled(h)
	target := info.Provider
	if !settled {
		target = "" // The saved default decides again.
	}
	if !keepsLaunchKey(args, target, h) {
		args = withoutFlags(args, "--api-key", "--base-url", "--insecure")
	}
	if !settled {
		return args
	}
	var over []string
	if info.Provider != "" {
		args = withoutFlags(args, "--provider")
		over = append(over, "--provider", info.Provider)
	}
	if info.Model != "" {
		args = withoutFlags(args, "--model")
		over = append(over, "--model", info.Model)
	}
	return withFlags(args, over...)
}

// clearArgs is successorArgs for a fresh conversation: it also drops resume
// and session selection, and keeps the session's current reasoning.
func clearArgs(args []string, info session.Info, h session.Handle) []string {
	args = withoutFlags(args, "-c", "--continue", "-r", "--resume", "--session")
	settled := selectionSettled(h)
	args = successorArgs(args, info, h)
	if !settled {
		return args
	}
	args = withoutFlags(args, "--reasoning")
	if info.Reasoning != "" {
		args = withFlags(args, "--reasoning", info.Reasoning)
	}
	return args
}

// acceptLoop serves each connection until ctx ends or the listener closes.
func (d *Daemon) acceptLoop(ctx context.Context, ln net.Listener) {
	go func() { <-ctx.Done(); _ = ln.Close() }()
	for {
		nc, err := ln.Accept()
		if err != nil {
			if ctx.Err() == nil && !errors.Is(err, net.ErrClosed) {
				d.log.Error("accept", "err", err)
			}
			return
		}
		if uid, err := checkPeerUID(nc, d.peerUID); err != nil {
			_ = nc.Close()
			d.log.Warn("reject socket peer", "uid", uid)
			continue
		}
		c := d.newClient(nc)
		if c == nil {
			_ = nc.Close()
			continue
		}
		d.goLoop(func(context.Context) {
			err := c.conn.Serve(c.ctx)
			c.logDisconnect(err)
			c.close()
			d.clientGone(c)
		})
	}
}

// logDisconnect records connection loss, but not connections closed by shutdown.
func (c *client) logDisconnect(err error) {
	if c.d.isStopping() {
		return
	}
	reason := "error"
	var attrs []any
	switch {
	case err == nil, errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		reason = "eof"
	case errors.Is(err, context.Canceled):
		reason = "canceled"
	case errors.Is(err, daemonproto.ErrClosed), errors.Is(err, net.ErrClosed):
		reason = "closed"
	default:
		attrs = append(attrs, "err", err)
	}
	c.d.log.Info("client disconnect", append([]any{"client", c.id, "client_kind", c.clientKind(), "reason", reason}, attrs...)...)
}
