package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/bnema/zut/packages/agent/config"
	"github.com/bnema/zut/packages/agent/daemon"
	"github.com/bnema/zut/packages/agent/daemonclient"
	"github.com/bnema/zut/packages/agent/daemonproto"
	"github.com/bnema/zut/packages/agent/modes"
	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/provider/auth"
	"github.com/bnema/zut/packages/tui"
)

// detachDeadline bounds the best-effort detach sent when the TUI leaves.
const detachDeadline = 2 * time.Second

// daemonSessionClient adapts daemonclient.Client to modes.SessionClient.
// Detach goes through detacher, which asks the TUI which session it holds,
// so a switch that failed after Attach never releases the wrong session.
type daemonSessionClient struct {
	c *daemonclient.Client
}

var _ modes.SessionClient = (*daemonSessionClient)(nil)

func newDaemonSessionClient(c *daemonclient.Client) *daemonSessionClient {
	return &daemonSessionClient{c: c}
}

func (a *daemonSessionClient) Clear(ctx context.Context, id session.ID) (session.Info, error) {
	return a.c.Clear(ctx, id)
}

func (a *daemonSessionClient) Close(ctx context.Context, id session.ID, reason string) error {
	return a.c.Close(ctx, id, reason)
}

func (a *daemonSessionClient) TelegramBridge(ctx context.Context, sessionID string, on bool) (modes.TelegramBridgeStatus, error) {
	d, err := a.c.TelegramBridge(ctx, session.ID(sessionID), on)
	if err != nil {
		return modes.TelegramBridgeStatus{}, err
	}
	return modes.TelegramBridgeStatus{Active: d.Active, Session: d.Session, Username: d.Username, PairedUserID: d.PairedUserID}, nil
}

func (a *daemonSessionClient) List(ctx context.Context) ([]session.Info, error) {
	return a.c.List(ctx)
}

func (a *daemonSessionClient) Create(ctx context.Context, spec session.CreateSpec) (session.Info, error) {
	data, err := a.createWithOutput(ctx, spec)
	return data.Info, err
}

// createWithOutput is Create plus the zutfile entry.pre output for the
// creating client.
func (a *daemonSessionClient) createWithOutput(ctx context.Context, spec session.CreateSpec) (daemonproto.CreateData, error) {
	// Picker requests carry a path and cwd, not a shell snapshot. Capture
	// the client's environment here rather than borrowing the daemon's.
	// A non-nil environment (including an explicitly empty one) is owned
	// by the caller and must remain unchanged.
	if spec.Env == nil {
		spec.Env = os.Environ()
	}
	return a.c.CreateWithOutput(ctx, spec)
}

// Attach returns a controlling RemotePort for id. Control is taken when the
// TUI subscribes (RemotePort.Subscribe sends the controlling attach). The id
// is validated by the caller's Snapshot (Interactive.Run, Finder switch),
// which errors for an unknown session.
func (a *daemonSessionClient) Attach(_ context.Context, id session.ID) (session.Port, error) {
	return a.c.Port(id, true), nil
}

// detacher returns a Detach hook that releases the session held reports,
// i.e. the session the TUI actually committed to.
func (a *daemonSessionClient) detacher(held func() session.ID) func() {
	return func() {
		id := held()
		if id == "" {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), detachDeadline)
		defer cancel()
		_ = a.c.Detach(ctx, id)
	}
}

// runTUIClient ensures a daemon, attaches to attachID (or creates a session
// from spec when attachID is empty) and runs the interactive TUI on it.
func runTUIClient(ctx context.Context, attachID session.ID, spec *session.CreateSpec, out io.Writer, version string) int {
	streamLog, closeStreamLog := clientTimingLog()
	defer closeStreamLog()
	c, err := daemonclient.EnsureDaemon(ctx, withColdStartFeedback(os.Stderr, daemonclient.EnsureOptions{Options: daemonclient.Options{ClientKind: "tui", Logger: streamLog}}))
	if err != nil {
		fmt.Fprintln(out, err)
		return 1
	}
	return runTUIWithClientLog(ctx, c, attachID, spec, out, streamLog, version)
}

