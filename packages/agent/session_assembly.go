package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/bnema/zut/packages/agent/config"
	"github.com/bnema/zut/packages/agent/extensions"
	"github.com/bnema/zut/packages/agent/extproto"
	"github.com/bnema/zut/packages/agent/mcp"
	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/agent/skills"
	"github.com/bnema/zut/packages/agent/subagents"
	"github.com/bnema/zut/packages/agent/tools"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/provider/auth"
	"github.com/bnema/zut/packages/tui"
)

// NewSessionDeps assembles the terminal-free resources of one daemon-owned
// session from a client's CreateSpec. It mirrors the interactive assembly in
// cli.go (Resolve, extensions, subagent runtime, MCP, confirmation gate and
// session file) but takes the working directory and environment from the spec
// rather than the process. The returned cleanup releases every resource and
// is safe to call more than once.
//
// ctx bounds startup work only (Resolve, extension readiness, opening the
// session file). Long-lived pieces (agent tool/assistant hooks, MCP
// connections and extension processes) use context.WithoutCancel(ctx), so a
// cancelled create request never tears down a running session; cleanup owns
// their lifetime. Provider credentials and endpoints are read from spec.Env,
// as the CLI would from that shell; the auth store keeps its priority.
// Interactive pickers are never used: --resume needs an ID or ResumePath.
//
// Scheduler, Directory, DeferredStore and Clock are left for the daemon
// factory. The factory must call BindSessionHooks once the controller exists
// so extension hooks, confirmations and questions reach it.
func NewSessionDeps(ctx context.Context, spec session.CreateSpec, version string) (session.Deps, func(), error) {
	deps, cleanup, _, err := newSessionDeps(ctx, spec, version)
	return deps, cleanup, err
}

// newSessionDeps is NewSessionDeps plus the captured zutfile entry.pre shell
// output, handed to the daemon factory for the create response.
func newSessionDeps(ctx context.Context, spec session.CreateSpec, version string) (session.Deps, func(), string, error) {
	return newSessionDepsTimed(ctx, spec, version, nil, nil)
}

// newSessionDepsTimed is newSessionDeps with optional per-phase startup
// timing logs (nil logs nothing).
func newSessionDepsTimed(ctx context.Context, spec session.CreateSpec, version string, timer *startupTimer, pool *mcp.Pool) (session.Deps, func(), string, error) {
	if !filepath.IsAbs(spec.CWD) {
		return session.Deps{}, nil, "", fmt.Errorf("session cwd must be absolute: %q", spec.CWD)
	}
	args, err := ParseArgs(spec.Args)
	if err != nil {
		return session.Deps{}, nil, "", fmt.Errorf("parse session args: %w", err)
	}
	// The creating client owns cwd and env; ParseArgs' process defaults are
	// replaced so no process state leaks into the session.
	args.CWD = filepath.Clean(spec.CWD)
	args.Env = append([]string{}, spec.Env...)
	if spec.ResumePath != "" {
		args.Session = spec.ResumePath
		args.Continue, args.Resume, args.ResumeSessionID = false, false, ""
	}
	if args.Resume && args.ResumeSessionID == "" {
		return session.Deps{}, nil, "", errors.New("resume requires a session id or ResumePath; pick on the client")
	}
	applyZutfileSpec(&args, spec.Zutfile)
	args.NoAdvisor = spec.NoAdvisor
	timer.phase("parse args")

	a := &sessionAssembly{args: args, version: version, bind: newSessionBindings(), timer: timer, mcpPool: pool, cacheTTL: sessionCacheTTL(spec), lateOpened: make(chan struct{})}
	ok := false
	defer func() {
		if !ok {
			a.cleanup()
		}
	}()
	if err := a.build(ctx, spec); err != nil {
		return session.Deps{}, nil, "", err
	}
	ok = true
	deps := a.deps()
	deps.Headless = spec.Headless
	deps.HeadlessOrchestrate = spec.Headless && args.Orchestrate
	deps.PreloadSkillPins = !args.NoSkill
	deps.FreshConversation = a.fresh
	preOutput := a.preOutput
	a.preOutput = "" // handed off; the assembly keeps no copy
	return deps, a.cleanup, preOutput, nil
}

// mcpServerReady runs when a background MCP server finished starting. A
// failure is surfaced like a startup failure; a success asks the session to
// rebuild its tools once idle (before binding, the request is remembered).
func (a *sessionAssembly) mcpServerReady(ctx context.Context, name string, d time.Duration, err error) {
	a.timer.item("mcp", name, d, err, "background", true)
	if err != nil {
		a.bind.hooks().Notify("mcp", "error", err.Error())
		return
	}
	a.bind.requestToolRefresh()
}

// BindToolRefresh connects the session's non-blocking, coalescing tool
// refresh (normally session.Controller.RequestToolRefresh) so tools of MCP
// servers that finish starting, or change, after creation reach the agent.
// A request made before binding runs once at bind time.
func BindToolRefresh(deps session.Deps, refresh func()) error {
	host, ok := deps.Extensions.(*sessionExtensionHost)
	if !ok || host == nil || host.bind == nil {
		return errors.New("session deps were not built by NewSessionDeps")
	}
	host.bind.setToolRefresh(refresh)
	return nil
}

// BindSessionHooks connects late-bound placeholders to the controller built
// from deps. hooks receives extension host callbacks (buffered until bound),
// confirmer answers the confirmation gate and asker answers ask_user_question.
func BindSessionHooks(deps session.Deps, hooks extensions.HostHooks, confirmer core.Confirmer, asker tools.QuestionAsker) error {
	host, ok := deps.Extensions.(*sessionExtensionHost)
	if !ok || host == nil || host.bind == nil {
		return errors.New("session deps were not built by NewSessionDeps")
	}
	if confirmer != nil && deps.ConfirmGate != nil {
		deps.ConfirmGate.SetConfirmer(confirmer)
	}
	host.bind.setAsker(asker)
	host.bind.setHooks(hooks)
	// Register first, then reconcile once to cover changes between the
	// controller's initial snapshot and binding.
	if target, ok := hooks.(interface{ CommandsChanged() }); ok && host.Manager != nil {
		host.SetOnCommandsChanged(target.CommandsChanged)
		target.CommandsChanged()
	}
	return nil
}

// sessionAssembly owns the per-session state shared by the Deps adapters. mu
// mirrors runInteractive's persistMu and transition its sessionTransitionMu.
type sessionAssembly struct {
	daemonID string
	args     Args
	version  string
	bind     *sessionBindings
	// cacheTTL is the prompt-cache lifetime requested by this session's
	// agents; see sessionCacheTTL.
	cacheTTL string

	r          Resolved
	sandbox    *tools.Sandbox
	initialCfg config.Config
	authMgr    *auth.Manager
	extMgr     *extensions.Manager
	extAdapter *extToolAdapter
	runtime    *subagentRuntime
	gate       *core.ConfirmGate
	webGuard   *webSearchSessionGuard
	stopMCP    func()
	reloadDone chan struct{}

	transition sync.RWMutex
	mu         sync.Mutex
	sess       *core.Session
	// requested is the transcript the launch asked for and did not open.
	requested string
	// launchProvider is args.launchOwner: written once during assembly, so it
	// is read without a lock.
	launchProvider string
	// providerUnchosen records that no flag, setting or transcript named a
	// provider, so a login after launch decides it.
	providerUnchosen bool
	// closed stops late builds from opening a session file after cleanup.
	closed bool
	// unsavedNotified records that the user was told why nothing is saved.
	unsavedNotified bool
	// lateOpened closes, once, when a session file is created after assembly.
	lateOpened chan struct{}
	lateSignal sync.Once
	baseline   int
	fresh      bool
	live       *core.Agent
	next       *core.Agent
	provider   string
	model      string
	authMethod string
	planSnaps  map[string]core.PlanUpdate

	webSearchAllowed                                                   bool
	autoAllowed, autoStatusAllowed, autoStopAllowed, autoResumeAllowed bool
	autoInterruptAllowed, fastMode                                     bool

	preOutput   string // captured entry.pre shell output for the create response
	timer       *startupTimer
	mcpPool     *mcp.Pool
	cleanupOnce sync.Once
}

