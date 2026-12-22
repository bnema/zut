package mcp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bnema/zut/packages/agent/mcp/oauth"
)

// errManagerClosed is the cause of every cancellation made by Close.
var errManagerClosed = errors.New("manager closed")

// errStartupTimeout is the cause of an attempt running out of its startup
// budget. It reads as, and matches, context.DeadlineExceeded.
var errStartupTimeout = fmt.Errorf("%w", context.DeadlineExceeded)

// ServerStatus is a snapshot of one configured server.
type ServerStatus struct {
	Name      string
	Transport string
	Connected bool
	Tools     int
	Resources bool
	Err       string
	Info      ServerInfo
}

type serverEntry struct {
	name string
	cfg  ServerConfig

	// connectMu serializes connection attempts; mu guards the fields below
	// and is never held across network or process I/O, so Status stays fast.
	connectMu sync.Mutex
	mu        sync.Mutex
	client    *Client
	tools     []Tool
	err       error
	refresher *toolRefresher
	// lease is this Manager's reference to a shared pool process (guarded by
	// Manager.mu). The client it yields is never closed by this Manager.
	lease *poolLease
}

// Manager owns the MCP connections of one zut process. It is safe for
// concurrent use; resident subagents share the primary's connections.
type Manager struct {
	cwd        string
	info       ClientInfo
	httpClient *http.Client
	authPath   string

	servers map[string]*serverEntry
	order   []string

	mu           sync.Mutex
	closed       bool
	stderrOutput *liveStderrWriter
	// onStarted, when set, receives each server's Start duration.
	onStarted func(name string, d time.Duration, err error)
	// bg tracks background starts and their onReady callbacks.
	bg sync.WaitGroup
	// pool, when set, shares stdio processes with other Managers.
	pool *Pool
	// onToolsChanged, when set, runs after a server's tool list changed.
	onToolsChanged func(server string)

	// closeCtx ends when Close begins and aborts connection attempts.
	closeCtx    context.Context
	closeCancel context.CancelFunc
	// connects tracks connection attempts; Add runs under mu while !closed.
	connects sync.WaitGroup
	// reaped is closed once Close has stopped the processes it owns.
	reaped chan struct{}
}

// SetPool makes shareable stdio servers (ServerConfig.ShareEnabled) use
// processes from p instead of per-Manager processes. Call before Start; nil
// keeps per-Manager processes.
func (m *Manager) SetPool(p *Pool) {
	m.mu.Lock()
	m.pool = p
	m.mu.Unlock()
}

// SetToolsChangedObserver registers fn to run (off any lock) after a
// server's tool list was re-read following tools/list_changed, for shared
// and per-Manager servers alike. Call before Start.
func (m *Manager) SetToolsChangedObserver(fn func(server string)) {
	m.mu.Lock()
	m.onToolsChanged = fn
	m.mu.Unlock()
}

func (m *Manager) toolsChanged(server string) {
	m.mu.Lock()
	fn := m.onToolsChanged
	m.mu.Unlock()
	if fn != nil {
		fn(server)
	}
}

// SetStartupObserver reports each server's connect+list duration during
// Start. Call before Start.
func (m *Manager) SetStartupObserver(fn func(name string, d time.Duration, err error)) {
	m.mu.Lock()
	m.onStarted = fn
	m.mu.Unlock()
}

func (m *Manager) startObserver() func(name string, d time.Duration, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.onStarted
}

// NewManager builds a manager for an already loaded configuration.
func NewManager(cfg Config, cwd string, info ClientInfo, httpClient *http.Client) *Manager {
	m := &Manager{cwd: cwd, info: info, httpClient: httpClient, servers: map[string]*serverEntry{}, reaped: make(chan struct{})}
	m.closeCtx, m.closeCancel = context.WithCancel(context.Background())
	for _, name := range sortedNames(cfg.Servers) {
		m.servers[name] = &serverEntry{name: name, cfg: cfg.Servers[name]}
		m.order = append(m.order, name)
	}
	return m
}

// SetAuthPath enables stored OAuth credentials before Start is called.
func (m *Manager) SetAuthPath(path string) { m.authPath = path }

// Empty reports whether no servers are configured.
func (m *Manager) Empty() bool { return m == nil || len(m.order) == 0 }

