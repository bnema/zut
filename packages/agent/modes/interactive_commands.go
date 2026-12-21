package modes

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/provider/auth"
	"github.com/bnema/zut/packages/tui"
)

func buildStudyPrompt(arg, cwd string) string {
	arg = strings.TrimSpace(arg)
	if arg == "" {
		return "Read and understand everything in the current directory."
	}
	abs := arg
	if !filepath.IsAbs(abs) {
		abs = filepath.Join(cwd, abs)
	}
	display := arg
	if rel, err := filepath.Rel(cwd, abs); err == nil && !strings.HasPrefix(rel, "..") {
		display = rel
	}
	if info, err := os.Stat(abs); err == nil && !info.IsDir() {
		return "Read and understand the file " + display + "."
	}
	return "Read and understand everything in the directory " + display + "."
}
func tryPathTabCompleteEditor(ed *tui.Editor, cwd string) bool {
	if ed == nil {
		return false
	}
	val := ed.Value()
	// Find the trailing run of non-whitespace.
	start := len(val)
	for start > 0 {
		r := val[start-1]
		if r == ' ' || r == '\t' || r == '\n' {
			break
		}
		start--
	}
	token := val[start:]
	if token == "" {
		return false
	}
	if !looksLikePathToken(token) {
		return false
	}

	// Resolve the absolute parent directory + base prefix to match.
	parentAbs, basePrefix, displayParent, ok := resolvePathTabToken(token, cwd)
	if !ok {
		return true
	}
	entries, err := os.ReadDir(parentAbs)
	if err != nil {
		return true
	}
	var names []string
	var isDir []bool
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, basePrefix) {
			continue
		}
		// Hide dotfiles unless the user explicitly typed a leading dot,
		// mirroring bash's default behaviour.
		if strings.HasPrefix(name, ".") && !strings.HasPrefix(basePrefix, ".") {
			continue
		}
		names = append(names, name)
		isDir = append(isDir, e.IsDir())
	}
	if len(names) == 0 {
		return true
	}

	var completed string
	var completedIsDir bool
	if len(names) == 1 {
		completed = names[0]
		completedIsDir = isDir[0]
	} else {
		completed = longestCommonPrefix(names)
		if completed == basePrefix {
			// Already at the deepest unambiguous prefix; nothing to add.
			return true
		}
	}

	// Build the replacement token in the same display form the user
	// typed (preserve ~ vs absolute vs relative).
	newToken := displayParent + completed
	if len(names) == 1 && completedIsDir {
		newToken += "/"
	}

	ed.SetValue(val[:start] + newToken)
	return true
}
func (i *Interactive) tryPathTabComplete() bool {
	if tryPathTabCompleteEditor(i.ed, i.cfg.CWD) {
		i.invalidate()
		return true
	}
	return false
}
func looksLikePathToken(tok string) bool {
	if tok == "" {
		return false
	}
	if tok[0] == '~' || tok[0] == '/' {
		return true
	}
	if strings.HasPrefix(tok, "./") || strings.HasPrefix(tok, "../") {
		return true
	}
	return strings.Contains(tok, "/")
}
func resolvePathTabToken(tok, cwd string) (parentAbs, basePrefix, displayParent string, ok bool) {
	// Detect ~ expansion.
	expanded := tok
	homePrefix := ""
	if tok == "~" {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return "", "", "", false
		}
		// "~" alone: complete in $HOME. parent = home, base = "".
		return home, "", "~/", true
	}
	if strings.HasPrefix(tok, "~/") {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return "", "", "", false
		}
		expanded = home + tok[1:]
		homePrefix = "~"
	}

	dir, base := splitDirBase(expanded)
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(cwd, dir)
	}

	// Reconstruct the display form the user typed for the parent,
	// keeping ~ when they used it. The base is dropped — the caller
	// substitutes the completed name.
	display := tok[:len(tok)-len(base)]
	if homePrefix != "" && !strings.HasPrefix(display, "~") {
		display = homePrefix + display[len(homePrefix):]
	}
	return dir, base, display, true
}
func splitDirBase(p string) (dir, base string) {
	if p == "" {
		return ".", ""
	}
	i := strings.LastIndex(p, "/")
	if i < 0 {
		return ".", p
	}
	return p[:i+1], p[i+1:]
}
func longestCommonPrefix(ss []string) string {
	if len(ss) == 0 {
		return ""
	}
	prefix := ss[0]
	for _, s := range ss[1:] {
		n := 0
		for n < len(prefix) && n < len(s) && prefix[n] == s[n] {
			n++
		}
		prefix = prefix[:n]
		if prefix == "" {
			return ""
		}
	}
	return prefix
}

const cancellingSlashStatus = "cancelling current turn…"

type pendingSlash struct {
	gen uint64
	seq uint64
	cmd string
	run func() bool
}

