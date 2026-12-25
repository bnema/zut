package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/bnema/zut/packages/agent/mcp"
	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/agent/subagents"
	"github.com/bnema/zut/packages/agent/tools"
	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/tui"
	"github.com/google/uuid"
	"golang.org/x/term"
)

var daemonResumeID = regexp.MustCompile(`^[a-z2-7]{12}$`)

// isSessionID reports whether s is a value --resume takes: a transcript UUID
// or a daemon session ID.
func isSessionID(s string) bool {
	_, err := uuid.Parse(s)
	return err == nil || daemonResumeID.MatchString(s)
}

// Mode is the CLI run mode.
type Mode string

const (
	ModeInteractive Mode = "interactive"
	ModePrint       Mode = "print"
	ModeStream      Mode = "stream"
	ModeJSON        Mode = "json"
	ModeRPC         Mode = "rpc"
)

// Args holds parsed command-line options.
type Args struct {
	Mode        Mode
	Orchestrate bool
	// ResidentChild marks internal child resolution so primary-only delegation
	// policies and profile metadata are not added to worker prompts.
	ResidentChild bool
	// residentCodemode is set for children whose accepted tools include
	// codemode, so other children get neither the tool nor its guidance.
	residentCodemode bool
	// strictModel makes Resolve reject a model zut does not list for the
	// provider instead of sending the id as is.
	strictModel bool
	// inheritedModel marks a resident child running its parent's model, which
	// is accepted even when zut does not list it.
	inheritedModel bool
	// launchOwner is the canonical provider APIKey, BaseURL and InsecureTLS
	// were given for; resolve drops all three for any other. Empty: they
	// apply to whichever provider is resolved.
	launchOwner string
	// NoAdvisor keeps the advisor (client tool and native server tool) out
	// of this runtime regardless of config: /btw side chats and SDK
	// embedders must not inherit the user's advisor.
	NoAdvisor bool
	Provider  string
	Model     string
	APIKey    string

	BaseURL string // override provider base URL (for tests/self-hosted)
	// modelCatalog is a snapshot of the credential-scoped providers' models,
	// taken by ResolveSDK and syncDaemonCatalog, so that lookups do not follow
	// a global overlay another credential can replace.
	modelCatalog              []provider.Model
	modelCatalogAuthoritative bool
	SystemPrompt              string
	AppendSystemPrompt        []string
	Reasoning                 string
	Temperature               *float32

	// FastMode is an internal resident-child propagation value.
	FastMode bool
	// FastModeSet distinguishes the durable child override from host config.
	FastModeSet bool

	Continue bool
	// KeepSession leaves the daemon session of a headless run open
	// (visible in `zut ls`, reattachable) instead of closing it at exit.
	KeepSession     bool
	Resume          bool
	ResumeSessionID string
	Session         string
	NoSess          bool

	// Env is the client environment captured for this session.
	Env []string
	// ExtraSkillDirs adds session-local packaged skill directories before user locations.
	ExtraSkillDirs []string

	CWD     string
	NoTools bool
	NoLSP   bool
	// NoMCP skips MCP server startup for this run.
	NoMCP bool
	// mcpManager holds the process-wide MCP connections. Resolve adds its
	// tools; resident children inherit the pointer and share connections.
	mcpManager *mcp.Manager
	// zutfile is the `zut run` payload sent in session.CreateSpec.Zutfile.
	zutfile *session.ZutfileSpec
	// mcpStartupErrors are non-fatal MCP startup failures shown by
	// interactive mode (other modes print them to stderr).
	mcpStartupErrors []string
	Tools            []string
	// ToolsSet distinguishes an omitted --tools flag from an explicitly
	// supplied empty list. Other built-in tools intentionally retain their
	// historical empty-list behavior; web search uses this provenance as a
	// capability allowlist.
	ToolsSet bool

	// WebSearchPolicy is an internal capability override. CLI users leave it
	// at Inherit; host runtimes and SDK callers set it explicitly.
	WebSearchPolicy subagents.WebSearchPolicy
	MaxSteps        int
	// DisableRepetitionGuard permits deliberate workflows that repeat
	// identical calls or assistant messages, such as scheduled polling.
	DisableRepetitionGuard bool

	// Exts is a list of directory paths the user passed via --ext.
	// Each must contain an extension.json. Loaded for one session
	// only; never persisted. Take precedence over installed exts of
	// the same name.
	Exts []string

	// NoExt disables extension discovery + spawn entirely for this
	// run. --ext PATH still works (explicit beats implicit) so you
	// can run "with only this one extension" via --no-ext --ext PATH.
	NoExt bool

	// NoSkill disables ALL skill discovery for this run, including
	// the built-in skills compiled into the binary. The system
	// prompt loses its "Available skills" manifest and the `skill`
	// tool isn't registered. Useful for running zut without any
	// extra context biasing the model.
	NoSkill bool

	// WithSkills controls loading user-installed skills from
	// $ZUT_HOME/skills/, .zut/skills/, .claude/skills/, and
	// .agents/skills/. It defaults to true; --no-skill disables all
	// skill discovery, including built-ins.
	WithSkills bool

	// NoContextFiles disables discovery and loading of AGENTS.md files
	// from $ZUT_HOME and the cwd's ancestor directories.
	NoContextFiles bool

	// InsecureTLS skips TLS verification for custom inference endpoints.
	InsecureTLS bool

	// NoYolo turns on per-tool confirmation. Before each tool
	// invocation the TUI prompts the user with the tool name + args
	// and waits for an explicit yes/no. The user can also pick
	// "always for this tool this session" or "always for anything
	// this session" to stop being prompted again. Defaults off
	// (yolo mode): tools run without asking.
	//
	// No effect in -p / --json / rpc modes, which have no
	// interactive prompt. A warning is printed to stderr on startup
	// so scripts know the flag is ignored, but tools still run
	// freely so automated workflows keep working.
	NoYolo bool

	// Yes accepts zutfile launch consent without an interactive
	// Allow? prompt (zut run -y / --yes). Durable consent receipts
	// are still written for modes other than bash ask.
	Yes bool

	ListModels bool
	Help       bool
	Version    bool
	StatsPath  string // write print-mode generation statistics as JSON

	Prompt string // concatenated positional args

	// StartupPre is an optional zutfile entry.pre value. Interactive
	// sessions run it once in the daemon at session creation.
	StartupPre string

	// AgentName/AgentDataDir/PermissionSet are populated by `zut run`
	// for local zutfile agents. They scope sessions and enforce the
	// manifest's declared file/bash permissions.
	AgentName     string
	AgentDataDir  string
	PermissionSet *tools.PermissionSet
}