// Start connects every server concurrently and lists its tools. Each server
// is bounded by its own startup timeout. Failures are returned per server and
// leave the server disconnected; a later tool call retries the connection.
// The returned error is non-nil only when a server marked required failed.
func (m *Manager) Start(ctx context.Context) (failures []error, requiredErr error) {
	if m.Empty() {
		return nil, nil
	}
	var wg sync.WaitGroup
	errs := make([]error, len(m.order))
	for i, name := range m.order {
		wg.Add(1)
		go func(i int, s *serverEntry) {
			defer wg.Done()
			t := time.Now()
			_, err := m.connect(ctx, s)
			if err != nil {
				errs[i] = err
			}
			if fn := m.startObserver(); fn != nil {
				fn(s.name, time.Since(t), err)
			}
		}(i, m.servers[name])
	}
	wg.Wait()
	var required []error
	for i, err := range errs {
		if err == nil {
			continue
		}
		failures = append(failures, err)
		if m.servers[m.order[i]].cfg.Required {
			required = append(required, err)
		}
	}
	return failures, errors.Join(required...)
}

// StartBackground connects servers marked required synchronously, exactly as
// Start does for them, and starts every other server in the background.
// onReady (optional) runs once per background server when its start ends,
// with err nil when its tools are available. It is not called once Close
// began, and its ctx ends when Close begins, so it must not block past that.
// Close waits for running callbacks, so onReady must not call Close. The
// startup observer only sees required servers. Close cancels pending
// background starts and waits for them. The returned values cover required
// servers only.
func (m *Manager) StartBackground(ctx context.Context, onReady func(ctx context.Context, name string, d time.Duration, err error)) (failures []error, requiredErr error) {
	if m.Empty() {
		return nil, nil
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, fmt.Errorf("mcp: %w", errManagerClosed)
	}
	for _, name := range m.order {
		s := m.servers[name]
		if s.cfg.Required {
			continue
		}
		m.bg.Add(1)
		go func() {
			defer m.bg.Done()
			bgCtx, cancel := m.untilClose(ctx)
			defer cancel()
			t := time.Now()
			_, err := m.connect(bgCtx, s)
			d := time.Since(t)
			// bgCtx ends shortly after Close began; closed is exact.
			m.mu.Lock()
			closed := m.closed
			m.mu.Unlock()
			if onReady != nil && !closed && bgCtx.Err() == nil {
				onReady(bgCtx, s.name, d, err)
			}
		}()
	}
	m.mu.Unlock()
	var wg sync.WaitGroup
	var mu sync.Mutex
	for _, name := range m.order {
		s := m.servers[name]
		if !s.cfg.Required {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			t := time.Now()
			_, err := m.connect(ctx, s)
			if fn := m.startObserver(); fn != nil {
				fn(s.name, time.Since(t), err)
			}
			if err != nil {
				mu.Lock()
				failures = append(failures, err)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	return failures, errors.Join(failures...)
}

// connect returns a live client for s, connecting (or reconnecting after a
// dropped connection) when needed. Close aborts and waits for the attempt.
func (m *Manager) connect(ctx context.Context, s *serverEntry) (*Client, error) {
	if c := s.live(); c != nil {
		return c, nil
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, managerClosedError(s.name)
	}
	m.connects.Add(1)
	m.mu.Unlock()
	defer m.connects.Done()
	ctx, cancel := m.untilClose(ctx)
	defer cancel()
	return m.dial(ctx, s)
}

// untilClose derives a context that also ends, with cause errManagerClosed,
// when Close begins.
func (m *Manager) untilClose(ctx context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(ctx)
	stop := context.AfterFunc(m.closeCtx, func() { cancel(errManagerClosed) })
	return ctx, func() {
		stop()
		cancel(nil)
	}
}

// abortedByClose reports whether err results from Close cancelling ctx, as
// opposed to a failure, timeout or caller cancellation that came first.
// net/http reports the cancel cause rather than context.Canceled.
func abortedByClose(ctx context.Context, err error) bool {
	return context.Cause(ctx) == errManagerClosed &&
		(errors.Is(err, context.Canceled) || errors.Is(err, errManagerClosed))
}

func managerClosedError(server string) error {
	return fmt.Errorf("mcp server %q: %w", server, errManagerClosed)
}

// closedError is what an admitted attempt reports on finding the manager
// closed: what ended ctx, when that was not Close.
func closedError(ctx context.Context, server string, budget time.Duration) error {
	switch context.Cause(ctx) {
	case nil, errManagerClosed:
		return managerClosedError(server)
	case errStartupTimeout:
		return fmt.Errorf("mcp server %q: %w", server, timeoutError(budget, ctx.Err()))
	}
	return fmt.Errorf("mcp server %q: %w", server, ctx.Err())
}

// dial makes one connection attempt for connect; ctx ends when Close begins.
func (m *Manager) dial(ctx context.Context, s *serverEntry) (*Client, error) {
	startCtx, cancel := context.WithTimeoutCause(ctx, s.cfg.StartupTimeout(), errStartupTimeout)
	defer cancel()
	// Contending reconnects must respect their own startup/caller budget.
	for !s.connectMu.TryLock() {
		timer := time.NewTimer(10 * time.Millisecond)
		select {
		case <-startCtx.Done():
			timer.Stop()
			if abortedByClose(startCtx, startCtx.Err()) {
				return nil, managerClosedError(s.name)
			}
			return nil, fmt.Errorf("mcp server %q: waiting for connection: %w", s.name, startCtx.Err())
		case <-timer.C:
		}
	}
	defer s.connectMu.Unlock()
	if c := s.live(); c != nil {
		return c, nil // another caller reconnected while we waited
	}
	m.mu.Lock()
	pool := m.pool
	m.mu.Unlock()
	if pool != nil && s.cfg.ShareEnabled() {
		return m.connectPooled(ctx, pool, s)
	}
	s.mu.Lock()
	stale := s.client
	s.client = nil
	staleRefresher := s.refresher
	s.refresher = nil
	s.mu.Unlock()
	if staleRefresher != nil {
		staleRefresher.stop()
	}
	if stale != nil {
		_ = stale.Close()
	}
	m.mu.Lock()
	closed := m.closed
	var sink *stderrSink
	if m.stderrOutput != nil {
		sink = &stderrSink{output: m.stderrOutput, prefix: "mcp[" + sanitizeText(s.name, false) + "]: "}
	}
	m.mu.Unlock()
	if closed {
		return nil, closedError(startCtx, s.name, s.cfg.StartupTimeout())
	}
	// The refresher exists before the handshake so a list_changed notification
	// that arrives while the first listing is in flight is remembered, and
	// the listing is repeated once the client is published.
	refresher := newToolRefresher()
	httpClient := m.httpClient
	if m.authPath != "" && s.cfg.Kind() == "http" {
		httpClient = oauth.HTTPClient(httpClient, oauth.Store{Path: m.authPath}, s.cfg.URL, s.name)
	}
	client, err := connectWith(startCtx, s.name, s.cfg, m.cwd, m.info, httpClient, refresher.notify, sink)
	var tools []Tool
	if err == nil {
		tools, err = client.ListTools(startCtx)
		if err != nil {
			_ = closeStartupTransport(client.t)
		}
	}
	if err != nil {
		refresher.stop()
		if abortedByClose(startCtx, err) {
			err = managerClosedError(s.name)
		} else {
			// Other deadlines (caller, HTTP client, credential lock) get no
			// startupTimeoutSec hint.
			if context.Cause(startCtx) == errStartupTimeout && errors.Is(err, context.DeadlineExceeded) {
				err = timeoutError(s.cfg.StartupTimeout(), err)
			}
			err = fmt.Errorf("mcp server %q: %w", s.name, err)
		}
		s.mu.Lock()
		s.err = err
		s.mu.Unlock()
		return nil, err
	}
	// Publish under m.mu so Close either sees this client or we see closed.
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		// Close ran during the handshake; do not leak the new process.
		refresher.stop()
		_ = closeStartupTransport(client.t)
		return nil, managerClosedError(s.name)
	}
	s.mu.Lock()
	s.client = client
	s.tools = filterTools(s.cfg, tools)
	s.err = nil
	old := s.refresher
	s.refresher = refresher
	s.mu.Unlock()
	m.mu.Unlock()
	if old != nil {
		old.stop()
	}
	go func() {
		<-client.Done()
		refresher.stop()
	}()
	refresher.start(func(ctx context.Context) { m.refreshTools(ctx, s, client) })
	return client, nil
}

// live returns the current client when its connection is still usable.
func (s *serverEntry) live() *Client {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.client == nil {
		return nil
	}
	select {
	case <-s.client.Done():
		return nil
	default:
		return s.client
	}
}

// refreshTools re-lists tools after notifications/tools/list_changed. New
// definitions reach the model the next time zut builds a tool registry. It is
// only called from the server's refresher, which serializes and coalesces
// calls.
func (m *Manager) refreshTools(ctx context.Context, s *serverEntry, client *Client) {
	ctx, cancel := withTimeout(ctx, s.cfg.StartupTimeout())
	defer cancel()
	tools, err := client.ListTools(ctx)
	if err != nil {
		return
	}
	s.mu.Lock()
	current := s.client == client
	if current {
		s.tools = filterTools(s.cfg, tools)
	}
	s.mu.Unlock()
	if current {
		m.toolsChanged(s.name)
	}
}

// connectPooled connects s through the shared pool: the first connect takes
// a lease (released by Close), the process start is shared, and the raw
// tools are filtered with this Manager's own config. Callers hold
// s.connectMu.
func (m *Manager) connectPooled(ctx context.Context, pool *Pool, s *serverEntry) (*Client, error) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		// The pooled startup budget starts below, so only the caller or
		// Close can have ended ctx.
		return nil, closedError(ctx, s.name, s.cfg.StartupTimeout())
	}
	lease := s.lease
	if lease == nil {
		var err error
		lease, err = pool.acquire(s.name, s.cfg, m.cwd, m.info, func(raw []Tool) {
			m.mu.Lock()
			closed := m.closed
			m.mu.Unlock()
			if closed {
				return // late fan-out after Close
			}
			s.mu.Lock()
			s.tools = filterTools(s.cfg, raw)
			s.mu.Unlock()
			m.toolsChanged(s.name)
		})
		if err != nil {
			m.mu.Unlock()
			err = fmt.Errorf("mcp server %q: %w", s.name, err)
			s.mu.Lock()
			s.err = err
			s.mu.Unlock()
			return nil, err
		}
		s.lease = lease
	}
	m.mu.Unlock()
	client, raw, err := lease.entry.connect(ctx, s.cfg.StartupTimeout())
	if err != nil {
		// Startup-budget errors already name the timeout; caller ctx errors
		// are returned as is.
		if abortedByClose(ctx, err) {
			err = managerClosedError(s.name)
		} else {
			err = fmt.Errorf("mcp server %q: %w", s.name, err)
		}
		s.mu.Lock()
		s.err = err
		s.mu.Unlock()
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, managerClosedError(s.name)
	}
	s.mu.Lock()
	s.client = client
	s.tools = filterTools(s.cfg, raw)
	s.err = nil
	s.mu.Unlock()
	return client, nil
}