// runSlash is the Run loop's entry point for all slash commands.
func (i *Interactive) runSlash(ctx context.Context, cmd string) (done bool) {
	head, args := splitSlash(cmd)
	if !strings.HasPrefix(head, "/") {
		return false
	}
	if !parsedSlashCancelsTurn(head, args) {
		return i.executeSlash(ctx, cmd, head, args)
	}

	i.mu.Lock()
	if !i.turnActiveLocked() {
		i.mu.Unlock()
		return i.executeSlash(ctx, cmd, head, args)
	}
	port, gen, cancelShell := i.port, i.sessionGen, i.cancelTurn
	// The same command typed again while parked would run twice on idle
	// (two /clear calls for one session); keep the first.
	if !slices.ContainsFunc(i.pendingSlashes, func(p pendingSlash) bool { return p.gen == gen && p.cmd == cmd }) {
		i.pendingSlashSeq++
		i.pendingSlashes = append(i.pendingSlashes, pendingSlash{gen: gen, seq: i.pendingSlashSeq, cmd: cmd, run: func() bool {
			return i.executeSlash(ctx, cmd, head, args)
		}})
	}
	upTo := i.pendingSlashSeq
	i.statusOK, i.statusErr = cancellingSlashStatus, ""
	i.mu.Unlock()

	if cancelShell != nil {
		cancelShell()
	}
	i.confirmDialog.CancelAll("turn cancelled")
	if port != nil {
		go func() {
			callCtx, cancel := context.WithTimeout(ctx, i.sessionCallTimeout())
			defer cancel()
			if err := port.Abort(callCtx); err != nil {
				// The turn keeps running: drop what waited on it rather than
				// firing it unprompted much later.
				// Commands parked later sent their own Abort and stay.
				select {
				case i.loopCalls <- func() {
					if !i.discardPendingSlashes(gen, upTo, fmt.Errorf("abort: %w", err)) {
						i.reportSessionError(gen, fmt.Errorf("abort: %w", err))
					}
				}:
				case <-ctx.Done():
				}
			}
		}()
	}
	i.invalidate()
	return false
}

// drainPendingSlashes runs only on the Run loop, after idle is applied.
func (i *Interactive) drainPendingSlashes() bool {
	for {
		i.mu.Lock()
		for len(i.pendingSlashes) > 0 && i.pendingSlashes[0].gen != i.sessionGen {
			i.pendingSlashes[0] = pendingSlash{}
			i.pendingSlashes = i.pendingSlashes[1:]
		}
		if i.turnActiveLocked() || len(i.pendingSlashes) == 0 {
			i.mu.Unlock()
			return false
		}
		next := i.pendingSlashes[0]
		i.pendingSlashes[0] = pendingSlash{}
		i.pendingSlashes = i.pendingSlashes[1:]
		if i.statusOK == cancellingSlashStatus {
			i.statusOK = ""
		}
		i.mu.Unlock()
		if next.run() {
			return true
		}
		i.invalidate()
	}
}

// turnActiveLocked reports a running turn, compaction or shell command: the
// work Abort cancels. Running residents alone keep the session busy but do not
// hold back turn-cancelling commands, since Abort does not stop them.
func (i *Interactive) turnActiveLocked() bool {
	if i.shellRunning {
		return true
	}
	return i.busy && i.portInfo.Activity.Kind != session.ActivityKindWaitingResidents
}

// discardPendingSlashes drops the commands parked for session gen up to
// sequence upTo and reports why. It returns whether any were dropped. Run
// loop only.
func (i *Interactive) discardPendingSlashes(gen, upTo uint64, reason error) bool {
	i.mu.Lock()
	if gen != i.sessionGen {
		i.mu.Unlock()
		return false
	}
	before := len(i.pendingSlashes)
	i.pendingSlashes = slices.DeleteFunc(i.pendingSlashes, func(p pendingSlash) bool { return p.seq <= upTo })
	if len(i.pendingSlashes) == before {
		i.mu.Unlock()
		return false
	}
	if len(i.pendingSlashes) == 0 {
		i.pendingSlashes = nil
	}
	if reason != nil {
		i.statusOK, i.statusErr = "", reason.Error()+"; command dropped"
	} else if i.statusOK == cancellingSlashStatus {
		i.statusOK = ""
	}
	i.mu.Unlock()
	i.invalidate()
	return true
}