// ParseArgs parses the process arguments (excluding argv[0]).
func ParseArgs(in []string) (Args, error) {
	a := Args{Mode: ModeInteractive, MaxSteps: 0, WithSkills: true}
	positional := []string{}

	want := func(i *int, flag string) (string, error) {
		*i++
		if *i >= len(in) {
			return "", fmt.Errorf("%s requires a value", flag)
		}
		return in[*i], nil
	}

	for i := 0; i < len(in); i++ {
		arg := in[i]
		switch arg {
		case "--":
			// Everything after the terminator is prompt text, including
			// values that begin with a dash.
			positional = append(positional, in[i+1:]...)
			i = len(in)
		case "-h", "--help":
			a.Help = true
		case "-v", "--version":
			a.Version = true
		case "-p", "--print":
			a.Mode = ModePrint
		case "--stream":
			a.Mode = ModeStream
		case "--json":
			a.Mode = ModeJSON
		case "--orchestrate":
			a.Orchestrate = true
		case "--rpc":
			a.Mode = ModeRPC
		case "-c", "--continue":
			a.Continue = true
		case "-r", "--resume":
			a.Resume = true
			if i+1 < len(in) && isSessionID(in[i+1]) {
				a.ResumeSessionID = in[i+1]
				if id, err := uuid.Parse(in[i+1]); err == nil {
					a.ResumeSessionID = id.String()
				}
				i++
			}
		case "--no-session":
			a.NoSess = true
		case "--keep-session":
			a.KeepSession = true
		case "--no-tools":
			a.NoTools = true
		case "--no-repetition-guard":
			a.DisableRepetitionGuard = true
		case "--no-lsp":
			a.NoLSP = true
		case "--no-mcp":
			a.NoMCP = true
		case "--list-models":
			a.ListModels = true
		case "--experimental-oauth":
			// deprecated: subscription login is always available.
			// accepted silently for backwards compatibility.
		case "--provider":
			v, err := want(&i, arg)
			if err != nil {
				return a, err
			}
			a.Provider = v
		case "--model":
			v, err := want(&i, arg)
			if err != nil {
				return a, err
			}
			a.Model = v
		case "--api-key":
			v, err := want(&i, arg)
			if err != nil {
				return a, err
			}
			a.APIKey = v
		case "--base-url":
			v, err := want(&i, arg)
			if err != nil {
				return a, err
			}
			a.BaseURL = v
		case "--system-prompt":
			v, err := want(&i, arg)
			if err != nil {
				return a, err
			}
			a.SystemPrompt = v
		case "--append-system-prompt":
			v, err := want(&i, arg)
			if err != nil {
				return a, err
			}
			a.AppendSystemPrompt = append(a.AppendSystemPrompt, v)
		case "--ext", "-e":
			v, err := want(&i, arg)
			if err != nil {
				return a, err
			}
			// Repeatable; each value is a directory containing an
			// extension.json. Resolved to absolute later so paths like
			// "." survive a later cwd change.
			a.Exts = append(a.Exts, v)
		case "--no-ext", "--no-extensions":
			a.NoExt = true
		case "--no-skill", "--no-skills":
			a.NoSkill = true
		case "--no-context-files", "-nc":
			a.NoContextFiles = true
		case "--with-skills", "--with-skill":
			// Deprecated no-op: user skills are loaded by default.
			a.WithSkills = true
		case "--insecure":
			a.InsecureTLS = true
		case "--no-yolo":
			a.NoYolo = true
		case "-y", "--yes":
			a.Yes = true
		case "--reasoning":
			v, err := want(&i, arg)
			if err != nil {
				return a, err
			}
			switch strings.ToLower(v) {
			case "", "off", "minimum", "minimal", "low", "medium", "high", "xhigh", "maximum", "max":
				a.Reasoning = strings.ToLower(v)
			default:
				return a, fmt.Errorf("--reasoning must be off|minimum|low|medium|high|xhigh|max")
			}
		case "--temperature":
			v, err := want(&i, arg)
			if err != nil {
				return a, err
			}
			f, err := strconv.ParseFloat(v, 32)
			if err != nil || f < 0 || f > 2 {
				return a, fmt.Errorf("--temperature must be a number between 0 and 2")
			}
			t := float32(f)
			a.Temperature = &t
		case "--stats":
			v, err := want(&i, arg)
			if err != nil {
				return a, err
			}
			a.StatsPath = v
		case "--session":
			v, err := want(&i, arg)
			if err != nil {
				return a, err
			}
			a.Session = v
		case "--cwd":
			v, err := want(&i, arg)
			if err != nil {
				return a, err
			}
			a.CWD = v
		case "--tools":
			v, err := want(&i, arg)
			if err != nil {
				return a, err
			}
			a.ToolsSet = true
			for _, t := range strings.Split(v, ",") {
				t = strings.TrimSpace(t)
				if t != "" {
					a.Tools = append(a.Tools, t)
				}
			}
		case "--max-steps":
			v, err := want(&i, arg)
			if err != nil {
				return a, err
			}
			var n int
			if _, err := fmt.Sscanf(v, "%d", &n); err != nil || n <= 0 {
				return a, fmt.Errorf("--max-steps must be a positive integer")
			}
			a.MaxSteps = n
		default:
			if strings.HasPrefix(arg, "-") && arg != "-" {
				return a, fmt.Errorf("unknown flag %q", arg)
			}
			positional = append(positional, arg)
		}
	}

	if len(positional) > 0 {
		a.Prompt = strings.Join(positional, " ")
	}

	if a.StatsPath != "" && a.Mode != ModePrint {
		return a, fmt.Errorf("--stats requires -p or --print")
	}
	a.Env = os.Environ()
	if a.CWD == "" {
		a.CWD, _ = os.Getwd()
	}
	if !filepath.IsAbs(a.CWD) {
		abs, err := filepath.Abs(a.CWD)
		if err != nil {
			return a, err
		}
		a.CWD = abs
	}
	return a, nil
}