func (a *sessionAssembly) build(ctx context.Context, spec session.CreateSpec) error {
	life := context.WithoutCancel(ctx)
	timer := a.timer
	a.initialCfg, _ = config.Load()
	if a.initialCfg.Goals.MaxTokenBudget != nil && *a.initialCfg.Goals.MaxTokenBudget == 0 {
		return errors.New("goals.max_token_budget must be greater than zero")
	}
	timer.phase("config load")

	manager, stopMCP, mcpErrs, err := startSessionMCP(life, a.args, a.args.Env, mcpStartOptions{
		Pool:         a.mcpPool,
		ToolsChanged: func(string) { a.bind.requestToolRefresh() },
		Timer:        timer,
		OnReady:      a.mcpServerReady,
	})
	if err != nil {
		return err
	}
	a.stopMCP = stopMCP
	a.args.mcpManager = manager
	a.args.mcpStartupErrors = append(a.args.mcpStartupErrors, mcpErrs...)
	timer.phase("mcp startup (required servers)")

	a.r, err = a.resolveLaunch(ctx, spec)
	if err != nil {
		return err
	}
	timer.reset()
	if a.args.PermissionSet != nil && (a.r.Sandbox == nil || a.r.Sandbox.Permissions != a.args.PermissionSet) {
		return errors.New("zutfile permissions could not be applied to the session sandbox")
	}
	a.authMgr = auth.NewManager(AuthStoreFor())
	a.sandbox = a.r.Sandbox
	// A successor inherits its predecessor's live jail; the tools share
	// this sandbox pointer, so this precedes any agent build.
	if spec.Jail != nil && a.sandbox != nil {
		if *spec.Jail {
			a.sandbox.Lock()
		} else {
			a.sandbox.Unlock()
		}
	}
	a.provider, a.model = a.r.Provider, a.r.Model
	a.launchProvider = a.args.launchOwner
	timer.phase("auth manager")

	a.attachQuestionAsker(a.r.ToolRegistry)
	extOpts := []extensions.Option{extensions.WithEnv(a.args.Env), extensions.WithCWD(a.r.CWD)}
	if timer != nil {
		extOpts = append(extOpts, extensions.WithStartupObserver(func(name, phase string, d time.Duration, err error) {
			timer.item("extension", name, d, err, "step", phase)
		}))
	}
	a.extMgr = extensions.New(config.ZutHome(), a.r.CWD, a.version, a.r.Provider, a.r.Model, a.bind.hooks(), extOpts...)
	var startupErrs []error
	startupErrs = append(startupErrs, a.extMgr.LoadExplicit(life, a.args.Exts)...)
	if !a.args.NoExt {
		startupErrs = append(startupErrs, a.extMgr.Discover(life)...)
	}
	timer.phase("extensions spawn (all)")
	a.extMgr.WaitForReady(3 * time.Second)
	timer.phase("extensions wait ready (all)")
	for _, e := range startupErrs {
		a.bind.hooks().Notify("extensions", "error", e.Error())
	}
	for _, msg := range a.args.mcpStartupErrors {
		a.bind.hooks().Notify("mcp", "error", msg)
	}
	a.extAdapter = &extToolAdapter{mgr: a.extMgr}
	a.r.MergeExtensionTools(a.extAdapter)

	a.webGuard = &webSearchSessionGuard{}
	a.runtime = newSubagentRuntime(subagentRuntimeConfig{
		Args:            a.args,
		Root:            filepath.Join(config.ZutHome(), "subagents"),
		RepoRoot:        a.r.CWD,
		Provider:        a.r.Provider,
		KeyProvider:     a.launchProvider,
		Model:           a.r.Model,
		Reasoning:       a.r.Reasoning,
		BaseURL:         a.r.BaseURL,
		InsecureTLS:     a.r.InsecureTLS,
		FastMode:        a.r.FastMode,
		ContextWindow:   a.r.ContextWindow,
		Policy:          subagentPolicyFromConfig(a.initialCfg.Subagents),
		WebSearchPolicy: webSearchPolicyForRegistry(a.r.WebSearchPolicy, a.r.ToolRegistry),
		WebSearchGuard:  a.webGuard,
		ActiveProvider:  func() string { a.mu.Lock(); defer a.mu.Unlock(); return a.provider },
		ActiveModel:     func() string { a.mu.Lock(); defer a.mu.Unlock(); return a.model },
	})
	timer.phase("subagent supervisor")
	a.reloadDone = make(chan struct{})
	if resident := a.runtime.ResidentManager(); resident != nil {
		go func() {
			defer close(a.reloadDone)
			if text := residentReconcileNotice(resident.Reconcile()); text != "" {
				a.bind.hooks().Notify("subagents", "warning", text)
			}
		}()
	} else {
		close(a.reloadDone)
	}
	a.prepareResolvedRegistry(a.r.ToolRegistry, a.r.WebSearchPolicy)
	initialPolicy := webSearchPolicyForRegistry(a.r.WebSearchPolicy, a.r.ToolRegistry)
	a.webGuard.setAvailable(initialPolicy == subagents.WebSearchAllow)
	a.runtime.SetWebSearchPolicy(initialPolicy)

	// The gate always exists so the controller can bind a confirmer; NoYolo
	// alone decides whether a tool call consults it (cli.go:1781–1831).
	a.gate = core.NewConfirmGate(nil)

	// Reload runs off-actor; a turn or shell can start after its idle check.
	a.extMgr.SetOnReload(a.bind.requestToolRefresh)

	timer.phase("registry prepare + hooks")
	if err := a.openSession(ctx, life, spec); err != nil {
		return err
	}
	if err := a.runStartupPre(life); err != nil {
		return err
	}
	timer.phase("zutfile entry.pre", "ran", a.args.StartupPre != "")
	return nil
}

// resolveLaunch resolves the launch selection. A requested transcript brings
// its own provider and model, which count when the saved default is unusable,
// unless --provider names another.
func (a *sessionAssembly) resolveLaunch(ctx context.Context, spec session.CreateSpec) (Resolved, error) {
	// The launch key, base URL and TLS exception belong to --provider, else to
	// the saved default, even an unknown one. Every later resolution inherits
	// the owner and never reassigns it.
	named := effectiveCatalogProvider(a.args.Provider)
	a.args.launchOwner = firstNonEmpty(named, "anthropic")
	// With no provider named and no key, the provider this launch finds a
	// credential for, stored in the transcript or by automatic fallback, owns
	// the base URL and TLS exception: it resolves without an owner. A launch
	// that finds none leaves them to anthropic.
	unowned := named == "" && a.args.APIKey == ""
	settle := func(args Args) (Resolved, error) {
		if unowned {
			args.launchOwner = ""
		}
		r, err := resolve(args, false, a.timer)
		if unowned && err == nil && r.HasCredential() {
			a.args.launchOwner = canonicalProvider(r.Provider)
		}
		return r, err
	}
	args := syncDaemonCatalog(a.args)
	providerName, model := a.storedSelection(ctx, spec)
	a.providerUnchosen = providerName == "" && named == ""
	if providerName != "" {
		if !isKnownProvider(providerName) {
			return Resolved{}, fmt.Errorf("rebuild agent for session provider %q/model %q: %w %q; resume with --provider and --model to choose another one",
				providerName, model, errUnknownProvider, providerName)
		}
		next := a.args
		next.Provider, next.Model = providerName, firstNonEmpty(strings.TrimSpace(a.args.Model), model)
		stored, err := settle(syncDaemonCatalog(next))
		if err != nil || stored.HasCredential() {
			return stored, err
		}
		// Neither may be usable: wait for a login on the stored provider.
		// A usable default is kept, so that resuming reports what the stored
		// selection is missing.
		r, err := settle(syncDaemonCatalog(a.args))
		if err == nil && r.HasCredential() {
			_ = tools.CloseLSPManagers(stored.ToolRegistry)
			return r, nil
		}
		if err == nil {
			_ = tools.CloseLSPManagers(r.ToolRegistry)
		}
		return stored, nil
	}
	// With --provider, the transcript still gives the model when it was saved
	// for that provider.
	if args.Model == "" {
		stored, model := a.transcriptSelection(ctx, spec)
		if args.Provider != "" && model != "" && modelFollows(args.Provider, stored, model, args.modelCatalog) {
			args.Model = model
		}
	}
	return settle(args)
}

// storedSelection returns the provider and model stored in the transcript the
// launch asks for. It is empty when --provider was given, or when there is no
// readable transcript with both.
func (a *sessionAssembly) storedSelection(ctx context.Context, spec session.CreateSpec) (string, string) {
	if strings.TrimSpace(a.args.Provider) != "" {
		return "", ""
	}
	return a.transcriptSelection(ctx, spec)
}

// transcriptSelection returns the provider and model stored in the requested
// transcript, whatever the flags say.
func (a *sessionAssembly) transcriptSelection(ctx context.Context, spec session.CreateSpec) (string, string) {
	if a.args.NoSess {
		return "", ""
	}
	path := requestedTranscript(ctx, a.args, a.args.CWD)
	if spec.Fork != nil {
		path = spec.Fork.ParentPath
	}
	if path == "" {
		return "", ""
	}
	// Opening it reports a transcript that cannot be read.
	snapshot, err := core.ReadSessionSnapshotContext(ctx, path)
	if err != nil {
		return "", ""
	}
	providerName, model := strings.TrimSpace(snapshot.Meta.Provider), strings.TrimSpace(snapshot.Meta.Model)
	if providerName == "" || model == "" {
		return "", ""
	}
	return providerName, model
}