func (i *Interactive) executeSlash(ctx context.Context, cmd, head, args string) (done bool) {
	if isSkillCommand(head) {
		i.expandSkillSlash(ctx, cmd)
		return false
	}

	parts := append([]string{head}, strings.Fields(args)...)
	switch strings.ToLower(head) {
	case "/goal":
		i.portGoalCommand(cmd, parts)
	case "/exit":
		if i.port != nil {
			i.portExit(ctx)
			return false
		}
		return true
	case "/detach":
		if i.port != nil {
			return i.portDetach()
		}
	case "/copy":
		i.runCopy(ctx, parts[1:])
	case "/clear":
		if i.port == nil {
			i.ReportError(errors.New("clear: no session attached"))
			return false
		}
		i.portClear(ctx)
		return false
	case "/help":
		i.mu.Lock()
		i.helpBlock = renderHelpBlock(i.cfg.Theme, i.lastCols(), i.llamaConfigured)
		i.statusErr = ""
		i.statusOK = ""
		// Pin the viewport to the newest content so the help block,
		// which we just appended to the end of the transcript, is
		// what the user actually sees.
		i.scrollOffset = 0
		i.mu.Unlock()
	case "/info":
		i.showSessionInfo()
	case "/login":
		i.mu.Lock()
		i.dialog.Open(i.cfg.ZutHome)
		i.mu.Unlock()
	case "/logout":
		if len(parts) >= 2 {
			// Explicit target: /logout anthropic | openai | all
			i.doLogout(parts[1])
			break
		}
		// No arg: open the picker over whichever providers are
		// currently logged in. If nothing's logged in, bail with a
		// status line.
		i.openLogoutDialog()
	case "/model":
		if len(parts) >= 2 {
			i.applyModelSelection("", parts[1])
		} else if i.modelRefreshNeeded() {
			i.mu.Lock()
			i.modelRefreshing = true
			i.statusOK = "Refreshing models"
			i.statusErr = ""
			i.mu.Unlock()
			go func() {
				err := i.refreshModelCatalogs(ctx)
				// select picks randomly among ready cases; this check
				// narrows the window; Run discards results received after
				// cancellation.
				if ctx.Err() != nil {
					return
				}
				select {
				case i.modelRefresh <- modelRefreshResult{err: err}:
				case <-ctx.Done():
				}
			}()
		} else {
			i.openModelPickerAfterRefresh(nil)
		}
	case "/llama":
		if i.cfg.LlamaCPPConfig == nil {
			i.mu.Lock()
			i.statusErr = "llama.cpp configuration is unavailable"
			i.statusOK = ""
			i.mu.Unlock()
			break
		}
		baseURL, apiKey, configErr := i.cfg.LlamaCPPConfig()
		if configErr == nil {
			configErr = i.llamaDialog.Open(baseURL, apiKey, i.invalidate)
		}
		if configErr != nil {
			i.mu.Lock()
			i.statusErr = configErr.Error()
			i.statusOK = ""
			i.mu.Unlock()
		}
	case "/profile":
		if len(parts) != 2 || len(parts[1]) != 1 || parts[1][0] < '1' || parts[1][0] > '9' {
			i.mu.Lock()
			i.statusErr, i.statusOK = "usage: /profile <1-9>", ""
			i.mu.Unlock()
			break
		}
		i.applyQuickModelShortcut(int(parts[1][0] - '0'))
	case "/reasoning":
		i.openReasoningDialog()
	case "/advisor":
		i.runAdvisorCommand(parts[1:])
	case "/fast":
		i.portToggleFastMode()
	case "/orchestrator":
		enabled := i.cfg.AutoSubagentsEnabled == nil || !*i.cfg.AutoSubagentsEnabled
		i.applySettingToggle("auto_subagents_enabled", enabled)
	case "/settings":
		i.openSettingsDialog()
	case "/find":
		i.openFinder(ctx)
	case "/pin":
		i.runPinCommand(ctx, args)
	case "/fork":
		i.portOpenFork()
	case "/jump":
		i.openJumpDialog(parts[1:])
	case "/btw":
		i.openBtwDialog(parts[1:])
	case "/skills":
		if len(parts) >= 3 && strings.EqualFold(parts[1], "pin") {
			global := strings.EqualFold(parts[2], "--global")
			name := strings.Join(parts[2:], " ")
			if global {
				name = strings.Join(parts[3:], " ")
			}
			if name == "" {
				i.mu.Lock()
				i.statusErr = "usage: /skills pin [--global] <name>"
				i.mu.Unlock()
				break
			}
			i.portSettingsCall("skill pin", func(ctx context.Context, port session.Port) error {
				return port.ToggleSkillPin(ctx, name, global)
			})
			break
		}
		i.openSkillsDialog()
	case "/compact":
		i.runCompact()
	case "/study":
		// Canned prompt that tells the agent to read every file
		// in some target so its later turns have the whole thing
		// in context. With no argument, the target is the current
		// directory. With an argument, the target is whatever the
		// user passed — typed by hand, drag-dropped, or selected
		// via the @ file picker (which is why we accept both files
		// and directories; the @-picker chips for both have already
		// been expanded to absolute paths by expandFileChips above).
		// Dispatched through the normal queue-or-start path so it
		// behaves identically to typing the prompt by hand.
		studyPrompt := buildStudyPrompt(strings.TrimSpace(args), i.cfg.CWD)
		i.portSubmitGenerated(ctx, studyPrompt)
	case "/cd":
		// Hidden command: switch the running session's cwd. Not in
		// slash_suggest, not in /help. Used by the workspaces
		// extension's panel-key Enter handler so picking a row
		// jumps zut into that directory without relaunching.
		//
		// Recovers the raw argument (path) from the original cmd
		// string rather than parts, so paths with spaces survive.
		// The host's ChangeCWD hook handles validation, session
		// close + reopen, agent rebuild, sandbox re-rooting, and
		// re-jail-if-jailed semantics.
		path := strings.TrimSpace(args)
		if path == "" {
			i.mu.Lock()
			i.statusErr = "/cd: missing path"
			i.mu.Unlock()
			break
		}
		if !filepath.IsAbs(path) {
			if base := i.SessionInfo().CWD; base != "" {
				path = filepath.Join(base, path)
			}
		}
		i.portSettingsCall("/cd", func(ctx context.Context, port session.Port) error {
			return port.ChangeCWD(ctx, path)
		})
	case "/jail":
		i.portSettingsCall("/jail", func(ctx context.Context, port session.Port) error {
			return port.SetJail(ctx, true)
		})
	case "/unjail":
		i.portSettingsCall("/unjail", func(ctx context.Context, port session.Port) error {
			return port.SetJail(ctx, false)
		})
	case "/reload-ext":
		i.mu.Lock()
		i.dropSkillListLocked()
		i.mu.Unlock()
		i.portSettingsCall("/reload-ext", func(ctx context.Context, port session.Port) error {
			return port.ReloadExtensions(ctx)
		})
	case "/telegram", "/tg":
		if len(parts) >= 2 {
			i.doTelegram(parts[1])
			break
		}
		i.openTelegramDialog()
	case "/session":
		if len(parts) >= 2 {
			action := parts[1]
			arg := ""
			if len(parts) >= 3 {
				arg = strings.Join(parts[2:], " ")
			}
			i.doSessionOp(action, arg)
			break
		}
		i.openSessionOpsDialog()
	case "/subagents":
		i.runSubagents(ctx, parts[1:])
	default:
		// The daemon catalog feeds completion, not dispatch.
		i.routeExtensionCommand(ctx, head, args)
	}
	return false
}