// clientLogPath returns $ZUT_HOME/logs/client.log.
func clientLogPath(home string) string { return filepath.Join(home, "logs", "client.log") }

// clientTimingLog appends TUI startup timings to $ZUT_HOME/logs/client.log
// (0600, rotated at open like daemon.log); stderr is unusable once the TUI
// owns the terminal. nil on any error.
func clientTimingLog() (*slog.Logger, func()) {
	logger, closer, err := daemon.OpenSharedLogFile(clientLogPath(config.ZutHome()))
	if err != nil {
		return nil, func() {}
	}
	return logger, func() { _ = closer.Close() }
}

// version is this binary's version, recorded in sessions the TUI writes
// (finder forks); empty falls back to the daemon's version.
func runTUIWithClientLog(ctx context.Context, c *daemonclient.Client, attachID session.ID, spec *session.CreateSpec, out io.Writer, tlog *slog.Logger, version string) int {
	defer c.Disconnect()
	start := time.Now()
	setupCrashOutput(config.ZutHome(), "client", tlog)
	logPhase := func(name string, attrs ...any) {
		if tlog != nil {
			tlog.Info("tui startup", append([]any{"phase", name, "since_daemon", time.Since(start)}, attrs...)...)
		}
	}
	client := newDaemonSessionClient(c)
	var preOutput string
	var launch *session.CreateSpec
	var resumedLive bool
	if attachID == "" {
		launch = spec
		if spec == nil {
			fmt.Fprintln(out, "zut: no session to attach or create")
			return 1
		}
		opened, err := openLaunchSession(ctx, client, *spec)
		if err != nil {
			fmt.Fprintln(out, "zut:", err)
			return 1
		}
		attachID, preOutput = opened.id, opened.preOutput
		if opened.live {
			// Local flags do not describe an existing session.
			launch, resumedLive = nil, true
			logPhase("live session found", "session", attachID)
		} else {
			logPhase("session created", "session", attachID)
		}
	}
	port, err := client.Attach(ctx, attachID)
	if err != nil {
		fmt.Fprintln(out, "zut: attach:", err)
		return 1
	}
	logPhase("attached", "session", attachID)
	cfg := tuiClientConfig(out, launch)
	// Update and changelog checks describe this binary, so they use the
	// client's own build version; `zut attach` passes none and skips them.
	if version != "" && isDevVersion(version) {
		fmt.Fprintln(out, "zut:", devVersionNotice)
	}
	cfg.UpdateInfoChan, cfg.ChangelogChan, cfg.OnChangelogDismiss = tuiStartupChecks(version)
	cfg.Version = version
	if cfg.Version == "" {
		cfg.Version = c.DaemonVersion()
	}
	var ui *modes.Interactive
	defer cfg.AuthManager.Close()
	cfg.Port, cfg.Client = port, client
	cfg.StartupOutput = preOutput
	cfg.Detach = client.detacher(func() session.ID { return ui.SessionID() })
	cfg.OnFirstFrame = func() { logPhase("first frame", "session", attachID) }
	cfg.OnReplay = func(r tui.Replay) {
		if tlog != nil {
			tlog.Info("tui transcript replay", "cause", r.Cause, "images", r.Images, "bytes", r.Bytes, "session", ui.SessionID())
		}
	}
	ui = modes.NewInteractive(cfg)
	if err := ui.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		// The live session can close between the listing and the attach.
		if resumedLive && strings.Contains(err.Error(), daemon.ErrUnknownSession.Error()) {
			fmt.Fprintf(out, "zut: session %s closed while attaching; run the command again\n", attachID)
			return 1
		}
		fmt.Fprintln(out, err)
		return 1
	}
	return 0
}

// launchSession is the daemon session a TUI launch runs on.
type launchSession struct {
	id        session.ID
	preOutput string
	// live marks a session the daemon already had open: the launch spec
	// was not applied to it.
	live bool
}