// toolRefresher coalesces list_changed notifications for one connection into
// serialized re-listings. Any number of notifications that arrive while a
// listing runs cause exactly one more listing afterwards. It does nothing
// until start installs the listing function, so notifications that arrive
// during the initial handshake are remembered rather than raced.
type toolRefresher struct {
	mu      sync.Mutex
	dirty   bool
	running bool
	stopped bool
	list    func(ctx context.Context)
	ctx     context.Context
	cancel  context.CancelFunc
}

func newToolRefresher() *toolRefresher {
	ctx, cancel := context.WithCancel(context.Background())
	return &toolRefresher{ctx: ctx, cancel: cancel}
}

// notify records that the server's tool list changed.
func (r *toolRefresher) notify() {
	r.mu.Lock()
	r.dirty = true
	r.spawnLocked()
	r.mu.Unlock()
}

// start enables listing with fn and runs it once if a notification arrived
// earlier.
func (r *toolRefresher) start(fn func(ctx context.Context)) {
	r.mu.Lock()
	r.list = fn
	r.spawnLocked()
	r.mu.Unlock()
}

// stop cancels any running listing and ignores later notifications.
func (r *toolRefresher) stop() {
	r.mu.Lock()
	r.stopped = true
	r.dirty = false
	r.mu.Unlock()
	r.cancel()
}