// modelRefreshNeeded reports whether /model must synchronize an optional
// transient catalog (llama.cpp router or opted-in custom discovery) first.
func (i *Interactive) modelRefreshNeeded() bool {
	if i.llamaConfigured && i.cfg.RefreshLlamaCPPModels != nil {
		return true
	}
	return i.customDiscoveryEnabled()
}

func (i *Interactive) customDiscoveryEnabled() bool {
	return i.cfg.RefreshCustomProviderModels != nil && i.cfg.CustomDiscoveryConfigured != nil && i.cfg.CustomDiscoveryConfigured()
}

// refreshModelCatalogs runs each applicable refresh under its own 3 second
// deadline, so one slow source cannot starve the other. Failures are joined;
// the picker still opens with whatever catalog is available.
func (i *Interactive) refreshModelCatalogs(ctx context.Context) error {
	var errs []error
	run := func(refresh func(context.Context) error) {
		refreshCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		if err := refresh(refreshCtx); err != nil {
			errs = append(errs, err)
		}
	}
	if i.llamaConfigured && i.cfg.RefreshLlamaCPPModels != nil {
		run(i.cfg.RefreshLlamaCPPModels)
	}
	if i.customDiscoveryEnabled() {
		run(i.cfg.RefreshCustomProviderModels)
	}
	return errors.Join(errs...)
}