// openLaunchSession returns the open session on the transcript spec resumes,
// or creates one. It refuses when attaching would drop part of spec. A session
// opened or closed after the listing is caught by the daemon: create and
// attach then fail.
func openLaunchSession(ctx context.Context, client *daemonSessionClient, spec session.CreateSpec) (launchSession, error) {
	if spec.ResumePath != "" {
		list, err := client.List(ctx)
		if err != nil {
			return launchSession{}, fmt.Errorf("list sessions: %w", err)
		}
		want := daemon.NormalizeSessionPath(spec.ResumePath)
		for _, info := range list {
			// A relative path is relative to the daemon, not to this client.
			if !filepath.IsAbs(info.SessionPath) || daemon.NormalizeSessionPath(info.SessionPath) != want {
				continue
			}
			if !onlySelectsSession(spec, info.CWD) {
				return launchSession{}, fmt.Errorf("session is already open as %[1]s, and attaching would ignore the launch options: "+
					"run `zut attach %[1]s`, or `zut kill %[1]s` before resuming with new options", info.ID)
			}
			return launchSession{id: session.ID(info.ID), live: true}, nil
		}
	}
	created, err := client.createWithOutput(ctx, spec)
	if err != nil {
		return launchSession{}, fmt.Errorf("create session: %w", err)
	}
	return launchSession{id: session.ID(created.ID), preOutput: created.PreOutput}, nil
}