func (r *toolRefresher) spawnLocked() {
	if r.stopped || r.running || !r.dirty || r.list == nil {
		return
	}
	r.running = true
	go r.run()
}

func (r *toolRefresher) run() {
	for {
		r.mu.Lock()
		if r.stopped || !r.dirty {
			r.running = false
			r.mu.Unlock()
			return
		}
		r.dirty = false
		list := r.list
		r.mu.Unlock()
		list(r.ctx)
	}
}

func filterTools(cfg ServerConfig, tools []Tool) []Tool {
	out := make([]Tool, 0, len(tools))
	seen := map[string]bool{}
	for _, tool := range tools {
		if tool.Name == "" || seen[tool.Name] || !cfg.ToolAllowed(tool.Name) {
			continue
		}
		seen[tool.Name] = true
		out = append(out, tool)
	}
	return out
}

// client returns a live client for server, reconnecting when necessary.
func (m *Manager) client(ctx context.Context, server string) (*Client, ServerConfig, error) {
	if m == nil {
		return nil, ServerConfig{}, errors.New("mcp is not enabled")
	}
	s, ok := m.servers[server]
	if !ok {
		return nil, ServerConfig{}, fmt.Errorf("unknown mcp server %q", server)
	}
	c, err := m.connect(ctx, s)
	return c, s.cfg, err
}