func (i *Interactive) openModelPickerAfterRefresh(refreshErr error) {
	var loggedIn []string
	if i.cfg.LoggedInProviders != nil {
		loggedIn = i.cfg.LoggedInProviders()
	}
	models := reachablePickerModels(loggedIn)
	i.mu.Lock()
	// The renderer reads the dialog under i.mu.
	i.modelDialog.Open(i.cfg.Provider, i.cfg.Model, models, i.cfg.Reasoning)
	if refreshErr != nil {
		i.statusErr = "model refresh: " + refreshErr.Error()
		i.statusOK = ""
	} else if i.statusOK == "Refreshing models" {
		i.statusOK = ""
	}
	i.mu.Unlock()
}
func (i *Interactive) openLogoutDialog() {
	if i.cfg.AuthManager == nil {
		i.mu.Lock()
		i.statusErr = "no auth manager configured"
		i.mu.Unlock()
		i.invalidate()
		return
	}
	store := i.cfg.AuthManager.Store()
	if store == nil {
		i.mu.Lock()
		i.statusErr = "auth store is not available"
		i.mu.Unlock()
		i.invalidate()
		return
	}
	creds, err := store.Load()
	if err != nil {
		i.mu.Lock()
		i.statusErr = "read auth store: " + err.Error()
		i.mu.Unlock()
		i.invalidate()
		return
	}

	var items []logoutItem
	for _, p := range []string{"anthropic", "kimi", "google", "github-copilot"} {
		if creds.Has(p) {
			method := creds.Method(p)
			if method == "oauth" {
				method = "subscription"
			}
			items = append(items, logoutItem{
				label:  providerLabel(p),
				target: p,
				method: method,
			})
		}
	}
	if creds.OpenAI.APIKey != "" || creds.OpenAI.APIKeyCommand != nil {
		items = append(items, logoutItem{label: providerLabel("openai"), target: "openai", method: "api key"})
	}
	if creds.OpenAI.OAuth != nil {
		items = append(items, logoutItem{label: providerLabel("openai-codex"), target: "openai-codex", method: "subscription"})
	}
	for p, c := range creds.AdditionalAPIKeyCreds {
		if c.APIKey != "" || c.APIKeyCommand != nil || c.BaseURL != "" {
			items = append(items, logoutItem{label: providerLabel(p), target: p, method: "api key"})
		} else if c.OAuth != nil {
			items = append(items, logoutItem{label: providerLabel(p), target: p, method: "subscription"})
		}
	}
	if len(items) == 0 {
		i.mu.Lock()
		i.statusOK = "no credentials stored; already logged out"
		i.statusErr = ""
		i.mu.Unlock()
		i.invalidate()
		return
	}
	if len(items) > 1 {
		items = append(items, logoutItem{label: "all", target: "all"})
	}

	i.logoutDialog.Open(items)
	i.invalidate()
}
func (i *Interactive) doLogout(target string) {
	if i.cfg.AuthManager == nil {
		i.mu.Lock()
		i.statusErr = "no auth manager configured"
		i.mu.Unlock()
		return
	}
	store := i.cfg.AuthManager.Store()
	if store == nil {
		i.mu.Lock()
		i.statusErr = "auth store is not available"
		i.mu.Unlock()
		return
	}

	var providers []string
	switch target {
	case "", "all":
		providers = append([]string{"anthropic", "openai", "openai-codex", "kimi", "google", "github-copilot"}, auth.APIKeyProviders()...)
	case "anthropic", "openai", "openai-codex", "kimi", "google", "github-copilot":
		providers = []string{target}
	default:
		known := false
		for _, p := range auth.APIKeyProviders() {
			if target == p {
				known = true
				break
			}
		}
		if !known {
			i.mu.Lock()
			i.statusErr = "unknown provider: " + target
			i.mu.Unlock()
			return
		}
		providers = []string{target}
	}

	var errs []string
	for _, p := range providers {
		var err error
		switch p {
		case "openai":
			err = store.ClearAPIKey("openai")
		case "openai-codex":
			err = store.ClearOAuth("openai")
		default:
			err = store.Clear(p)
		}
		if err != nil {
			errs = append(errs, p+": "+err.Error())
			continue
		}
		if p == "kimi" && i.cfg.SetKimiCLIFallbackDisabled != nil {
			if err := i.cfg.SetKimiCLIFallbackDisabled(true); err != nil {
				errs = append(errs, p+": "+err.Error())
				continue
			}
		}
	}

	llamaConfigured := i.llamaConfigured
	if i.cfg.LlamaCPPConfig != nil {
		baseURL, _, err := i.cfg.LlamaCPPConfig()
		llamaConfigured = err == nil && baseURL != ""
	}

	// The daemon session owns the agent; ask it to re-read credentials.
	i.mu.Lock()
	i.llamaConfigured = llamaConfigured
	if len(errs) > 0 {
		i.statusErr = "logout errors: " + strings.Join(errs, "; ")
	} else {
		i.statusErr = ""
		i.statusOK = "logged out of " + strings.Join(providers, ", ")
	}
	i.mu.Unlock()
	i.portReloadCredentials("logout")
}
func providerSetupInfo(provider string) (string, []string, bool) {
	const docsURL = "https://raw.githubusercontent.com/bnema/zut/main/docs/providers.md"
	switch provider {
	case "amazon-bedrock":
		return "Amazon Bedrock setup", []string{
			"Amazon Bedrock uses AWS credentials instead of a generic zut API-key entry.",
			"Configure an AWS profile, IAM keys, bearer token, or role-based credentials.",
			"",
			"For Bedrock API keys, set:",
			"  AWS_BEARER_TOKEN_BEDROCK=...",
			"  AWS_REGION=us-east-1",
			"",
			"Docs:",
			"  " + docsURL,
		}, true
	case "google-vertex":
		return "Google Vertex AI setup", []string{
			"Google Vertex AI usually uses Google Cloud credentials and project settings.",
			"Set a Google API key, application-default credentials, or a service account.",
			"",
			"Common environment:",
			"  GOOGLE_CLOUD_API_KEY=...",
			"  GOOGLE_CLOUD_PROJECT=...",
			"  GOOGLE_CLOUD_LOCATION=us-central1",
			"",
			"Docs:",
			"  " + docsURL,
		}, true
	case "cloudflare-workers-ai":
		return "Cloudflare Workers AI setup", []string{
			"Cloudflare Workers AI needs both an API token and an account ID.",
			"",
			"Set:",
			"  CLOUDFLARE_API_KEY=...",
			"  CLOUDFLARE_ACCOUNT_ID=...",
			"",
			"Docs:",
			"  " + docsURL,
		}, true
	case "cloudflare-ai-gateway":
		return "Cloudflare AI Gateway setup", []string{
			"Cloudflare AI Gateway needs an API token, account ID, and gateway ID.",
			"",
			"Set:",
			"  CLOUDFLARE_API_KEY=...",
			"  CLOUDFLARE_ACCOUNT_ID=...",
			"  CLOUDFLARE_GATEWAY_ID=...",
			"",
			"Docs:",
			"  " + docsURL,
		}, true
	case "azure-openai-responses":
		return "Azure OpenAI Responses setup", []string{
			"Azure OpenAI needs an API key plus your Azure endpoint or deployment setup.",
			"",
			"Set:",
			"  AZURE_OPENAI_API_KEY=...",
			"  AZURE_OPENAI_BASE_URL=https://your-resource.openai.azure.com",
			"  AZURE_OPENAI_API_VERSION=2024-02-01",
			"",
			"Docs:",
			"  " + docsURL,
		}, true
	default:
		return "", nil, false
	}
}
func (i *Interactive) saveLlamaCPPLogin(baseURL, apiKey string) {
	if i.cfg.AuthManager == nil || i.cfg.AuthManager.Store() == nil {
		i.showLoginResult(false, "auth store is unavailable")
		return
	}
	if err := i.cfg.AuthManager.Store().SetEndpointCredential(provider.LlamaCPPProviderID, baseURL, apiKey); err != nil {
		i.showLoginResult(false, err.Error())
		return
	}
	i.mu.Lock()
	i.llamaConfigured = true
	i.statusErr = ""
	i.statusOK = "configured llama.cpp router"
	i.mu.Unlock()
	i.showLoginResult(true, "")
	i.portReloadCredentials("login")
}