// PrintHelp writes the help text to stderr. When stderr is a TTY it
// uses the same palette as zut's TUI; when redirected it falls back to
// plain text with no ANSI escapes.
func PrintHelp(version string) {
	th := tui.Dark
	fd := int(os.Stderr.Fd())
	useColor := term.IsTerminal(fd)
	if useColor && tui.DetectTrueColor(os.Getenv("TERM"), os.Getenv("COLORTERM")) {
		th.Terminal.TrueColor = true
	}
	style := func(c tui.TerminalColor, s string) string {
		if !useColor {
			return s
		}
		return th.FGColor(c, s)
	}
	assistant := func(s string) string { return style(th.Assistant, s) }
	muted := func(s string) string { return style(th.Muted, s) }
	fg := func(s string) string { return style(th.FG, s) }
	width := 96
	if useColor {
		if w, _, err := term.GetSize(fd); err == nil && w > 20 {
			width = w
		}
	}
	ruleWidth := width
	if ruleWidth < 40 {
		ruleWidth = 40
	}
	rule := strings.Repeat("─", ruleWidth)
	if useColor {
		rule = muted(rule)
	}
	leftW := 34
	if width >= 120 {
		leftW = 40
	}
	if width >= 140 {
		leftW = 46
	}
	type row struct{ left, right string }
	section := func(title string, rows ...row) {
		fmt.Fprintln(os.Stderr)
		fmt.Fprintln(os.Stderr, assistant(title))
		fmt.Fprintln(os.Stderr, rule)
		narrow := width < 100
		for _, r := range rows {
			if narrow {
				fmt.Fprintf(os.Stderr, "  %s\n", fg(r.left))
				fmt.Fprintf(os.Stderr, "    %s\n", muted(r.right))
				fmt.Fprintln(os.Stderr)
				continue
			}
			left := r.left
			if len([]rune(left)) < leftW {
				left += strings.Repeat(" ", leftW-len([]rune(left)))
			}
			fmt.Fprintf(os.Stderr, "  %s    %s\n", fg(left), muted(r.right))
		}
	}

	fmt.Fprintln(os.Stderr)
	var headline string
	if useColor {
		headline = th.AccentBar(th.Assistant) + assistant(tui.Bold("zut. yet another coding agent harness."))
	} else {
		headline = "zut. yet another coding agent harness."
	}
	fmt.Fprintln(os.Stderr, headline)
	fmt.Fprintln(os.Stderr, muted("ask anything, or type /help inside the tui to see commands."))
	fmt.Fprintf(os.Stderr, "%s %s\n", muted("version:"), fg(version))

	section("modes",
		row{"zut", "interactive tui"},
		row{"zut \"prompt\"", "interactive, pre-filled prompt"},
		row{"zut -p \"prompt\"", "print final text, exit"},
		row{"zut -p --orchestrate \"prompt\"", "delegate independent work, print final synthesis, exit"},
		row{"zut --stream \"prompt\"", "stream assistant text live, exit"},
		row{"zut --json \"prompt\"", "newline-delimited json events, exit"},
		row{"zut rpc", "json-rpc loop on stdin/stdout (see docs/rpc.md)"},
	)
	section("extensions",
		row{"zut ext list", "list installed extensions"},
		row{"zut ext install <path|git-url>", "install from a local path or Git URL"},
		row{"zut ext install --build=go <path>", "build local Go source, then install"},
		row{"zut --ext ./path/to/ext", "load an extension for this run only"},
		row{"zut ext help", "show all extension subcommands"},
	)
	section("daemon sessions",
		row{"zut ls [--json]", "list sessions running in the daemon"},
		row{"zut tree [--json]", "show daemon sessions and their subagents as a tree"},
		row{"zut notes [--all] [--json]", "show the notes sessions left for this project"},
		row{"zut kill <id>...", "stop daemon sessions"},
		row{"zut attach [id|title-prefix]", "attach the tui to a running daemon session"},
		row{"zut daemon status|start|stop|restart|logs", "manage the local session daemon (zut daemon help)"},
	)
	section("session management",
		row{"zut sessions prune", "select and delete sessions for directories that no longer exist"},
		row{"zut sessions prune --dry-run", "list stale session groups without deleting them"},
		row{"zut sessions prune --older-than 30d", "select sessions inactive for 30 days"},
		row{"zut subagents prune [--dry-run]", "preview or delete old resident subagent journals"},
	)
	section("self-update",
		row{"zut update", "download and install the latest release"},
		row{"zut update --check", "show whether a new release is available"},
	)
	section("telegram",
		row{"zut telegram-bot setup", "configure a telegram bot (from BotFather)"},
		row{"zut telegram-bot start", "run the bot inside the zut daemon"},
		row{"zut telegram-bot stop", "stop the bot service"},
		row{"zut telegram-bot logs [-f]", "show the bot service log"},
		row{"zut telegram-bot status", "config + running state"},
		row{"zut telegram-bot reset", "forget saved token"},
		row{"zut tg ...", "short alias for telegram-bot"},
	)
	section("provider and model flags",
		row{"--provider", "provider to use (anthropic|openai|openai-codex|kimi|deepseek|google|ollama|llama.cpp)"},
		row{"--model ID", "model id (see --list-models)"},
		row{"--api-key KEY", "api key for this run (env / auth.json fallback)"},
		row{"--base-url URL", "override provider api base url"},
		row{"--insecure", "skip TLS certificate verification (for self-signed-cert endpoints)"},
		row{"--reasoning off|minimum|low|medium|high|xhigh|max", "set reasoning level on supported models"},
		row{"--temperature N", "sampling temperature, 0 to 2 (omit for provider default)"},
	)
	section("prompt and session flags",
		row{"--orchestrate", "headless delegation and final synthesis (print, stream, or json modes)"},
		row{"--stats PATH", "write print-mode generation stats as json"},
		row{"--system-prompt TEXT", "replace the default system prompt"},
		row{"--append-system-prompt TEXT", "append to the system prompt (repeatable)"},
		row{"-c, --continue", "continue the most recent session for this cwd"},
		row{"-r, --resume [ID]", "pick a session, or resume a daemon ID or transcript UUID"},
		row{"--session PATH", "resume a specific session file"},
		row{"--no-session", "do not read or write a session file"},
		row{"--keep-session", "headless modes: keep the daemon session open after the run"},
	)
	section("workspace, tools, skills",
		row{"--cwd PATH", "treat PATH as the working directory"},
		row{"--no-tools", "disable all tools"},
		row{"--no-repetition-guard", "disable repeated-content loop detection for intentional polling"},
		row{"--no-lsp", "disable the built-in LSP/linter tool"},
		row{"--no-mcp", "do not start configured MCP servers"},
		row{"--tools csv", "only enable listed tools (include lsp, mcp, and web_search explicitly; web_search enables public-web navigation; the subagent tool accepts subagent:<action>)"},
		row{"--no-yolo", "ask before running every tool call"},
		row{"-y, --yes", "accept zut run consent without prompting"},
		row{"--no-ext", "skip extension discovery for this run"},
		row{"--no-skill", "skip all skill discovery for this run"},
		row{"--no-context-files, -nc", "skip AGENTS.md discovery for this run"},
	)
	section("misc",
		row{"--max-steps N", "agent loop iteration cap (default: unlimited)"},
		row{"--list-models", "print known models and exit"},
		row{"-h, --help", "show this help"},
		row{"-v, --version", "show version info"},
	)
	fmt.Fprintln(os.Stderr)
	fmt.Fprintln(os.Stderr, assistant("see also: docs/extensions.md, docs/rpc.md, docs/skills.md"))
	fmt.Fprintln(os.Stderr)
}