// Servers returns configured server names in stable order.
func (m *Manager) Servers() []string {
	if m == nil {
		return nil
	}
	return append([]string(nil), m.order...)
}

// Status returns a snapshot of every server.
func (m *Manager) Status() []ServerStatus {
	if m == nil {
		return nil
	}
	out := make([]ServerStatus, 0, len(m.order))
	for _, name := range m.order {
		s := m.servers[name]
		s.mu.Lock()
		st := ServerStatus{Name: name, Transport: s.cfg.Kind(), Tools: len(s.tools)}
		if s.client != nil {
			select {
			case <-s.client.Done():
			default:
				st.Connected = true
			}
			st.Info = s.client.Info()
			st.Resources = st.Info.HasResources
		}
		if s.err != nil {
			st.Err = s.err.Error()
		}
		s.mu.Unlock()
		out = append(out, st)
	}
	return out
}

// ServerTools returns the known tool definitions of one server.
func (m *Manager) ServerTools(server string) []Tool {
	if m == nil {
		return nil
	}
	s, ok := m.servers[server]
	if !ok {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Tool(nil), s.tools...)
}

// hasResources reports whether any connected server advertises resources.
func (m *Manager) hasResources() bool {
	for _, st := range m.Status() {
		if st.Resources {
			return true
		}
	}
	return false
}

// Close stops every connection and aborts attempts still in progress, waiting
// for the server processes this Manager owns to be stopped and reaped; shared
// processes belong to the Pool. The wait after a forced kill is bounded so
// that exit cannot hang: a process the kernel does not end in time may still
// exist when Close returns. Close is idempotent, and concurrent calls all
// wait for the processes; the first also waits for onReady callbacks.
func (m *Manager) Close() error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	output := m.stderrOutput
	if m.closed {
		m.mu.Unlock()
		// The first call is still stopping processes until reaped closes.
		<-m.reaped
		output.shutdown()
		return nil
	}
	m.closed = true
	m.mu.Unlock()
	// Not under mu: cancellation can run code of a caller's context.
	m.closeCancel()
	defer output.shutdown()
	// Background starts also run onReady; wait for those callbacks.
	defer m.bg.Wait()
	var wg sync.WaitGroup
	for _, name := range m.order {
		s := m.servers[name]
		m.mu.Lock()
		lease := s.lease
		s.lease = nil
		pool := m.pool
		m.mu.Unlock()
		if lease != nil {
			// Shared process: drop the reference; the pool owns the client.
			s.mu.Lock()
			s.client = nil
			s.mu.Unlock()
			pool.release(lease)
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.mu.Lock()
			client := s.client
			s.client = nil
			refresher := s.refresher
			s.refresher = nil
			s.mu.Unlock()
			if refresher != nil {
				refresher.stop()
			}
			if client != nil {
				_ = client.Close()
			}
		}()
	}
	wg.Wait()
	// An aborted attempt stops its own process before connect returns.
	m.connects.Wait()
	close(m.reaped)
	return nil
}

// FormatStatus renders a short human-readable status table. Server-derived
// text (names, errors) is stripped of terminal control sequences.
func FormatStatus(statuses []ServerStatus) string {
	if len(statuses) == 0 {
		return "no MCP servers configured"
	}
	sort.SliceStable(statuses, func(i, j int) bool { return statuses[i].Name < statuses[j].Name })
	var b strings.Builder
	for _, st := range statuses {
		state := "disconnected"
		if st.Connected {
			state = "connected"
		}
		fmt.Fprintf(&b, "%s (%s): %s, %d tools", sanitizeText(st.Name, false), sanitizeText(st.Transport, false), state, st.Tools)
		if st.Resources {
			b.WriteString(", resources")
		}
		if st.Err != "" {
			b.WriteString("\n  error: " + sanitizeText(firstLine(st.Err), false))
		}
		b.WriteByte('\n')
	}
	return strings.TrimRight(b.String(), "\n")
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}

// SetStderrWriter enables live stdio server diagnostics. Call before Start.
func (m *Manager) SetStderrWriter(w io.Writer) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stderrOutput.stop()
	m.stderrOutput = nil
	if !m.closed && w != nil {
		m.stderrOutput = newLiveStderrWriter(w)
	}
}