// portReloadCredentials asks the attached daemon session to re-read its
// credentials. It runs off the render loop and reports failures as a status note.
func (i *Interactive) portReloadCredentials(label string) {
	i.portSettingsCall(label+": reload daemon credentials", func(ctx context.Context, port session.Port) error {
		return port.ReloadCredentials(ctx)
	})
}
func (i *Interactive) startAPIKeyFlow(provider string) {
	if title, lines, ok := providerSetupInfo(provider); ok {
		i.mu.Lock()
		i.dialog.ShowInfo(title, lines)
		i.mu.Unlock()
		return
	}
	if i.cfg.AuthManager == nil {
		i.showLoginResult(false, "login is unavailable: auth manager not configured")
		return
	}
	if provider == "kimi" && i.cfg.SetKimiCLIFallbackDisabled != nil {
		_ = i.cfg.SetKimiCLIFallbackDisabled(false)
	}
	url, err := i.cfg.AuthManager.StartAPIKey(provider)
	if err != nil {
		i.showLoginResult(false, err.Error())
		return
	}
	i.showLoginAction(false, url)
}
func (i *Interactive) startOAuthFlow(provider string) {
	if i.cfg.AuthManager == nil {
		i.showLoginResult(false, "login is unavailable: auth manager not configured")
		return
	}
	if provider == "kimi" && i.cfg.SetKimiCLIFallbackDisabled != nil {
		_ = i.cfg.SetKimiCLIFallbackDisabled(false)
	}
	// Device-code providers already support headless login and must only
	// start one polling flow.
	if provider == "kimi" || provider == "xai" || provider == "github-copilot" {
		loginURL, err := i.cfg.AuthManager.StartOAuth(provider)
		if err != nil {
			i.showLoginResult(false, err.Error())
			return
		}
		i.showLoginAction(false, loginURL)
		return
	}
	// One browser transaction: the callback server and the pasted-code path
	// share the same PKCE verifier and state inside the auth manager.
	loginURL, err := i.cfg.AuthManager.StartOAuth(provider)
	if err != nil {
		i.showLoginResult(false, err.Error())
		return
	}
	i.showLoginAction(false, loginURL)
}
func (i *Interactive) startManualOAuthFlow(provider string) {
	if i.cfg.AuthManager == nil {
		return
	}
	i.cfg.AuthManager.CancelOAuth()
	url, err := i.cfg.AuthManager.StartManualOAuth(provider)
	if err != nil {
		i.showLoginResult(false, err.Error())
		return
	}
	i.showLoginAction(true, url)
	i.invalidate()
}
func (i *Interactive) submitManualOAuthCode(code string) {
	if i.cfg.AuthManager == nil {
		return
	}
	go func() {
		err := i.cfg.AuthManager.CompleteManualOAuth(i.runCtx, code)
		if err == nil || errors.Is(err, auth.ErrOAuthCanceled) {
			// A canceled or replaced login must not overwrite the dialog of
			// whatever login is current now.
			return
		}
		i.showLoginResult(false, err.Error())
		i.invalidate()
	}()
}
func (i *Interactive) openBtwDialog(args []string) {
	i.openPortBtwDialog(args)
}