// argsFor returns the launch args aimed at providerName and model; an empty
// one keeps the launch value.
func (a *sessionAssembly) argsFor(providerName, model string) Args {
	next := a.args
	if providerName != "" {
		next.Provider = providerName
	}
	if model != "" {
		next.Model = model
	}
	return next
}

// adoptAgent wires a newly built agent. The first one after a launch without
// a credential also opens the session file.
func (a *sessionAssembly) adoptAgent(ag *core.Agent, r Resolved) *core.Agent {
	if ag != nil {
		a.openLateSession(ag, r.Provider, r.Model)
	}
	return a.wireAgentPersist(ag, r.AuthMethod)
}

func (a *sessionAssembly) openLateSession(ag *core.Agent, providerName, model string) {
	sess, unsaved, err := a.createLateSession(providerName, model)
	switch {
	case err != nil:
		a.bind.hooks().Notify("session", "error", "this conversation is not saved: "+err.Error())
	case unsaved:
		a.bind.hooks().Notify("session", "warning", "this conversation is not saved: the requested session was not opened; resume it with /resume or start a new one")
	}
	if sess == nil {
		return
	}
	if err := ag.BindSessionID(sess.Meta.ID); err != nil {
		a.bind.hooks().Notify("session", "error", err.Error())
	}
	a.runtime.SetActiveSession(context.Background(), sess)
	a.extMgr.EmitSessionEvent("session_opened", sessionContext(sess), nil)
}

// createLateSession creates the session file of a launch that opened none. A
// requested transcript that exists is neither overwritten nor shadowed by
// another; unsaved then asks the caller to say so, once.
func (a *sessionAssembly) createLateSession(providerName, model string) (sess *core.Session, unsaved bool, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed || a.sess != nil || a.args.NoSess {
		return nil, false, nil
	}
	path := a.requested
	exists := false
	if path != "" {
		_, statErr := os.Lstat(path)
		exists = !errors.Is(statErr, fs.ErrNotExist)
	}
	// An unresolved --resume names a transcript zut could not identify.
	if exists || (path == "" && a.args.Resume) {
		unsaved, a.unsavedNotified = !a.unsavedNotified, true
		return nil, unsaved, nil
	}
	if path != "" {
		sess, err = core.NewSessionAtPath(path, a.args.CWD, providerName, model, a.version)
	} else {
		sess, err = core.NewSession(agentSessionsRoot(config.ZutHome(), a.args), a.args.CWD, providerName, model, a.version)
	}
	if err != nil {
		return nil, false, err
	}
	if err := sess.AddDaemonID(a.daemonID); err != nil {
		return nil, false, errors.Join(err, sess.Close())
	}
	a.sess = sess
	if a.lateOpened != nil {
		a.lateSignal.Do(func() { close(a.lateOpened) })
	}
	return sess, false, nil
}

// applyZutfileSpec copies `zut run` settings onto args parsed from the spec.
func applyZutfileSpec(args *Args, z *session.ZutfileSpec) {
	if z == nil {
		return
	}
	args.AgentName, args.AgentDataDir, args.StartupPre = z.Name, z.DataDir, strings.TrimSpace(z.Pre)
	if z.Permissions != nil {
		perms := *z.Permissions
		args.PermissionSet = &perms
	}
	args.ExtraSkillDirs = append(append([]string{}, z.SkillDirs...), args.ExtraSkillDirs...)
}

// runStartupPre runs zutfile entry.pre once on the prepared agent, as the
// in-process modes did, then reloads extensions, skills and tools it may
// have installed. Shell output is returned to the creating client only.
func (a *sessionAssembly) runStartupPre(ctx context.Context) error {
	if a.args.StartupPre == "" {
		return nil
	}
	var out startupPreOutput
	if err := runZutfileStartupPreEnv(ctx, a.args.StartupPre, a.r.CWD, a.args.Env, a.sandbox, a.next, nil, &out); err != nil {
		return err
	}
	if out.Len() > 0 {
		a.preOutput = out.String()
	}
	if a.next == nil {
		return nil
	}
	_ = a.extMgr.Reload(ctx, 2*time.Second)
	return sessionToolRefresher{a}.RefreshTools()
}

// openSession creates, opens, resumes or forks the session file as
// runInteractive does, leaving the prepared agent for the first BuildAgent.
func (a *sessionAssembly) openSession(ctx, life context.Context, spec session.CreateSpec) error {
	if spec.Fork != nil {
		if spec.ResumePath != "" {
			return fmt.Errorf("fork cannot include resume_path: %w", session.ErrInvalidFork)
		}
		root := agentSessionsRoot(config.ZutHome(), a.args)
		forkCtx := ctx
		if sideChat(spec) {
			// Nothing refreshes a side chat's view, so it must not keep one.
			forkCtx = core.WithoutSharedContext(ctx)
		}
		path, err := core.BranchSessionChecked(forkCtx, spec.Fork.ParentPath, root, a.args.CWD, a.version, spec.Fork.UpToMessage, spec.Fork.Hidden, spec.Fork.HistorySegment, spec.Fork.ParentFile)
		if err != nil {
			return fmt.Errorf("fork session: %w", err)
		}
		a.args.Session = path
		a.args.Continue, a.args.Resume, a.args.ResumeSessionID = false, false, ""
	}
	var ag *core.Agent
	method := a.r.AuthMethod
	a.authMethod = method
	if a.r.HasCredential() {
		ag = a.wireAgentExt(life, a.r.newInteractiveAgent())
	}
	a.timer.phase("provider client + agent", "has_credential", ag != nil)
	// Without credentials, a normal launch still starts a fresh conversation.
	// Do not arm pending restoration requests whose transcript was not opened.
	a.fresh = a.args.NoSess || (ag == nil && a.args.Session == "" && !a.args.Continue && !a.args.Resume)
	notice := a.r.modelNotice
	if !a.args.NoSess && ag != nil {
		sess, fresh, err := openOrCreateSessionState(ctx, a.args, a.r, ag, a.version)
		if err != nil {
			return err
		}
		a.fresh = fresh
		a.baseline = len(ag.Messages())
		if sess != nil {
			candidate, err := applySessionResume(sess, ag, a.r.Provider, a.r.Model,
				strings.TrimSpace(a.args.Provider) != "", strings.TrimSpace(a.args.Model) != "",
				func(p, m string) (*core.Agent, string, string, error) {
					ag, r, err := a.buildFor(life, p, m, false, false)
					method, notice = r.AuthMethod, r.modelNotice
					return ag, r.Provider, r.Model, err
				})
			if err != nil {
				return err
			}
			sess, ag = candidate.session, candidate.agent
			a.baseline = candidate.fullMessageCount
			a.planSnaps = candidate.planSnapshots
			a.provider, a.model = candidate.provider, candidate.model
			a.r.Provider, a.r.Model = candidate.provider, candidate.model
		}
		a.sess = sess
	}
	if a.sess == nil {
		a.requested = requestedTranscript(ctx, a.args, a.r.CWD)
	}
	a.timer.phase("session file open/resume", "fresh", a.fresh)
	a.notifyModel(notice)
	a.wireAgentPersist(ag, method)
	a.next = ag
	announceSession(a.extMgr, a.sess)
	a.runtime.SetActiveSession(ctx, a.sess)
	return nil
}

// requestedTranscript names the transcript args ask for, chosen as
// openOrCreateSessionState does, for a launch that opens none. It is empty when
// there is none or it cannot be identified. A relative --session is resolved
// against the session's directory here, unlike by core.OpenSession, which
// leaves it to the process's.
func requestedTranscript(ctx context.Context, args Args, cwd string) string {
	path := ""
	switch {
	case args.Session != "":
		path = args.Session
	case args.Continue:
		path = core.LatestSession(agentSessionsRoot(config.ZutHome(), args), args.CWD)
	case args.Resume && args.ResumeSessionID != "":
		path, _ = core.FindManagedSessionByID(ctx, config.ZutHome(), args.ResumeSessionID)
	}
	if path != "" && !filepath.IsAbs(path) {
		path = filepath.Join(cwd, path)
	}
	return path
}

func (a *sessionAssembly) attachQuestionAsker(reg core.Registry) {
	if tool, ok := reg[tools.AskUserQuestionToolName].(*tools.AskUserQuestionTool); ok {
		tool.Asker = a.bind.asker
	}
}

func (a *sessionAssembly) prepareRegistry(reg core.Registry) core.Registry {
	a.attachQuestionAsker(reg)
	return a.runtime.PrepareRegistry(reg)
}

func (a *sessionAssembly) prepareResolvedRegistry(reg core.Registry, policy subagents.WebSearchPolicy) {
	a.attachQuestionAsker(reg)
	a.runtime.PrepareResolvedRegistry(reg, policy)
}

// confirmationExempt names tools that never ask for per-call confirmation:
// ask_user_question and sessions are user-facing already, and the advisor was
// explicitly enabled by the user through config or /advisor.
func confirmationExempt(name string) bool {
	switch name {
	case tools.AskUserQuestionToolName, tools.SessionsToolName, tools.AdvisorToolName:
		return true
	}
	return false
}