// onlySelectsSession reports whether spec asks for nothing but a session, so
// that attaching to an open one in cwd drops nothing. It allows the session
// selection flags, and --cwd naming that directory; anything else is refused.
func onlySelectsSession(spec session.CreateSpec, cwd string) bool {
	if spec.Zutfile != nil || spec.Fork != nil || spec.Jail != nil || spec.NoAdvisor || spec.Headless {
		return false
	}
	for i := 0; i < len(spec.Args); i++ {
		switch spec.Args[i] {
		case "-c", "--continue":
		case "-r", "--resume":
			// Like ParseArgs, take only a session ID as the value.
			if i+1 < len(spec.Args) && isSessionID(spec.Args[i+1]) {
				i++
			}
		case "--session":
			i++
		case "--cwd":
			i++
			if i >= len(spec.Args) || daemon.NormalizeSessionPath(spec.Args[i]) != daemon.NormalizeSessionPath(cwd) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// tuiStartupChecks starts the async update check and changelog lookup for
// this binary's version. Development builds and an unknown version (empty,
// as `zut attach` passes) get nil channels and no dismiss hook: no network,
// no config writes. On the first-ever launch the changelog marker is seeded
// silently instead of showing release notes.
func tuiStartupChecks(version string) (<-chan modes.UpdateInfo, <-chan modes.ChangelogPayload, func()) {
	if isDevVersion(version) {
		return nil, nil, nil
	}
	updates := make(chan modes.UpdateInfo, 1)
	go func() {
		defer close(updates)
		src := <-CheckForUpdateAsync(config.ZutHome(), version)
		updates <- modes.UpdateInfo{Current: src.Current, Latest: src.Latest, Available: src.Available, URL: src.URL}
	}()
	changelog := make(chan modes.ChangelogPayload, 1)
	go func() {
		defer close(changelog)
		cfg, _ := config.Load()
		if cfg.LastChangelogShown == "" {
			SeedChangelogVersion(version)
			return
		}
		if !ShouldShowChangelog(version, cfg) {
			return
		}
		info := <-FetchChangelogAsync(version)
		if info.Body == "" {
			return
		}
		changelog <- modes.ChangelogPayload{Version: info.Version, Body: info.Body, URL: info.URL}
	}()
	return updates, changelog, func() { _ = MarkChangelogShown(version) }
}

// tuiClientConfig fills the presentation fields runInteractive derives from
// config and the terminal. Session/domain state comes from the Port.
func tuiClientConfig(out io.Writer, launch *session.CreateSpec) modes.InteractiveConfig {
	cfg, _ := config.Load()
	// Normal and zutfile launches already prepared the catalog, including
	// endpoint-scoped overlays. Only direct attachments need local metadata;
	// do not discover models or make network calls on this path.
	if launch == nil {
		LoadCachedModels()
		LoadUserModels()
	}
	themeEnv := strings.ToLower(strings.TrimSpace(os.Getenv("ZUT_THEME")))
	if themeEnv != "" && themeEnv != "auto" && themeEnv != "dark" && themeEnv != "light" {
		fmt.Fprintf(out, "theme override: unsupported ZUT_THEME=%q; ignoring it\n", themeEnv)
		themeEnv = ""
	}
	pref := tui.ResolveThemePreference(cfg.Theme, themeEnv)
	theme, _, err := tui.DetectThemeWithCustom(config.ZutHome(), pref.Effective, 80*time.Millisecond)
	if err != nil {
		fmt.Fprintln(out, "theme load:", err)
		if !pref.Forced {
			pref = tui.ResolveThemePreference("", themeEnv)
		}
	}
	ui := modes.InteractiveConfig{
		Dictation:                    interactiveDictationConfig(cfg.Dictation),
		Terminal:                     tui.NewProcTerm(),
		Theme:                        theme,
		InlineImagesEnabled:          cfg.InlineImagesEnabled,
		TerminalAlertsEnabled:        cfg.TerminalAlertsEnabled,
		TerminalTitleEnabled:         cfg.TerminalTitleEnabled,
		NextPromptSuggestionsEnabled: cfg.NextPromptSuggestionsEnabled,
		AutoSubagentsEnabled:         cfg.AutoSubagentsEnabled,
		WebSearchEnabled:             cfg.WebSearchEnabled,
		LSPEnabled:                   cfg.LSPEnabled,
		SubagentLSPEnabled:           cfg.SubagentLSPEnabled,
		AutoCompactThreshold:         cfg.AutoCompactThreshold,
		JailByDefault:                cfg.JailByDefault,
		RecursiveFileSuggest:         cfg.RecursiveFileSuggest,
		RespectGitignore:             cfg.RespectGitignore,
		TUIInputStyle:                cfg.TUIInputStyle,
		Glyphs:                       cfg.Glyphs,
		ThemeName:                    cfg.Theme,
		EffectiveThemeName:           pref.Effective,
		ThemeForced:                  pref.Forced,
		TerminalProfile:              theme.Terminal,
		CompactUser:                  cfg.CompactUserInput(),
		ShowInstructionsAtStartup:    cfg.ShowInstructionsAtStartup,
		SettingsStore:                configSettingsStore{},
		ZutHome:                      config.ZutHome(),
		// Login and logout run in the client, next to the user's browser;
		// the daemon session reloads credentials afterwards.
		LoggedInProviders:          modelPickerProviders,
		AuthManager:                auth.NewManager(AuthStoreFor()),
		SetKimiCLIFallbackDisabled: SetKimiCLIFallbackDisabled,
		// /model catalog refreshes run in the client, which owns the
		// picker's in-process catalog.
		LlamaCPPConfig:              ResolveLlamaCPPConfig,
		RefreshLlamaCPPModels:       RefreshLlamaCPPModels,
		RefreshCustomProviderModels: RefreshCustomProviderModels,
		CustomDiscoveryConfigured:   CustomDiscoveryConfigured,
	}
	// Only project limits of a session this TUI created. For an attachment,
	// local flags cannot describe the session's grants; the daemon enforces
	// them and reports any refused update through the normal status path.
	if launch != nil {
		args, err := ParseArgs(launch.Args)
		if err == nil { // Creation already validated these arguments.
			applyZutfileSpec(&args, launch.Zutfile)
			// A positional prompt pre-fills the editor of the session this
			// TUI created; it is never auto-submitted.
			ui.InitialInput = args.Prompt
			// The Finder and forks use the namespace this session was created in.
			ui.SessionsRoot = agentSessionsRoot(config.ZutHome(), args)
			web := webSearchToolAllowedForSession(args)
			spawn, status := autoSubagentsToolAllowed(args), autoSubagentsStatusToolAllowed(args)
			stop, resume := autoSubagentsStopToolAllowed(args), autoSubagentsResumeToolAllowed(args)
			interrupt := autoSubagentsInterruptToolAllowed(args)
			ui.WebSearchToolAllowed = &web
			ui.WebSearchInvocationOverride = web && (args.ToolsSet || len(args.Tools) > 0)
			ui.AutoSubagentsToolAllowed, ui.AutoSubagentsStatusToolAllowed = &spawn, &status
			ui.AutoSubagentsStopToolAllowed, ui.AutoSubagentsResumeToolAllowed = &stop, &resume
			ui.AutoSubagentsInterruptToolAllowed = &interrupt
		}
	}
	return ui
}

// runAttachCommand handles `zut attach [id|title-prefix]`. It never spawns a
// daemon.
func runAttachCommand(args []string, stdout, stderr io.Writer) int {
	if len(args) > 1 {
		fmt.Fprintln(stderr, "usage: zut attach [id|title-prefix]")
		return 2
	}
	ctx := context.Background()
	streamLog, closeStreamLog := clientTimingLog()
	defer closeStreamLog()
	dctx, cancel := context.WithTimeout(ctx, daemonClientDeadline)
	c, err := dialExistingDaemonWithOptions(dctx, daemonclient.Options{ClientKind: "tui", Logger: streamLog})
	if err != nil {
		cancel()
		fmt.Fprintln(stderr, err)
		return 1
	}
	list, err := c.List(dctx)
	cancel()
	if err != nil {
		c.Disconnect()
		fmt.Fprintln(stderr, "zut attach:", err)
		return 1
	}
	var id string
	if len(args) == 1 {
		id, err = resolveAttachTarget(list, args[0])
	} else {
		cwd, _ := os.Getwd()
		id, err = latestDetachedInCWD(list, cwd)
		if err != nil {
			c.Disconnect()
			fmt.Fprintln(stderr, "zut attach:", err)
			_ = runLsCommand(nil, stdout, stderr)
			return 1
		}
	}
	if err != nil {
		c.Disconnect()
		fmt.Fprintln(stderr, "zut attach:", err)
		return 1
	}
	return runTUIWithClientLog(ctx, c, session.ID(id), nil, stderr, streamLog, "")
}

// resolveAttachTarget matches an exact ID, a unique ID prefix, then a unique
// title prefix.
func resolveAttachTarget(list []session.Info, arg string) (string, error) {
	id, idErr := resolveSessionID(list, arg)
	if idErr == nil {
		return id, nil
	}
	if errors.Is(idErr, errSessionAmbiguous) {
		return "", idErr
	}
	var matches []string
	for _, in := range list {
		if in.Title != "" && strings.HasPrefix(in.Title, arg) {
			matches = append(matches, in.ID)
		}
	}
	switch len(matches) {
	case 0:
		return "", fmt.Errorf("%w %q", errSessionNotFound, arg)
	case 1:
		return matches[0], nil
	default:
		sort.Strings(matches)
		return "", fmt.Errorf("session title prefix %q is %w: %s", arg, errSessionAmbiguous, strings.Join(matches, ", "))
	}
}

// latestDetachedInCWD picks the most recently updated detached session whose
// CWD equals cwd.
func latestDetachedInCWD(list []session.Info, cwd string) (string, error) {
	var best *session.Info
	for i := range list {
		in := &list[i]
		if in.Attach != session.AttachStateDetached || in.CWD != cwd {
			continue
		}
		if best == nil || in.UpdatedAt.After(best.UpdatedAt) {
			best = in
		}
	}
	if best == nil {
		return "", fmt.Errorf("no detached session in %s", cwd)
	}
	return best.ID, nil
}