// openPortBtwDialog opens /btw on a headless fork of the attached daemon
// session. The dialog creates and releases the fork off the render loop.
func (i *Interactive) openPortBtwDialog(args []string) {
	client := i.SessionClient()
	if client == nil {
		i.ReportError(errors.New("btw: no session client"))
		return
	}
	info := i.SessionInfo()
	parent := info.SessionPath
	if parent == "" {
		parent = i.currentSessionPath()
	}
	if parent == "" {
		i.ReportError(errors.New("btw: no session file for the attached session"))
		return
	}
	i.mu.Lock()
	upTo := len(i.view.Messages)
	theme := i.cfg.Theme
	lineInput := tui.NormalizeInputStyle(i.cfg.TUIInputStyle) == tui.InputStyleLines
	i.mu.Unlock()
	cwd := info.CWD
	if cwd == "" {
		cwd = i.cfg.CWD
	}
	spec := session.CreateSpec{CWD: info.CWD, Fork: &session.ForkSpec{ParentPath: parent, UpToMessage: upTo}, Headless: true, NoAdvisor: true}
	seed := strings.TrimSpace(strings.Join(args, " "))
	i.btwDialog.OpenPort(theme, client, spec, i.sessionCallTimeout(), cwd, seed, lineInput, i.invalidate)
	i.invalidate()
}
func (i *Interactive) submitOrQueuePrompt(ctx context.Context, prompt string) {
	i.portSubmit(ctx, prompt, nil)
}
func (i *Interactive) openJumpDialog(args []string) {
	if i.view == nil || len(i.view.Messages) == 0 {
		i.mu.Lock()
		i.statusErr = "nothing to jump to \u2014 the session is empty"
		i.mu.Unlock()
		return
	}
	filter := strings.TrimSpace(strings.Join(args, " "))
	i.jumpDialog.Open(i.view.Messages, filter)
	// Shortcut: with a filter argument that matches exactly one turn,
	// jump immediately and skip the picker.
	if filter != "" {
		if tgts := i.jumpDialog.Targets(); len(tgts) == 1 {
			t := tgts[0]
			i.jumpDialog.Close()
			i.applyJumpSelection(t.MessageIdx, t.TurnNo)
		}
	}
}
func (i *Interactive) applyJumpSelection(msgIdx, turnNo int) {
	cols := i.lastCols()
	// A resumed transcript renders only its tail; widen it so the target
	// gets an anchor. Redraw keeps expanding from here as the user scrolls.
	i.mu.Lock()
	if limit := i.view.TailLimit; limit > 0 && msgIdx >= 0 && msgIdx < len(i.view.Messages)-limit {
		i.view.TailLimit = len(i.view.Messages) - msgIdx
		if i.view.TailLimit >= len(i.view.Messages) {
			i.view.TailLimit = 0
		}
		i.chatCache.full.invalidate()
	}
	i.mu.Unlock()
	chat, anchors := i.view.BuildWithAnchors(cols)
	var row int
	found := false
	for _, a := range anchors {
		if a.MessageIdx == msgIdx {
			row = a.Row
			found = true
			break
		}
	}
	if !found {
		i.mu.Lock()
		i.statusErr = "could not resolve jump target"
		i.mu.Unlock()
		return
	}

	chatLen := len(chat)
	page := i.chatPage()
	if page < 1 {
		page = 1
	}
	// scrollOffset is measured from the bottom of the chat slice, so
	// to place `row` at the top of the viewport we want:
	//     chatLen - scrollOffset - page == row
	// Solve for scrollOffset and clamp to [0, chatLen-page].
	offset := chatLen - (row + page)
	if offset < 0 {
		offset = 0
	}
	maxOffset := chatLen - page
	if maxOffset < 0 {
		maxOffset = 0
	}
	if offset > maxOffset {
		offset = maxOffset
	}

	i.mu.Lock()
	i.scrollOffset = offset
	i.parkedTurn = turnNo
	i.parkedTotal = totalTurnsLocked(i.view.Messages)
	i.statusOK = fmt.Sprintf("jumped to turn %d", turnNo)
	i.statusErr = ""
	i.mu.Unlock()
}
func totalTurnsLocked(msgs []provider.Message) int {
	n := 0
	for _, m := range msgs {
		if m.Role == provider.RoleUser {
			n++
		}
	}
	return n
}
func (i *Interactive) canResumeSessionSelection() bool {
	if i == nil {
		return false
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	return !i.busy && !i.sessionLoading
}

func (i *Interactive) applyModelSelection(prov, model string) {
	i.portSetModel(prov, model)
}
func (i *Interactive) handleAuthEvent(ev auth.Event) {
	switch ev.Kind {
	case "started":
		// The manual flow already shows its own URL in the paste-code step.
		i.showLoginAction(false, ev.URL)
	case "browser_open":
		// no-op
	case "error":
		i.showLoginResult(false, ev.Message)
	case "success":
		// The daemon session owns the agent: let it reload its credentials.
		i.mu.Lock()
		i.statusErr = ""
		i.statusOK = "logged in to " + ev.Provider + " via " + ev.Method
		i.mu.Unlock()
		i.showLoginResult(true, "")
		i.portReloadCredentials("login")
	}
}

// showLoginAction deduplicates the start-flow return and its queued auth event.
// Hold i.mu across dialog reads, transitions, and output: the renderer and
// asynchronous OAuth completion also access the dialog under this mutex.
func (i *Interactive) showLoginAction(manual bool, url string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if !i.dialog.Active() {
		return
	}
	// A queued started event must not replace the manual code-entry prompt.
	if !manual && i.dialog.step == loginStepPasteCode && i.dialog.url == url {
		return
	}
	step := loginStepWaiting
	if manual {
		step = loginStepPasteCode
	}
	fresh := i.dialog.url != url || i.dialog.step != step
	if manual {
		i.dialog.ShowPasteCode(url)
	} else {
		i.dialog.ShowWaiting(url)
	}
	if fresh && url != "" {
		i.alertNeedsInputLocked(alertLoginAction)
	}
}

// showLoginResult synchronizes completion and error updates with rendering.
func (i *Interactive) showLoginResult(success bool, message string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.dialog.ShowResult(success, message)
}

// portAttachSession switches to live session id (Finder live pick).
func (i *Interactive) portAttachSession(id session.ID) {
	if id == i.SessionID() {
		return
	}
	i.portSwitchAsync("attach", func(context.Context, SessionClient) (session.ID, error) { return id, nil })
}

// portResumeSession asks the daemon to resume the on-disk session at path.
// cwd is the workspace for a newly created session; "" keeps the current one.
func (i *Interactive) portResumeSession(path, cwd string) {
	if cwd == "" {
		cwd = i.SessionInfo().CWD
	}
	// A resumed session keeps the jail the user set on the current one.
	jail := i.SessionInfo().Jailed
	i.portSwitchAsync("resume", func(ctx context.Context, client SessionClient) (session.ID, error) {
		// Resolve against the daemon, not the possibly empty or stale picker.
		infos, err := client.List(ctx)
		if err != nil {
			return "", fmt.Errorf("list live sessions: %w", err)
		}
		if path != "" {
			normalized := normalizedSessionPath(path)
			for _, info := range infos {
				if info.SessionPath != "" && normalizedSessionPath(info.SessionPath) == normalized {
					return session.ID(info.ID), nil
				}
			}
		}
		info, err := client.Create(ctx, session.CreateSpec{CWD: cwd, ResumePath: path, Jail: jail})
		return session.ID(info.ID), err
	})
}

// normalizedSessionPath is used only off the input/render loop. Missing or
// inaccessible paths retain their cleaned absolute spelling for comparison.
func normalizedSessionPath(path string) string {
	if absolute, err := filepath.Abs(path); err == nil {
		path = absolute
	}
	path = filepath.Clean(path)
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	return path
}

// portForkSession forks the current session file keeping upTo messages.
func (i *Interactive) portForkSession(upTo int) {
	info := i.SessionInfo()
	parent := info.SessionPath
	if parent == "" {
		parent = i.currentSessionPath()
	}
	if parent == "" {
		i.ReportError(errors.New("fork: no session file for the attached session"))
		return
	}
	i.portSwitchAsync("fork", func(ctx context.Context, client SessionClient) (session.ID, error) {
		created, err := client.Create(ctx, session.CreateSpec{CWD: info.CWD, Fork: &session.ForkSpec{ParentPath: parent, UpToMessage: upTo}})
		return session.ID(created.ID), err
	})
}

// portOpenFork opens the fork-point picker over the daemon transcript.
func (i *Interactive) portOpenFork() {
	i.mu.Lock()
	// Background residents alone do not block a fork (see runSlash).
	busy := i.turnActiveLocked() || i.sessionLoading
	msgs := i.view.Messages
	if busy {
		i.statusErr, i.statusOK = "fork: wait until the current turn finishes", ""
	} else if len(msgs) == 0 {
		i.statusErr, i.statusOK = "fork: transcript is empty; nothing to fork from", ""
	} else {
		i.pendingFork = true
		i.jumpDialog.Open(msgs, "")
	}
	i.mu.Unlock()
	i.invalidate()
}

// portSwitchAsync resolves the target session with resolve, then attaches,
// snapshots and subscribes off the render loop. The loop applies the switch
// (sessionResultSwitch), which releases the old session.
func (i *Interactive) portSwitchAsync(label string, resolve func(context.Context, SessionClient) (session.ID, error)) {
	i.portSwitchWithTreeSelection(label, resolve, nil)
}

func (i *Interactive) portSwitchWithTreeSelection(label string, resolve func(context.Context, SessionClient) (session.ID, error), selection *sessionTreeSelectionResult) {
	client := i.SessionClient()
	if client == nil {
		i.ReportError(fmt.Errorf("%s: no session client", label))
		return
	}
	ctx := i.runCtx
	if ctx == nil {
		ctx = context.Background()
	}
	i.mu.Lock()
	if i.sessionLoading {
		i.mu.Unlock()
		i.ReportError(errors.New("already switching sessions"))
		return
	}
	i.sessionLoading = true
	i.ordinaryPortSwitch = selection == nil
	gen := i.sessionGen
	currentID := i.sessionID
	i.statusOK, i.statusErr = label+": switching session…", ""
	i.mu.Unlock()
	i.invalidate()
	timeout := i.sessionCallTimeout()
	go func() {
		res := sessionResult{kind: sessionResultSwitch, gen: gen, treeSelection: selection}
		callCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		fail := func(err error) {
			res.err = fmt.Errorf("%s: %w", label, err)
			i.deliverSessionResult(ctx, res)
		}
		id, err := resolve(callCtx, client)
		if err != nil {
			fail(err)
			return
		}
		if id == currentID {
			res.kind, res.id = sessionResultKeepCurrent, id
			i.deliverSessionResult(ctx, res)
			return
		}
		// The target is now known to differ from the current session. Clear
		// the suggestion on the Run loop before starting the attach RPC.
		started := make(chan bool, 1)
		select {
		case i.loopCalls <- func() {
			i.mu.Lock()
			current := gen == i.sessionGen && callCtx.Err() == nil
			if current {
				i.dismissNextPromptLocked()
			}
			i.mu.Unlock()
			if current {
				i.invalidate()
			}
			started <- current
		}:
		case <-callCtx.Done():
			fail(callCtx.Err())
			return
		}
		select {
		case current := <-started:
			if !current {
				fail(context.Canceled)
				return
			}
		case <-callCtx.Done():
			fail(callCtx.Err())
			return
		}
		port, err := client.Attach(callCtx, id)
		if err != nil {
			fail(fmt.Errorf("attach %s: %w", id, err))
			return
		}
		snap, err := port.Snapshot(callCtx)
		if err != nil {
			fail(fmt.Errorf("session snapshot: %w", err))
			return
		}
		subCtx, subCancel := context.WithCancel(ctx)
		events, err := port.Subscribe(subCtx, snap.Seq)
		if err != nil {
			subCancel()
			fail(fmt.Errorf("session subscribe: %w", err))
			return
		}
		res.id, res.port, res.snap, res.events, res.cancel = id, port, snap, events, subCancel
		i.deliverSessionResult(ctx, res)
	}()
}