// wireAgentExt mirrors runInteractive's extension and confirmation hooks.
func (a *sessionAssembly) wireAgentExt(ctx context.Context, ag *core.Agent) *core.Agent {
	if ag == nil {
		return nil
	}
	extMgr, gate, noYolo := a.extMgr, a.gate, a.args.NoYolo
	ag.BeforeToolExecuteContext = func(callCtx context.Context, call provider.ToolCallBlock) (bool, string, json.RawMessage) {
		r := extMgr.InterceptToolCall(callCtx, call.ID, call.Name, call.Arguments)
		if r.Block {
			return false, r.Reason, nil
		}
		// An interrupted interception reports no block: that is not approval.
		if err := callCtx.Err(); err != nil {
			return false, core.ConfirmationWithdrawnReason(err), nil
		}
		effectiveArgs := call.Arguments
		if len(r.ModifiedArgs) > 0 && json.Valid(r.ModifiedArgs) {
			effectiveArgs = r.ModifiedArgs
		}
		if noYolo && !confirmationExempt(call.Name) {
			var content strings.Builder
			_, currentTools := ag.PromptConfig()
			key := confirmationKeyFor(currentTools, call.Name, effectiveArgs)
			if tool, err := currentTools.Get(call.Name); err == nil {
				if previewer, ok := tool.(core.ToolPreviewer); ok {
					preview, err := previewer.Preview(callCtx, effectiveArgs)
					if err != nil {
						return false, err.Error(), nil
					}
					for _, block := range preview.Content {
						if text, ok := block.(provider.TextBlock); ok {
							if content.Len() > 0 {
								content.WriteString("\n")
							}
							content.WriteString(text.Text)
						}
					}
					// A call that cannot be previewed cannot be approved: a
					// parallel call may make its reference valid right after.
					if preview.IsError {
						return false, content.String(), nil
					}
				}
			}
			ok, reason, _ := gate.CheckToolCallContext(callCtx, core.ToolCallConfirmation{
				ID:      call.ID,
				Name:    call.Name,
				Key:     key,
				Summary: core.BuildPreview(effectiveArgs, 120),
				Content: content.String(),
				Origin:  call.Origin,
			})
			if !ok {
				return false, reason, nil
			}
		}
		return true, "", r.ModifiedArgs
	}
	ag.BeforeTurnContext = func(turnCtx context.Context, step int) (bool, string, string) {
		r := extMgr.InterceptTurnStart(turnCtx, step)
		return !r.Block, r.Reason, r.Context
	}
	ag.BeforeAssistantMessage = func(text string) (bool, string, string) {
		r := extMgr.InterceptAssistantMessage(ctx, text)
		if r.Block {
			return false, r.Reason, ""
		}
		return true, "", r.ReplaceText
	}
	ag.OnEvent = func(ev core.AgentEvent) { fanoutAgentEvent(extMgr, ev) }
	return ag
}

// sessionCacheTTL picks the prompt-cache lifetime for a session's agents.
// Interactive sessions are long-lived and idle between user prompts, so they
// keep their cache for an hour. Headless sessions (print, JSON, RPC, /btw)
// are short-lived and keep the cheaper provider default. Resident children
// are built elsewhere and also keep the default.
func sessionCacheTTL(spec session.CreateSpec) string {
	if spec.Headless {
		return ""
	}
	return provider.PromptCacheTTL1h
}

// wireAgentPersist mirrors runInteractive's per-message persistence hooks and
// records the agent as the live one used by flush, plan and refresh paths.
func (a *sessionAssembly) wireAgentPersist(ag *core.Agent, method string) *core.Agent {
	if ag == nil {
		return nil
	}
	ag.CacheTTL = a.cacheTTL
	a.mu.Lock()
	current := a.sess
	a.live, a.authMethod = ag, method
	// Session meta is written under a.mu, so copy the agent-owned state here.
	var seed core.SessionMeta
	if current != nil {
		seed = core.SessionMeta{
			Started:        current.Meta.Started,
			Timezone:       current.Meta.Timezone,
			TimezoneOffset: current.Meta.TimezoneOffset,
			Plan:           &core.SessionPlan{Steps: current.Meta.PlanSteps()},
			Rules:          &core.SessionRules{Rules: current.Meta.RuleList()},
			Skills:         current.Meta.SkillList(),
		}
	}
	a.mu.Unlock()
	if current != nil {
		ag.SetSessionTimeContext(seed.Started, seed.Timezone, seed.TimezoneOffset)
		// A model swap or rescue builds a fresh agent: seed the agent-owned
		// state from the session so it survives the swap and later compactions.
		seedAgentSessionState(ag, &seed)
	}
	ag.OnSkillsRetained = func(skills []core.RetainedSkill) {
		var err error
		a.withSession(func(s *core.Session) { err = s.UpdateSkills(skills) })
		if err != nil {
			// The live agent keeps the skill; only a resumed or rebuilt agent
			// would miss it, so warn instead of failing the turn.
			a.bind.hooks().Notify("session", "warning", "retained skills were not saved: "+err.Error())
		}
	}
	ag.OnMessageAppended = func(m provider.Message) {
		a.withSession(func(s *core.Session) {
			if err := s.AppendMessage(m); err == nil {
				a.baseline++
			}
		})
	}
	ag.OnUsage = func(cum provider.Usage) { a.withSession(func(s *core.Session) { _ = s.AppendUsage(cum, cum) }) }
	ag.OnRetryLifecycle = func(rec core.RetryLifecycleRecord) {
		a.withSession(func(s *core.Session) { s.RecordRetryLifecycle(rec) })
	}
	ag.OnTranscriptCompacted = func(messages []provider.Message) {
		var ctxInfo *extproto.SessionContext
		var states map[string]json.RawMessage
		a.withSession(func(s *core.Session) {
			if err := s.AppendCompaction(messages); err == nil {
				a.baseline = len(messages)
				ctxInfo = sessionContext(s)
				states = copyExtensionStates(s.ExtensionState)
			}
		})
		if ctxInfo != nil {
			a.extMgr.EmitSessionEvent("session_compacted", ctxInfo, states)
		}
	}
	a.bindToolResultSession(ag, current)
	return ag
}

func (a *sessionAssembly) bindToolResultSession(ag *core.Agent, bound *core.Session) {
	if ag == nil {
		return
	}
	budget := a.initialCfg.Goals.MaxTokenBudget
	ag.CommitToolResult = func(_ string, result core.ToolResult) error {
		a.mu.Lock()
		defer a.mu.Unlock()
		return persistToolResultState(a.extMgr, bound, result, budget)
	}
}

// withSession runs fn under the transition read lock and persistence lock
// when a session file is open.
func (a *sessionAssembly) withSession(fn func(*core.Session)) {
	a.transition.RLock()
	defer a.transition.RUnlock()
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.sess != nil {
		fn(a.sess)
	}
}

func (a *sessionAssembly) liveAgent() *core.Agent {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.live
}

func (a *sessionAssembly) liveAuthMethod() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.authMethod
}

// buildFor resolves a fresh agent. rescue drops launch-time key/base-url
// overrides exactly as runInteractive's buildAgentForRescue. strict refuses a
// model that is not listed for the provider.
func (a *sessionAssembly) buildFor(ctx context.Context, providerOverride, modelOverride string, rescue, strict bool) (*core.Agent, Resolved, error) {
	next := a.argsFor(providerOverride, modelOverride)
	next.strictModel = strict
	if rescue {
		// The TLS exception was given for the endpoint in use at launch: keep
		// it only when dropping --base-url leaves that endpoint.
		if next.BaseURL != "" && next.BaseURL != provider.CustomProviders()[canonicalProvider(next.Provider)].BaseURL {
			next.InsecureTLS = false
		}
		next.APIKey, next.BaseURL = "", ""
	}
	resolved, err := Resolve(syncDaemonCatalog(next), true)
	if err != nil {
		return nil, Resolved{}, err
	}
	resolved.UseSandbox(a.sandbox)
	a.runtime.SetProvider(resolved.Provider)
	a.runtime.SetModel(resolved.Model)
	a.runtime.SetContextWindow(resolved.ContextWindow)
	a.runtime.SetProviderSettings(resolved.BaseURL, resolved.InsecureTLS)
	a.runtime.SetFastMode(resolved.FastMode)
	resolved.MergeExtensionTools(a.extAdapter)
	a.prepareResolvedRegistry(resolved.ToolRegistry, resolved.WebSearchPolicy)
	return a.wireAgentExt(ctx, resolved.newInteractiveAgent()), resolved, nil
}

// selectionChanges reports whether the requested pair differs from the
// session's current one; an empty part keeps the current value.
func (a *sessionAssembly) selectionChanges(providerName, model string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	providerName = canonicalProvider(providerName)
	return (providerName != "" && providerName != a.provider) || (model != "" && model != a.model)
}

// modelNoteSource names the source of the session's model warnings.
const modelNoteSource = "model"

// notifyModel tells the user what Resolve assumed about the session's model.
func (a *sessionAssembly) notifyModel(notice string) {
	if notice != "" {
		a.bind.hooks().Notify(modelNoteSource, "warning", notice)
	}
}

// writeModelWarning prints note on w when it is from notifyModel. Clients
// without a note display use it, so that the warning is not lost. w may be nil.
func writeModelWarning(w io.Writer, note session.Note) {
	if w == nil || note.Level != "warning" {
		return
	}
	if notice, ok := strings.CutPrefix(note.Text, "["+modelNoteSource+"] "); ok {
		// An extension may use this source too: print one clean line.
		fmt.Fprintf(w, "warning: %s\n", strings.Join(strings.Fields(tui.SanitizePlainText(notice)), " "))
	}
}

func (a *sessionAssembly) cleanup() {
	a.cleanupOnce.Do(func() {
		a.mu.Lock()
		live := a.live
		a.closed = true
		a.mu.Unlock()
		var errs []error
		if live != nil {
			if err := tools.CloseLSPManagers(live.ToolsSnapshot()); err != nil {
				errs = append(errs, fmt.Errorf("close agent lsp: %w", err))
			}
		}
		if err := tools.CloseLSPManagers(a.r.ToolRegistry); err != nil {
			errs = append(errs, fmt.Errorf("close lsp: %w", err))
		}
		if a.extMgr != nil {
			a.extMgr.Stop(2 * time.Second)
		}
		if a.reloadDone != nil {
			<-a.reloadDone
		}
		if err := closeSubagentRuntimeFresh(a.runtime); err != nil {
			errs = append(errs, fmt.Errorf("close subagents: %w", err))
		}
		a.transition.Lock()
		a.mu.Lock()
		if a.sess != nil {
			if err := a.sess.AddDaemonID(a.daemonID); err != nil {
				errs = append(errs, fmt.Errorf("persist daemon id: %w", err))
			}
			if live != nil {
				var err error
				if a.baseline, err = writeNewTranscriptLocked(live, a.sess, a.baseline); err != nil {
					errs = append(errs, fmt.Errorf("flush session: %w", err))
				}
			}
			if err := a.sess.Close(); err != nil {
				errs = append(errs, fmt.Errorf("close session: %w", err))
			}
			a.sess = nil
		}
		a.mu.Unlock()
		a.transition.Unlock()
		if err := errors.Join(errs...); err != nil {
			a.bind.hooks().Notify("session", "error", "cleanup: "+err.Error())
		}
		if a.stopMCP != nil {
			a.stopMCP()
		}
		if a.authMgr != nil {
			a.authMgr.Close()
		}
	})
}

func (a *sessionAssembly) deps() session.Deps {
	a.webSearchAllowed = webSearchToolAllowedForSession(a.args)
	a.autoAllowed = autoSubagentsToolAllowed(a.args)
	a.autoStatusAllowed = autoSubagentsStatusToolAllowed(a.args)
	a.autoStopAllowed = autoSubagentsStopToolAllowed(a.args)
	a.autoResumeAllowed = autoSubagentsResumeToolAllowed(a.args)
	a.autoInterruptAllowed = autoSubagentsInterruptToolAllowed(a.args)
	a.fastMode = a.r.FastMode
	homeDir, _ := os.UserHomeDir()
	discovered, _ := subagents.Discover(a.r.CWD, homeDir)
	initialTitle := ""
	if a.sess != nil {
		// core.Session.Title applies both the header title and later rename rows
		// through the same snapshot reader used by session summaries.
		initialTitle = a.sess.Title
	}
	d := session.Deps{
		InitialTitle:                      initialTitle,
		AgentBuilder:                      sessionAgentBuilder{a},
		SessionStore:                      sessionFileStore{a},
		ResidentBuilder:                   sessionResidentBuilder{a},
		SkillStore:                        sessionSkillStore{a},
		ShellRunner:                       sessionShellRunner{a},
		ToolRefresher:                     sessionToolRefresher{a},
		Extensions:                        &sessionExtensionHost{Manager: a.extMgr, bind: a.bind},
		ConfirmGate:                       a.gate,
		SettingsStore:                     configSettingsStore{},
		Advisor:                           advisorSettingsStore{getenv: argsGetenv(a.args)},
		AuthManager:                       a.authMgr,
		Logger:                            slog.New(slog.DiscardHandler),
		Env:                               append([]string{}, a.args.Env...),
		Model:                             a.r.Model,
		Provider:                          a.r.Provider,
		Reasoning:                         a.r.Reasoning,
		CWD:                               a.r.CWD,
		SystemPrompt:                      a.r.SystemPrompt,
		WritingGuidance:                   WritingGuidance(),
		MaxSteps:                          a.r.MaxSteps,
		Version:                           a.version,
		ZutHome:                           config.ZutHome(),
		SessionsRoot:                      agentSessionsRoot(config.ZutHome(), a.args),
		NoYolo:                            a.args.NoYolo,
		SessionsDisabled:                  a.args.NoSess,
		AuthMethod:                        a.liveAuthMethod,
		AutoCompactThreshold:              a.initialCfg.AutoCompactThreshold,
		GoalMaxTokenBudget:                a.initialCfg.Goals.MaxTokenBudget,
		AutoSubagentsEnabled:              a.initialCfg.AutoSubagentsEnabled,
		WebSearchEnabled:                  a.initialCfg.WebSearchEnabled,
		LSPEnabled:                        a.initialCfg.LSPEnabled,
		SubagentLSPEnabled:                a.initialCfg.SubagentLSPEnabled,
		WebSearchToolAllowed:              &a.webSearchAllowed,
		AutoSubagentsToolAllowed:          &a.autoAllowed,
		AutoSubagentsStatusToolAllowed:    &a.autoStatusAllowed,
		AutoSubagentsStopToolAllowed:      &a.autoStopAllowed,
		AutoSubagentsResumeToolAllowed:    &a.autoResumeAllowed,
		AutoSubagentsInterruptToolAllowed: &a.autoInterruptAllowed,
		FastMode:                          &a.fastMode,
		JailByDefault:                     a.initialCfg.JailByDefault,
		AutoSubagentsSystemAddendum:       ProactiveSubagentsSystemAddendumFor(subagentActionsAllowed(a.args)),
		OnDemandSubagentsSystemAddendum:   OnDemandSubagentsSystemAddendum,
		SubagentsSystemAddendum:           subagents.SystemPromptAddendum(discovered),
	}
	if a.sandbox != nil {
		d.Sandbox = a.sandbox
	}
	// Avoid a typed-nil interface when packaged agents disable residents.
	if resident := a.runtime.ResidentManager(); resident != nil {
		d.ResidentManager = resident
	}
	return d
}

type sessionShellRunner struct{ a *sessionAssembly }

func (s sessionShellRunner) RunShell(ctx context.Context, command string, progress func(string)) (core.ToolResult, error) {
	// The controller's busy reservation already excludes ChangeCWD and
	// session loads for the whole run; the read lock makes the snapshot of
	// the workspace race-free on its own. It is released before executing so
	// a long command never holds up a transition's writer.
	s.a.transition.RLock()
	cwd, env, sandbox := s.a.args.CWD, s.a.args.Env, s.a.sandbox
	s.a.transition.RUnlock()
	if sandbox == nil {
		return core.ToolResult{}, errors.New("session sandbox unavailable")
	}
	bash := tools.BashTool{CWD: cwd, Env: env, Sandbox: sandbox}
	raw, err := json.Marshal(struct {
		Command string `json:"command"`
		Timeout int    `json:"timeout"`
	}{command, session.ShellEscapeTimeoutSeconds})
	if err != nil {
		return core.ToolResult{}, err
	}
	return bash.Execute(ctx, raw, progress)
}

// sessionAgentBuilder implements session.AgentBuilder. The first BuildAgent
// returns the agent prepared while opening the session file; later builds and
// the agent staged by LoadSession/ChangeCWD are handed over the same way.
type sessionAgentBuilder struct{ a *sessionAssembly }

func (b sessionAgentBuilder) BuildAgent() (*core.Agent, string, string, error) {
	a := b.a
	a.mu.Lock()
	staged := a.next
	a.next = nil
	providerName, model := a.provider, a.model
	// Keep the session's selection, unless there is none yet to keep. An
	// unknown provider is left to Resolve, which reports it from the settings.
	keepName, keepModel := providerName, model
	if (a.providerUnchosen && a.live == nil) || !isKnownProvider(providerName) {
		keepName, keepModel = "", ""
	}
	a.mu.Unlock()
	if staged != nil {
		return staged, providerName, model, nil
	}
	ag, r, err := a.buildFor(context.Background(), keepName, keepModel, false, false)
	if ag != nil {
		a.mu.Lock()
		a.provider, a.model = r.Provider, r.Model
		a.mu.Unlock()
	}
	return a.adoptAgent(ag, r), r.Provider, r.Model, err
}

func (b sessionAgentBuilder) BuildAgentFor(providerOverride, modelOverride string) (*core.Agent, string, string, error) {
	strict := b.a.selectionChanges(providerOverride, modelOverride)
	ag, r, err := b.a.buildFor(context.Background(), providerOverride, modelOverride, false, strict)
	return b.a.adoptAgent(ag, r), r.Provider, r.Model, err
}

func (b sessionAgentBuilder) BuildAgentForRescue(providerOverride, modelOverride string) (*core.Agent, string, string, error) {
	strict := b.a.selectionChanges(providerOverride, modelOverride)
	ag, r, err := b.a.buildFor(context.Background(), providerOverride, modelOverride, true, strict)
	return b.a.adoptAgent(ag, r), r.Provider, r.Model, err
}

// sessionFileStore implements session.SessionStore over the open core.Session.
type sessionFileStore struct{ a *sessionAssembly }

func (s sessionFileStore) PersistModel(providerName, model string) {
	a := s.a
	newPersistModelCallback(&a.mu, &a.sess, &a.provider, &a.model, func(msg string) {
		a.bind.hooks().Notify("session", "error", msg)
	})(providerName, model)
}

func (s sessionFileStore) PersistTitle(title string) error {
	s.a.mu.Lock()
	defer s.a.mu.Unlock()
	if s.a.sess == nil {
		return nil
	}
	return s.a.sess.UpdateTitle(title)
}

func (s sessionFileStore) CurrentGoal() *core.SessionGoal {
	s.a.mu.Lock()
	defer s.a.mu.Unlock()
	if s.a.sess == nil || s.a.sess.Meta.Goal == nil {
		return nil
	}
	goal := *s.a.sess.Meta.Goal
	return &goal
}

func (s sessionFileStore) CurrentGoalHistory() []core.SessionGoal {
	s.a.mu.Lock()
	defer s.a.mu.Unlock()
	if s.a.sess == nil {
		return nil
	}
	return append([]core.SessionGoal(nil), s.a.sess.Meta.GoalHistory...)
}

var errSessionPersistenceDisabled = errors.New("session persistence is disabled")

func (s sessionFileStore) write(fn func(*core.Session) error) error {
	err := errSessionPersistenceDisabled
	s.a.withSession(func(sess *core.Session) { err = fn(sess) })
	return err
}

func (s sessionFileStore) EnsureMission(objective string) error {
	return s.write(func(sess *core.Session) error { return sess.EnsureMission(objective, core.MissionSourceUser) })
}

func (s sessionFileStore) PersistGoal(goal *core.SessionGoal) error {
	return s.write(func(sess *core.Session) error { return sess.UpdateGoal(goal) })
}

func (s sessionFileStore) PersistGoalRuntime(goal *core.SessionGoal) error {
	return s.write(func(sess *core.Session) error { return sess.UpdateGoalRuntime(goal) })
}

// InitialPlanSnapshots returns the checklist snapshots rebuilt from the full,
// untrimmed transcript when the current session file was opened.
func (s sessionFileStore) InitialPlanSnapshots() map[string]core.PlanUpdate {
	s.a.mu.Lock()
	defer s.a.mu.Unlock()
	out := make(map[string]core.PlanUpdate, len(s.a.planSnaps))
	for k, v := range s.a.planSnaps {
		out[k] = v
	}
	return out
}

func (s sessionFileStore) CurrentPlan() []core.PlanStep { return s.a.liveAgent().CurrentPlan() }

func (s sessionFileStore) PersistPlan(plan *core.SessionPlan) error {
	return s.write(func(sess *core.Session) error { return sess.UpdatePlan(plan) })
}

func (s sessionFileStore) PersistedPlan() *core.SessionPlan {
	s.a.mu.Lock()
	defer s.a.mu.Unlock()
	if s.a.sess == nil || s.a.sess.Meta.Plan == nil {
		return nil
	}
	plan := *s.a.sess.Meta.Plan
	plan.Steps = append([]core.PlanStep(nil), s.a.sess.Meta.Plan.Steps...)
	return &plan
}

func (s sessionFileStore) SessionTransition(fn func()) { newSessionTransition(&s.a.transition)(fn) }

func (s sessionFileStore) FlushSession() {
	live := s.a.liveAgent()
	if live == nil {
		return
	}
	s.a.withSession(func(sess *core.Session) {
		next, err := writeNewTranscriptLocked(live, sess, s.a.baseline)
		s.a.baseline = next
		if err != nil {
			s.a.bind.hooks().Notify("session", "error", fmt.Sprintf("flush session: %v", err))
		}
	})
}

func (s sessionFileStore) CurrentSessionPath() string {
	s.a.mu.Lock()
	defer s.a.mu.Unlock()
	if s.a.sess == nil {
		return ""
	}
	return s.a.sess.Path
}

// LoadSession mirrors runInteractive's loadSessionContext. The prepared agent
// is staged for the next BuildAgent so the controller installs it.
func (s sessionFileStore) LoadSession(path string) (loadErr error) {
	a := s.a
	meta, err := core.ManagedSessionMeta(context.Background(), agentSessionsRoot(config.ZutHome(), a.args), path)
	if err != nil {
		return fmt.Errorf("validate selected session: %w", err)
	}
	if info, statErr := os.Stat(meta.CWD); statErr != nil || !info.IsDir() {
		if statErr != nil {
			return fmt.Errorf("selected session cwd: %w", statErr)
		}
		return fmt.Errorf("selected session cwd is not a directory: %s", meta.CWD)
	}
	a.transition.Lock()
	defer a.transition.Unlock()
	current := a.liveAgent()
	if current == nil {
		return errors.New("no agent running; log in first")
	}
	a.mu.Lock()
	currentProvider, currentModel, oldSess := a.provider, a.model, a.sess
	method := a.authMethod
	if oldSess != nil {
		next, flushErr := writeNewTranscriptLocked(current, oldSess, a.baseline)
		a.baseline = next
		if flushErr != nil {
			a.mu.Unlock()
			return fmt.Errorf("flush current session: %w", flushErr)
		}
	}
	a.mu.Unlock()

	workspaceChanged := filepath.Clean(meta.CWD) != filepath.Clean(a.args.CWD)
	rollback := a.stageWorkspace(meta.CWD, workspaceChanged)
	committed := false
	var candidate sessionResumeCandidate
	defer func() {
		if !committed {
			rollback()
			if candidate.rebuilt && candidate.agent != current {
				closeAgentLSP(candidate.agent)
			}
			loadErr = joinSessionCloseError(loadErr, candidate.session)
		}
	}()
	notice := ""
	build := func(p, m string) (*core.Agent, string, string, error) {
		ag, r, err := a.buildFor(context.Background(), p, m, false, false)
		method, notice = r.AuthMethod, r.modelNotice
		return ag, r.Provider, r.Model, err
	}
	if workspaceChanged {
		candidate, err = prepareSessionResumeForWorkspace(path, current, currentProvider, currentModel, build)
	} else {
		candidate, err = prepareSessionResume(path, current, currentProvider, currentModel, build)
	}
	if err != nil {
		return err
	}
	scope := residentSessionScope(context.Background(), config.ZutHome(), candidate.session)

	a.mu.Lock()
	newStates := copyExtensionStates(candidate.session.ExtensionState)
	var oldCloseErr error
	if err := moveDaemonAlias(oldSess, candidate.session, a.daemonID); err != nil {
		a.mu.Unlock()
		return fmt.Errorf("move daemon alias: %w", err)
	}
	if oldSess != nil {
		oldCloseErr = oldSess.Close()
	}
	a.sess = candidate.session
	a.bindToolResultSession(candidate.agent, candidate.session)
	seedAgentSessionState(candidate.agent, &candidate.session.Meta)
	candidate.agent.SetSessionTimeContext(candidate.session.Meta.Started, candidate.session.Meta.Timezone, candidate.session.Meta.TimezoneOffset)
	a.baseline = candidate.fullMessageCount
	if !candidate.rebuilt {
		current.SetMessages(candidate.messages)
		current.ResetRepetitionGuard()
		current.SeedCost(candidate.cumulative)
		current.SeedLastTurnUsage(candidate.lastTurn)
	}
	a.live, a.next, a.authMethod = candidate.agent, candidate.agent, method
	a.provider, a.model = candidate.provider, candidate.model
	a.planSnaps = candidate.planSnapshots
	a.runtime.setActiveSessionScope(scope)
	committed = true
	a.mu.Unlock()
	a.wireAgentPersist(candidate.agent, method)
	a.notifyModel(notice)
	if candidate.agent != current {
		closeAgentLSP(current)
	}
	if candidate.session.Meta.Parent != "" {
		a.extMgr.EmitSessionEvent("session_forked", sessionContext(candidate.session), newStates)
	}
	a.extMgr.EmitSessionEvent("session_switched", sessionContext(candidate.session), newStates)
	if oldCloseErr != nil {
		return fmt.Errorf("close current session: %w", oldCloseErr)
	}
	return nil
}

// stageWorkspace re-points cwd, sandbox, permissions and the subagent root,
// returning a rollback that restores every staged value.
func (a *sessionAssembly) stageWorkspace(cwd string, changed bool) func() {
	oldCWD, oldResolved, oldPerms := a.args.CWD, a.r.CWD, a.args.PermissionSet
	runtimeConfig := a.runtime.snapshotConfiguration()
	a.mu.Lock()
	oldProvider, oldModel := a.provider, a.model
	a.mu.Unlock()
	oldRoot, locked := "", false
	if a.sandbox != nil {
		oldRoot, locked = a.sandbox.Root, a.sandbox.Locked()
	}
	setSandbox := func(root string) {
		if a.sandbox == nil {
			return
		}
		a.sandbox.Root = root
		if locked {
			a.sandbox.Lock()
		} else {
			a.sandbox.Unlock()
		}
	}
	if changed {
		a.args.CWD, a.r.CWD = cwd, cwd
		a.runtime.SetRepoRoot(cwd)
		if a.args.PermissionSet != nil {
			expanded := a.args.PermissionSet.Expand(cwd, a.args.AgentDataDir)
			a.args.PermissionSet = &expanded
		}
		setSandbox(cwd)
	}
	return func() {
		a.args.CWD, a.r.CWD, a.args.PermissionSet = oldCWD, oldResolved, oldPerms
		a.runtime.restoreConfiguration(runtimeConfig)
		a.mu.Lock()
		a.provider, a.model = oldProvider, oldModel
		a.mu.Unlock()
		setSandbox(oldRoot)
	}
}

// moveDaemonAlias stages ownership before closing the old transcript. On
// failure both open sessions retain their original aliases.
func moveDaemonAlias(old, next *core.Session, id string) error {
	if id == "" || old == next {
		return nil
	}
	if err := next.AddDaemonID(id); err != nil {
		return err
	}
	if err := old.RemoveDaemonID(id); err != nil {
		return errors.Join(err, next.RemoveDaemonID(id))
	}
	return nil
}

// ChangeCWD mirrors runInteractive's changeCWD: a relative path resolves
// against the session cwd, never the process cwd, and a fresh session file
// opens in the new workspace. The rebuilt agent is staged for BuildAgent.
func (s sessionFileStore) ChangeCWD(path string) error {
	a := s.a
	a.transition.Lock()
	defer a.transition.Unlock()
	if path == "" {
		return errors.New("empty path")
	}
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return fmt.Errorf("cannot expand ~: %v", err)
		}
		path = filepath.Join(home, strings.TrimPrefix(path[1:], "/"))
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(a.args.CWD, path)
	}
	absPath := filepath.Clean(path)
	info, err := os.Stat(absPath)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("not a directory: %s", absPath)
	}
	current := a.liveAgent()
	if current == nil {
		return errors.New("no agent running; log in first")
	}
	rollback := a.stageWorkspace(absPath, true)
	// Keep the running model: the launch flags or config.json may name another.
	a.mu.Lock()
	providerName, model := a.provider, a.model
	a.mu.Unlock()
	newAg, r, err := a.buildFor(context.Background(), providerName, model, false, false)
	if err != nil {
		rollback()
		return fmt.Errorf("rebuild agent: %w", err)
	}
	newProvider, newModel, method := r.Provider, r.Model, r.AuthMethod
	var newSess *core.Session
	if !a.args.NoSess {
		root := agentSessionsRoot(config.ZutHome(), a.args)
		core.PruneEmptySessions(root, absPath)
		if newSess, err = core.NewSession(root, absPath, newProvider, newModel, a.version); err != nil {
			rollback()
			closeAgentLSP(newAg)
			return fmt.Errorf("open session in %s: %w", absPath, err)
		}
	}
	var oldCloseErr error
	var newStates map[string]json.RawMessage
	a.mu.Lock()
	if a.sess != nil {
		next, flushErr := writeNewTranscriptLocked(current, a.sess, a.baseline)
		a.baseline = next
		if flushErr != nil {
			a.mu.Unlock()
			err := joinSessionCloseError(fmt.Errorf("flush current session: %w", flushErr), newSess)
			rollback()
			closeAgentLSP(newAg)
			return err
		}
	}
	if err := moveDaemonAlias(a.sess, newSess, a.daemonID); err != nil {
		a.mu.Unlock()
		err = joinSessionCloseError(fmt.Errorf("move daemon alias: %w", err), newSess)
		rollback()
		closeAgentLSP(newAg)
		return err
	}
	if a.sess != nil {
		oldCloseErr = a.sess.Close()
	}
	a.sess = newSess
	if newSess != nil {
		newStates = copyExtensionStates(newSess.ExtensionState)
	}
	a.baseline = 0
	a.provider, a.model = newProvider, newModel
	a.planSnaps = nil
	a.mu.Unlock()
	a.wireAgentPersist(newAg, method)
	a.mu.Lock()
	a.next = newAg
	a.mu.Unlock()
	closeAgentLSP(current)
	a.runtime.SetActiveSession(context.Background(), newSess)
	if newSess != nil {
		a.extMgr.EmitSessionEvent("session_opened", sessionContext(newSess), newStates)
	}
	if oldCloseErr != nil {
		// The workspace switch is committed; the controller must adopt a.next.
		slog.Warn("close previous session after changing directory", "error", oldCloseErr)
	}
	return nil
}

// sessionResidentBuilder implements session.ResidentBuilder.
type sessionResidentBuilder struct{ a *sessionAssembly }

func (b sessionResidentBuilder) catalogue() core.Registry {
	if live := b.a.liveAgent(); live != nil {
		return live.ToolsSnapshot()
	}
	return b.a.r.ToolRegistry
}

func (b sessionResidentBuilder) SpawnResident(ctx context.Context, request tools.ResidentSpawnRequest) (string, error) {
	manager := b.a.runtime.ResidentManager()
	if manager == nil {
		return "", errors.New("resident runtime is unavailable")
	}
	spec, err := b.a.runtime.buildResidentChildSpec(ctx, request, b.catalogue())
	if err != nil {
		return "", err
	}
	if _, err := manager.Spawn(ctx, spec, request.Task); err != nil {
		return "", err
	}
	return spec.ID, nil
}

func (b sessionResidentBuilder) BuildResidentSpec(ctx context.Context, request tools.ResidentSpawnRequest) (subagents.ResidentChildSpec, error) {
	return b.a.runtime.buildResidentChildSpec(ctx, request, b.catalogue())
}

func (b sessionResidentBuilder) ResolveSubagent(name string) (*subagents.Profile, error) {
	return b.a.runtime.resolveSubagent(name)
}

// sessionSkillStore implements session.SkillStore.
type sessionSkillStore struct{ a *sessionAssembly }

// SkillSnapshot uses the caller's captured cwd, even if the session has moved.
func (s sessionSkillStore) SkillSnapshot(cwd string) []*skills.Skill {
	s.a.transition.RLock()
	args := s.a.args
	s.a.transition.RUnlock()
	return userSkillSnapshot(args, cwd, s.a.extMgr.Skills())
}

func (s sessionSkillStore) LoadSkillPins(cwd string) (skills.Pins, error) {
	if s.a.args.NoSkill {
		return skills.Pins{}, nil
	}
	return loadSkillPins(cwd)
}

func (s sessionSkillStore) ToggleSkillPin(cwd, name string, global bool) error {
	return toggleSkillPin(cwd, name, global)
}

// sessionToolRefresher implements session.ToolRefresher.
type sessionToolRefresher struct{ a *sessionAssembly }

func (t sessionToolRefresher) RefreshTools() error {
	// Resolve the running selection, not the launch one. a.mu is released
	// first: resolution takes the catalog lock and may run key commands.
	t.a.mu.Lock()
	providerName, model := t.a.provider, t.a.model
	t.a.mu.Unlock()
	args := syncDaemonCatalog(t.a.argsFor(providerName, model))
	policy, err := refreshAgentToolsAndPrompt(args, t.a.sandbox, t.a.extAdapter, t.a.liveAgent(), t.a.prepareRegistry)
	if err != nil {
		t.SetWebSearchAvailable(false)
		return err
	}
	t.SetWebSearchAvailable(policy == subagents.WebSearchAllow)
	return nil
}

func (t sessionToolRefresher) SetWebSearchAvailable(available bool) {
	t.a.webGuard.setAvailable(available)
	policy := subagents.WebSearchDeny
	if available {
		policy = subagents.WebSearchAllow
	}
	t.a.runtime.SetWebSearchPolicy(policy)
}

// sessionExtensionHost is the session.ExtensionHost over the session's
// extension manager; it also carries the late-binding placeholders.
type sessionExtensionHost struct {
	*extensions.Manager
	bind *sessionBindings
}

// maxBufferedSessionHookCalls bounds non-Notify hook calls made before the
// controller binds. Notify calls are never dropped; when full, the oldest
// non-Notify call is dropped and the count is reported after binding.
const maxBufferedSessionHookCalls = 64

type pendingHookCall struct {
	notify bool
	call   func(extensions.HostHooks)
}

// sessionBindings holds placeholders filled once the controller exists.
type sessionBindings struct {
	mu        sync.Mutex
	target    extensions.HostHooks
	replaying bool
	pending   []pendingHookCall
	others    int
	dropped   int
	ask       tools.QuestionAsker
	adapter   *lateHostHooks
	// refresh is the bound idle-time tool refresh; refreshPending records a
	// request made before binding.
	refresh        func()
	refreshPending bool
}

func (b *sessionBindings) setToolRefresh(fn func()) {
	b.mu.Lock()
	b.refresh = fn
	pending := b.refreshPending
	b.refreshPending = false
	b.mu.Unlock()
	if pending && fn != nil {
		fn()
	}
}

// requestToolRefresh asks the bound session to refresh its tools, or
// remembers the request until binding. It never blocks: the bound refresh
// hands off asynchronously and coalesces.
func (b *sessionBindings) requestToolRefresh() {
	b.mu.Lock()
	fn := b.refresh
	if fn == nil {
		b.refreshPending = true
	}
	b.mu.Unlock()
	if fn != nil {
		fn()
	}
}

func newSessionBindings() *sessionBindings {
	b := &sessionBindings{}
	b.adapter = &lateHostHooks{b: b}
	return b
}

func (b *sessionBindings) hooks() *lateHostHooks { return b.adapter }

func (b *sessionBindings) asker() tools.QuestionAsker {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.ask
}

func (b *sessionBindings) setAsker(asker tools.QuestionAsker) {
	b.mu.Lock()
	b.ask = asker
	b.mu.Unlock()
}

// setHooks replays buffered calls in order outside the lock. Calls arriving
// during replay keep appending to pending, so ordering is preserved and a hook
// that re-enters the adapter cannot deadlock.
func (b *sessionBindings) setHooks(target extensions.HostHooks) {
	if target == nil {
		return
	}
	b.mu.Lock()
	if b.target != nil || b.replaying {
		b.mu.Unlock()
		return
	}
	b.replaying = true
	if b.dropped > 0 {
		msg := fmt.Sprintf("dropped %d extension host calls made before the session was ready", b.dropped)
		b.pending = append(b.pending, pendingHookCall{notify: true, call: func(t extensions.HostHooks) { t.Notify("extensions", "warn", msg) }})
		b.dropped = 0
	}
	for {
		if len(b.pending) == 0 {
			b.target = target
			b.replaying = false
			b.others = 0
			b.mu.Unlock()
			return
		}
		next := b.pending[0]
		b.pending = b.pending[1:]
		if !next.notify {
			b.others--
		}
		b.mu.Unlock()
		next.call(target)
		b.mu.Lock()
	}
}

// lateHostHooks forwards extension callbacks to the bound controller hooks
// and buffers calls until binding.
type lateHostHooks struct{ b *sessionBindings }

func (h *lateHostHooks) enqueue(notify bool, call func(extensions.HostHooks)) {
	h.b.mu.Lock()
	target := h.b.target
	if target == nil {
		b := h.b
		if !notify && b.others >= maxBufferedSessionHookCalls {
			for i, p := range b.pending {
				if !p.notify {
					b.pending = append(b.pending[:i:i], b.pending[i+1:]...)
					b.others--
					b.dropped++
					break
				}
			}
		}
		b.pending = append(b.pending, pendingHookCall{notify: notify, call: call})
		if !notify {
			b.others++
		}
		b.mu.Unlock()
		return
	}
	h.b.mu.Unlock()
	call(target)
}

func (h *lateHostHooks) do(call func(extensions.HostHooks)) { h.enqueue(false, call) }

func (h *lateHostHooks) Notify(ext, level, msg string) {
	h.enqueue(true, func(t extensions.HostHooks) { t.Notify(ext, level, msg) })
}
func (h *lateHostHooks) Submit(text string) { h.do(func(t extensions.HostHooks) { t.Submit(text) }) }
func (h *lateHostHooks) SubmitSlash(text string) {
	h.do(func(t extensions.HostHooks) { t.SubmitSlash(text) })
}
func (h *lateHostHooks) Insert(text string) { h.do(func(t extensions.HostHooks) { t.Insert(text) }) }
func (h *lateHostHooks) Display(ext, text string) {
	h.do(func(t extensions.HostHooks) { t.Display(ext, text) })
}
func (h *lateHostHooks) ClearNotes(ext string) {
	h.do(func(t extensions.HostHooks) { t.ClearNotes(ext) })
}
func (h *lateHostHooks) OpenPanel(ext string, spec extproto.PanelSpec) {
	h.do(func(t extensions.HostHooks) { t.OpenPanel(ext, spec) })
}
func (h *lateHostHooks) UpdatePanel(ext, id, title string, lines []string, footer string) {
	lines = append([]string(nil), lines...)
	h.do(func(t extensions.HostHooks) { t.UpdatePanel(ext, id, title, lines, footer) })
}
func (h *lateHostHooks) ClosePanel(ext, id string) {
	h.do(func(t extensions.HostHooks) { t.ClosePanel(ext, id) })
}
func (h *lateHostHooks) SetStatus(ext, key, level, text string) {
	h.do(func(t extensions.HostHooks) { t.SetStatus(ext, key, level, text) })
}
func (h *lateHostHooks) SetWidget(ext, id, position, title string, lines []string) {
	lines = append([]string(nil), lines...)
	h.do(func(t extensions.HostHooks) { t.SetWidget(ext, id, position, title, lines) })
}
func (h *lateHostHooks) ClearWidget(ext, id string) {
	h.do(func(t extensions.HostHooks) { t.ClearWidget(ext, id) })
}

// SupportsInteractiveTools is false until bound hooks report an attached client.
func (h *lateHostHooks) SupportsInteractiveTools() bool {
	h.b.mu.Lock()
	target := h.b.target
	h.b.mu.Unlock()
	t, ok := target.(extensions.InteractiveToolHostHooks)
	return ok && t.SupportsInteractiveTools()
}

func (h *lateHostHooks) Alert(ext string, alert extproto.AlertRequest) {
	h.do(func(t extensions.HostHooks) {
		if a, ok := t.(extensions.AlertHostHooks); ok {
			a.Alert(ext, alert)
		}
	})
}

func (h *lateHostHooks) ClearExtensionChrome(ext string) {
	h.do(func(t extensions.HostHooks) {
		if c, ok := t.(extensions.ExtensionChromeHooks); ok {
			c.ClearExtensionChrome(ext)
		}
	})
}

var (
	_ session.AgentBuilder                = sessionAgentBuilder{}
	_ session.SessionStore                = sessionFileStore{}
	_ session.ResidentBuilder             = sessionResidentBuilder{}
	_ session.SkillStore                  = sessionSkillStore{}
	_ session.ToolRefresher               = sessionToolRefresher{}
	_ session.ExtensionHost               = (*sessionExtensionHost)(nil)
	_ session.ResidentHost                = (*subagents.ResidentManager)(nil)
	_ session.ConfirmGate                 = (*core.ConfirmGate)(nil)
	_ session.SettingsStore               = configSettingsStore{}
	_ session.AdvisorStore                = advisorSettingsStore{}
	_ extensions.HostHooks                = (*lateHostHooks)(nil)
	_ extensions.InteractiveToolHostHooks = (*lateHostHooks)(nil)
	_ extensions.AlertHostHooks           = (*lateHostHooks)(nil)
	_ extensions.ExtensionChromeHooks     = (*lateHostHooks)(nil)
)

// startupPreOutput drains all shell chunks while retaining at most 64 KiB.
const startupPreOutputLimit = 64 * 1024

type startupPreOutput struct {
	bytes.Buffer
	truncated bool
}

func (b *startupPreOutput) Write(p []byte) (int, error) {
	n := len(p)
	if b.truncated {
		return n, nil
	}
	if remaining := startupPreOutputLimit - b.Len(); len(p) > remaining {
		// Step back so a multi-byte rune is never split at the limit.
		cut := remaining
		for cut > 0 && cut > remaining-utf8.UTFMax && !utf8.RuneStart(p[cut]) {
			cut--
		}
		p = p[:cut]
		b.truncated = true
	}
	_, _ = b.Buffer.Write(p)
	return n, nil
}

func (b *startupPreOutput) String() string {
	text := b.Buffer.String()
	if b.truncated {
		text += "\n[zutfile entry.pre output truncated at 64 KiB]\n"
	}
	return text
}
