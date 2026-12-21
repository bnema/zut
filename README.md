# zut

> [!NOTE]
> **Fork notice:** `zut` is an independent fork of [zot](https://github.com/patriceckhart/zot), adapted for my workflow and available to others.

## What is it?

A lightweight coding agent harness written (vibe-slopped) in Go.

- One static binary.
- Providers: Anthropic, OpenAI/Codex/Responses, Kimi, DeepSeek, Google Gemini/Vertex, GitHub Copilot, Bedrock, Azure OpenAI, OpenRouter, Groq, Cerebras, xAI, Together, Hugging Face, Mistral, Moonshot, Z.AI, Xiaomi, MiniMax, Fireworks, Vercel AI Gateway, OpenCode, Cloudflare AI, and Ollama/local models.
- eighteen core built-in tools (read, write, edit, bash, python, worktree, grep, glob, ast, lsp, web_search, web_open, web_find, web_click, update_goal, plan, rules, ask_user_question), plus opt-in experimental `codemode`, `schedule` and `sessions` in interactive daemon sessions, `subagent` for delegation, and `skill` when skills are enabled. [Public-web egress and availability](docs/web-search.md).
- five run modes (interactive TUI, print, stream, JSON, RPC).
- Built-in Telegram bot.
- Native MCP client: stdio and streamable HTTP, shared by primary agent, orchestrator, and subagents. No built-in OAuth; use a stdio bridge such as mcp-remote. [MCP](docs/mcp.md).
- Any-language subprocess + JSON-RPC extensions. None installed by default; opt in with `zut ext install` or `zut --ext`. Interactive tools allow user input without a reply deadline and cooperative cancellation; headless hosts reject them. [Extensions](docs/extensions.md).
- User/extension JSON [themes](docs/themes.md).
- Global/project `AGENTS.md` [standing instructions](#persistent-instructions-agentsmd).
- Reusable `SKILL.md` [instructions](docs/skills.md).
- Named [subagent profiles](docs/subagents.md) in `~/.agents/agents/*.md`.
- [Portable agents](docs/zutfiles.md): local directories, `.zut` files, or temporary public GitHub downloads.

## Install

### One-liner (macOS, Linux)

```bash
curl -fsSL https://git.bnema.dev/zut/raw/main/install.sh | bash
```

Detects OS/architecture, downloads the latest git.bnema.dev release, verifies SHA-256 against `checksums.txt`, and extracts to the first writable directory: `/usr/local/bin`, `~/.local/bin`, or `~/bin`. Pin a version or prefix:

```bash
curl -fsSL https://git.bnema.dev/zut/raw/main/install.sh | bash -s -- v0.1.0 ~/bin
```

### One-liner (Windows, PowerShell)

```powershell
iwr -useb https://git.bnema.dev/zut/raw/main/install.ps1 | iex
```

Installs `zut.exe` in `$HOME\bin`, adding it to the user PATH if needed. Open a new terminal.

### go install

```bash
go install github.com/bnema/zut/cmd/zut@latest
```

Reports the tagged module version; supports `zut update`. Update checks/changelogs try ermite (`git.bnema.dev`), then GitHub on API failure. Archives/checksums come from the answering source, pinned to the release tag.

Initial downloads require HTTPS on `git.bnema.dev` or `github.com`. Redirects also allow `objects.githubusercontent.com` and `release-assets.githubusercontent.com`, without forwarding the GitHub token. Release JSON and checksums are each limited to 1 MiB.

### From source

```bash
git clone https://github.com/bnema/zut
cd zut
make help         # list the important developer commands
make build        # produces ./bin/zut (0.0.0-dev by default)
make install      # install the current checkout with go install
make go-install   # install the latest published module version
```

`make go-install GO_INSTALL_VERSION=v0.1.0` pins a published version; `make install` installs the checkout as a development build.

### Prebuilt binaries

[Releases](https://git.bnema.dev/zut/releases) include Linux, macOS, and Windows archives for amd64/arm64 (except windows/arm64), plus `checksums.txt`. Download, verify, `chmod +x`, and place on `$PATH`.

## Authenticate

Run `zut`, then `/login` for browser login. The TUI opens without credentials.

### Credential lookup order

1. `--api-key`
2. Provider env var: `ANTHROPIC_API_KEY`, `OPENAI_API_KEY`, `KIMI_API_KEY`, `MOONSHOT_API_KEY`, `DEEPSEEK_API_KEY`, `GEMINI_API_KEY`, `GOOGLE_API_KEY`, `GROQ_API_KEY`, `OPENROUTER_API_KEY`, `MISTRAL_API_KEY`, `XAI_API_KEY`, `CEREBRAS_API_KEY`, `TOGETHER_API_KEY`, `HF_TOKEN`, `ZAI_API_KEY`, `XIAOMI_API_KEY`, `MINIMAX_API_KEY`, `FIREWORKS_API_KEY`, `AI_GATEWAY_API_KEY`, `COPILOT_GITHUB_TOKEN`, `GITHUB_COPILOT_TOKEN`, or other backend-specific variables.
3. `$ZUT_HOME/auth.json` (API key/OAuth token; mode 0600).

`$ZUT_HOME` defaults to `$XDG_STATE_HOME/zut` on all platforms when `XDG_STATE_HOME` is set. Otherwise:
- macOS: `~/Library/Application Support/zut`
- Linux: `~/.local/state/zut`
- Windows: `%LOCALAPPDATA%\zut`

### API keys from commands

Keep keys in a password manager with a provider's `api_key_command`:

```json
{
  "anthropic": {
    "api_key_command": {
      "program": "op",
      "args": ["read", "op://Work/Anthropic/credential"],
      "timeout_ms": 120000
    }
  }
}
```

For `models.json` providers, put this credential object under `additional_api_key_creds`, keyed by provider ID.

- `program` runs directly, without a shell; separate arguments in `args`. Optional `timeout_ms` defaults to 120 seconds.
- Runs only when selecting that provider, not for login-status checks or background model-catalog refreshes.
- Successful output stays in memory for the process, never on disk. Print one non-empty stdout line; trailing CR/LF is stripped. Output limit: 64 KiB. Errors omit command output.
- Saving a key with `/login` replaces the command; `/logout` removes it.

**Treat `auth.json` as executable configuration:** anyone able to modify it can run programs as your user. zut neither interprets `!` prefixes nor runs command strings through a shell.

### `/login` flow

Run `zut`, type `/login`, and choose:

- **API key:** browser form on `127.0.0.1:<free-port>`. Choose from the full API-key provider list and paste a key. Lightweight model-list endpoints are probed before saving to `auth.json`; backends needing extra project/account env vars are saved directly.
- **Subscription:** Claude Pro/Max, ChatGPT Plus/Pro, Kimi Code, SuperGrok/X Premium, or GitHub Copilot. DeepSeek and Google Gemini require API-key login.
  - Anthropic/OpenAI callbacks require fixed ports: `localhost:53692` / `localhost:1455`, respectively, as required by their auth servers.
  - Anthropic: Claude Code OAuth, with browser callback or copy-code choices; messages use `api.anthropic.com`, bearer token, and Claude Code identity headers.
  - Anthropic/OpenAI Codex browser login accepts a pasted callback URL or code from the same transaction; supplied state must match. `esc` cancels. Codex has no standalone manual-code login.
  - OpenAI: Codex CLI OAuth; messages use `chatgpt.com/backend-api/codex/responses` with `chatgpt-account-id` from the returned id_token.
  - Kimi: Kimi Code device-code OAuth; opens verification URL and polls for browser approval. Messages use `api.kimi.com/coding/v1` with Kimi Code identity headers.
  - xAI: device-code OAuth; opens prefilled authorization URL, polls for approval, then uses the token with the xAI API.
  - GitHub Copilot: GitHub device-code login; stores the GitHub access token and exchanges it for short-lived inference tokens on demand. Claude uses Messages; Responses-tagged models use Responses; others use Chat Completions. Account-specific discovery filters the picker and adds models missing from the static catalog, without enabling policies. [GitHub Copilot](docs/providers.md#github-copilot).

> Subscription login reuses published OAuth client IDs from Claude Code CLI, Codex CLI, Kimi Code CLI, xAI's device flow, and GitHub Copilot's device-code flow. Third-party use may violate their terms or be revoked anytime. Use at your own risk; API keys are the safe default.

### Status around the input

Session information is split around the input. Rows keep their right side flush with the terminal edge and wrap item by item on narrow terminals. A 92-column frame while the agent works:

```text
  ⠋ Waiting for claude-opus-5-5 to respond · 2m31s       ctx 9%/500k · weekly 90% · plan 2/3
  ✖ model refresh: connection refused

▌ your message

  [1] anthropic/claude-opus-5-5:medium · fast mode         ↑36 ↓5.1k R557k C94% W35k · $1.08
  /work/projects                                                                      jailed
```

- **Above the input:** current activity and elapsed time, then live meters. `ctx`: context used/model capacity, with `(auto)` during automatic compaction. `weekly`: remaining seven-day subscription allowance, read from the rate-limit data that Anthropic (Claude OAuth) and ChatGPT Codex send with model responses; requests rejected before the response stream opens, and compaction, do not update it, and `weekly ?` means the reported window has reset. `goal` shows the autonomous goal state (`active`, `paused`, …) and `plan` the in-progress step (current/total) when a plan exists.
- **Notices:** confirmations (`✓`) fade and clear after a few seconds; progress messages and prompts waiting for an answer stay until replaced. Errors (`✖`) stay red for 8 seconds once visible (the clock starts only once they are painted uncovered), then turn muted and clear on your next key. A notice shows at most four rows; a longer error also appears in full in the chat, where it stays until `/clear` or a session switch.
- **Below the input:** `[n]` active model profile, `provider/model:reasoning`, `fast mode`; then `↑` / `↓` session input/output tokens, `R` cache-read tokens, `C` measured cache-hit rate, `W` cache-write tokens, and cost. The last row shows the working directory and the `yolo mode disabled` and `jailed` tags. On a terminal too short for every row, rows below the input are dropped first so the input stays visible.
- Values have stronger contrast than labels in dark/light terminals. Subscription dollars estimate API-equivalent cost, **not an additional charge**. Detailed session/subagent views retain precision and billing labels.

### Token refresh

OAuth access tokens expire (Anthropic ~8h, OpenAI ~30d). Kimi, xAI, GitHub Copilot, and Mistral also refresh/exchange automatically.

- Each credential lookup checks stored `expiry` with a 60s safety margin. When due, calls the provider's `oauth/token` with `refresh_token`, saves new `access_token`, `refresh_token`, and `expiry` to `auth.json`, and supplies the fresh token.
- Telegram also refreshes each turn for long-running bots.
- Refresh failures (revoked `refresh_token`, account logged out everywhere) appear as a TUI error notice or bot DM. Run `/login` for fresh tokens.

All data lives under `$ZUT_HOME`:

```
$ZUT_HOME/
├── config.json         # last-used provider/model/theme and persistent settings
├── auth.json           # api keys and oauth tokens (mode 0600)
├── sessions/           # jsonl transcripts, one dir per cwd
├── search/             # Finder search index; safe to delete
├── models-cache.json   # live model discovery cache (24h ttl)
├── AGENTS.md           # optional: global instructions appended to the prompt
├── SYSTEM.md           # optional: replaces the built-in identity; addenda remain
├── skills/             # optional: user SKILL.md files
├── themes/             # optional: user theme JSON files
├── extensions/         # installed extensions, one dir per extension
└── logs/               # app log files
```

`$ZUT_HOME/SYSTEM.md` replaces built-in identity/docs guidance every run; delete it to restore defaults. Shared harness guidance and append addenda (`AGENTS.md`, skills) remain. `--system-prompt` overrides it per invocation, except a selected `systemPromptMode: replace` subagent profile sets the child's identity even with a parent override. Append-mode profiles retain shared guidance/global addenda.

Shared guidance applies across identities, providers, and models:
- Complete authorized, non-destructive work, not just plans; respect explanation/review requests and required approvals.
- User instructions outrank skills. Skills cannot grant permissions or override system/developer constraints.
- Write concise paragraphs, useful lists, and direct language, without canned transitions.
- Run scope-appropriate checks; report checks run and anything unverified.

These are prompt instructions, not behavioral guarantees or changes to tool permissions, confirmations, jail behavior, or sandboxing.

### HTTP proxy

Set `http_proxy` in `$ZUT_HOME/config.json` for zut-managed HTTP/HTTPS:

```json
{
  "http_proxy": "http://127.0.0.1:7890"
}
```

Applied at startup; restart after edits. Existing `HTTP_PROXY`, `HTTPS_PROXY`, `http_proxy`, and `https_proxy` env vars win for their protocol. `NO_PROXY`/`no_proxy` control bypasses. Prefer protected env vars for proxy credentials: `config.json` is not a credential store.

## Persistent instructions (AGENTS.md)

`AGENTS.md` adds standing guidance **on top of** the default system prompt, unlike `SYSTEM.md`'s identity replacement. For example, use it to discourage local models from editing immediately.

Startup discovery/appending order:
1. `$ZUT_HOME/AGENTS.md`: global, every project.
2. Every `AGENTS.md` from filesystem root to cwd, including `~/AGENTS.md` when inside your home. Deeper files may override earlier ones.

Enable **show loaded resources at startup** in `/settings` to list the active Zutfile agent, loaded context paths, extensions, and user-installed skills above the interactive transcript. Default: off. Agent section: only `zut run`. Built-in skills are omitted; lists are neither sent to the model nor stored in transcripts.

Example global rules in `$ZUT_HOME/AGENTS.md`:

```markdown
Treat questions and discussions as requests for explanation. Do not edit files or run tools unless explicitly asked to make a change. Ask before modifying code.
```

| Mechanism | Scope | Effect |
|---|---|---|
| `$ZUT_HOME/AGENTS.md` | global, every run | appended to default prompt |
| `./AGENTS.md` (and parent dirs) | project | appended to default prompt |
| `$ZUT_HOME/SYSTEM.md` | global, every run | replaces identity/docs guidance; append addenda remain |
| `--append-system-prompt <text>` | single run, repeatable | appends |
| `--system-prompt <text>` | single run | replaces identity/docs guidance; append addenda remain |

> zut does not read `CLAUDE.md`; only Claude-compatible skills under `.claude/skills/`. Move Claude Code instructions into global/project `AGENTS.md`.

## Changelog on update

On first launch after an upgrade, the TUI shows dismissible release notes; any key closes them. `config.json` records `last_changelog_shown` to avoid repeats. Fresh installs show none.

Development builds (`0.0.0-dev`) skip update/changelog requests and print `dev version detected; skipping update check`. Release fetches are best-effort: network failure or missing release page silently skips and retries next launch.
## Usage

```bash
zut                              # interactive tui
zut "fix the failing test"       # tui, pre-filled prompt
zut -p "list all go files"       # print final text, exit
cat README.md | zut "summarize this text" # pipe input and infer print mode
zut -p --stats stats.json "task" # print final text and write generation stats
zut --json "refactor main.go"    # newline-delimited json events, exit
zut -p --orchestrate --provider openai --model gpt-5 "implement and synthesize"
zut --continue                   # resume the most recent session for this cwd
zut --resume                     # pick a session to resume
zut --resume <ID>                # load a saved session by daemon ID or transcript UUID
zut --list-models                # show supported models
zut --help
```

Print stats contain `provider`, `model`, `prompt_tokens`, `reasoning_tokens`, `generated_output_tokens`, and `elapsed_ms`, covering all prompt-triggered turns and tool loops. Prompt tokens include cache reads/writes. If separate reasoning counts are unavailable, `reasoning_tokens` is `null` and `generated_output_tokens` is total provider output, possibly including reasoning. Elapsed time excludes startup and credential resolution. Stats are written only on success.

## Flags

| Flag | Description |
|---|---|
| `--provider <id>` | Provider, e.g. `anthropic`, `openai`, `openai-codex`, `kimi`, `google`, `github-copilot`, `groq`, `openrouter`, `amazon-bedrock`, `ollama`; see Providers. |
| `--model <id>` | Model; see `--list-models`. |
| `--api-key <key>` | Override API key. |
| `--base-url <url>` | Override provider URL for tests/self-hosting. |
| `--insecure` | Skip TLS verification only for explicit `--base-url` or user-model `baseUrl` in `models.json` (self-signed local/internal servers). Built-in providers, auth, and model discovery retain TLS verification. |
| `--system-prompt <text>` | Replace default prompt, overriding `$ZUT_HOME/SYSTEM.md`. |
| `--append-system-prompt <text>` | Append system text; repeatable. |
| `--reasoning off\|minimum\|low\|medium\|high\|xhigh\|max` | Supported models only; default `off`. `max` is opt-in, above `xhigh`. |
| `--stats <path>` | Write JSON generation stats with `-p`/`--print`; incompatible with `--orchestrate`. |
| `--orchestrate` | Explicit bounded delegation and final synthesis in print, stream, or JSON mode. |
| `-c`, `--continue` | Resume latest session for this cwd. |
| `-r`, `--resume [ID]` | Pick a session, or load by daemon ID/transcript UUID. |
| `--session <path>` | Resume a session file. |
| `--no-session` | No session-file reads/writes. |
| `--cwd <path>` | Set working directory. |
| `--no-tools` | Disable all tools. |
| `--no-repetition-guard` | Disable repeated-content loop detection for intentional polling. |
| `--no-lsp` | Disable built-in LSP/linter tool. |
| `--tools <csv>` | Enable only listed tools; name `lsp` explicitly. Include `web_search` to retain/enable all four public-web tools (`web_search`, `web_open`, `web_find`, `web_click`), overriding the persisted web-search setting. |
| `--max-steps <n>` | Agent-loop limit; default unlimited. |
| `-e`, `--ext <path>` | Load extension; repeatable, overrides installed namesakes. |
| `--no-ext` | Skip discovery; explicit `--ext` still works (`--no-ext --ext ./x` loads only `x`). |
| `--no-skill` | Disable all skills, including built-ins, the `skill` tool, and system-prompt skill manifest. |
| `--no-context-files`, `-nc` | Skip global/project `AGENTS.md` discovery and loading. |
| `--no-yolo` | Confirm each tool call in interactive TUI: name/one-line args preview, or edit diff in tool panel. Choices: yes, yes-always-this-tool-this-session, yes-always-this-session, no. `/` opens a slash command; closing its input/child dialog returns to confirmation. Print/JSON/RPC ignore this flag with a stderr warning; tools run freely. |

## Tools

- `read`: read text or inline images (PNG, JPEG, GIF, WebP).
- `write`: create/overwrite files, creating parent directories.
- `edit`: apply exact-match replacements to an existing file.
- `grep`: bounded file/directory regex search within the active read scope, using ripgrep or portable grep, never a shell. Fallback regex, ignore, and hidden-file behavior may differ.
- `glob`: match `**/*.go`, `*.json`, `src/**/*.ts`, etc.; supports `*`, `?`, `**`, character classes, matching relative paths with `/`, basenames otherwise. Honors nested `.gitignore`, skips hidden entries unless requested, never follows nested directory symlinks; depth 24, at most 500 sorted matches.
- `ast`: structural search/rewrite with [ast-grep](https://ast-grep.github.io/); prefer for code syntax, `grep`/`edit` for text (`grep` suggests `ast` for call/definition-like regexes when available). Optional `language` defaults to extension inference; directly runs separately installed `ast-grep` or verified ast-grep `sg`, without a shell, returning compact `path:line` matches or a clear missing-tool error. Rewrites: plan in memory, confirm diff, check filesystem scope/current contents, write via temporary file and rename preserving permissions, then bounded diagnostics.
- `bash`: run in session cwd with merged stdout/stderr; a positive integer `timeout` (seconds) is required and enforced. Unix tries `/bin/bash -c`, then PATH `bash -c`, then POSIX `/bin/sh -c`; Windows uses `cmd /C`; macOS's default Bash 3.2 lacks newer features.
- `python`: run nonblank `code` in a fresh, stateless Python 3 subprocess in session cwd (`-u -B -`, code on stdin, merged stdout/stderr), requiring positive integer `timeout` seconds shared by discovery/execution; no installs, script file, bytecode cache, persistent state, or interactive input (EOF). Discovery: `python_interpreter` in `$ZUT_HOME/config.json` (one executable path, relative to cwd), active `VIRTUAL_ENV`, `./.venv`, then PATH `python3`/`python`; Windows rejects Store aliases, `py` launchers, and install-manager entrypoints, requiring a positively identified installed interpreter. Output: 50 KiB/2,000 lines with truncation marks; truncated byte-capped buffer persists to a temp file shown as `full output`/`full_output_path`, like `bash`; imports fail normally, args/output enter session history, deliberate file writes persist (use `write`/`edit` for reusable scripts, not opaque Python edits); unavailable to packaged agents or while jailed.
- `codemode` (experimental, opt-in): compose guarded tool calls in Python; see [Experimental: codemode](#experimental-codemode).
- `worktree`: `create` checks out a new branch from HEAD or `base` (branch/tag/commit) under `$ZUT_HOME/worktrees/<repo-id>`, overridden per repository by absolute Git setting `zut.worktrees.path`; `list` inventories registered worktrees and accepts `into` for eligibility checks. `cleanup` requires exact paths, normal preview confirmation, and immediate revalidation; refuses primary, dirty, detached, or unmerged checkouts (merge target: current branch or `into`), never removing unmerged work; `delete_branch` deletes removed worktrees' local branches only at the inspected commit, never the target or branches checked out elsewhere, and reports deletion failures without restoring removed worktrees. Workflow: create `feat/x` from main, sub-worktrees with `base: "feat/x"` (e.g. `feat/x-api`), commit/merge into `feat/x`, then clean with `into: "feat/x"`, `delete_branch: true`.
- `lsp`: configured servers/linters provide diagnostics, definitions, references, hover, symbols, renames, code actions, capabilities, and raw requests over stdio JSON-RPC; project `lsp.json` adds/overrides servers and CLI linters. Diagnostics are bounded, sorted, deduplicated by path/severity/code/start, and repeated issues grouped; successful native edits, writes, renames, and applied code actions attach bounded diagnostics when available. See [docs/lsp.md](docs/lsp.md).
- `web_search`: DuckDuckGo HTML search returns bounded titles, URLs, snippets, opaque references; `web_open` opens a full public URL/reference, `web_find` finds literal text in an opened page, `web_click` follows a displayed link. All four default on in normal CLI sessions, unavailable in bot, default SDK, and packaged agents; see [docs/web-search.md](docs/web-search.md).
- `update_goal`: start a mission if none exists, set its next bounded goal, pause for a decision, resume, mark a goal `done`/`blocked`, or atomically supersede an invalid goal with a necessary in-mission replacement. Users can pause/resume with `/goal`; only users clear goals.
- `ask_user_question`: up to 10 chained questions, optional single/multi-select and custom answers; interactive terminal only, not background agents. Arrows/j/k move, digits pick, Space toggles multiple choices, Enter confirms, Shift+Tab goes back, Esc declines/exits custom-text editing.
- `plan`: session checklist states `pending`, `in_progress`, `completed`; actions `set` (replace all; at least one step), `add`, `update` (edits several steps at once via `updates: [{index, status?, step?}]`, all or nothing), `remove`, `clear` (remove all), `show`; concurrent `in_progress` steps allowed. The interface shows the full checklist for `set`/`remove`/`clear`, and for an `add`/`update` that touches only some steps it shows just those steps plus a `done/total` counter (number and counter are dropped on very narrow terminals). Unlimited steps, first 12 shown after compaction; persisted in every mode via tool-result commits, inherited by forks/imports, cleared by `/clear`. Updates display inline and emit JSON/RPC `plan_update` events.
- `rules`: registry of durable user instructions ("always sign commits") that survives compaction verbatim. Actions `add` (one line, at most 300 characters; duplicates are ignored), `remove` (1-based `index`), `list`; at most 40 rules. The model adds a rule when you state a standing preference, prohibition, or workflow, and removes it when you revoke it. Persisted in the session file, kept on resume, model swap, fork, and import, cleared by `/clear`. Not available to subagents or codemode.
- `schedule`: add/list/cancel recurring five-field cron prompts, capturing current machine timezone. Due tasks wait for active turns, run attached or detached, record output in the transcript; `$ZUT_HOME/daemon/schedules.json` survives daemon restart, but session closure (including idle GC) cancels tasks. Unavailable in print/stream/JSON/RPC.
- `sessions`: inspect/message other open daemon sessions: `list` shows ID, attach/run state, model, directory, title; `tree` groups by repository with resident subagents, plan step, goal. `list`/`tree` always allowed; `send` targets ID, unique prefix, or exact title (even detached), delivering a tagged message as a turn, but requires an attached sender and refuses message-triggered turns to prevent loops.

Tool results retain resource provenance in durable history. Before provider requests, an equivalent newer read replaces an older one; multi-file searches are replaced only after all discovered files are consumed/mutated. This provider-only stale-context projection leaves history intact. Changed older results restart prompt caching there; compact deterministic markers limit cost.

With `/jail`, filesystem tools, `grep`, `glob`, `ast`, and LSP workspace edits reject paths outside session cwd. `worktree` also confines repository root, Git metadata, and resolved destination. `python` and `codemode` are rejected at admission: the jail cannot confine arbitrary Python (use `/unjail`); when admitted, each has unrestricted host filesystem/network/process access like `bash`. Jail does not sandbox web-search egress.

### Experimental: codemode

`codemode` runs Python that calls zut tools and combines their results in one
invocation. When registered, it adds conditional system-prompt guidance on editing then testing, batching, discovery, and compact results.
Enable it in `$ZUT_HOME/config.json`:

```json
{"experimental": {"codemode": true}}
```

Or use `/settings` → `codemode (experimental)`. The setting applies to new
sessions. An existing Python 3.8+ interpreter is required; discovery and the
`python_interpreter` setting are the same as for `python`. Each invocation
takes a short `title` shown to the user, nonblank `code`, and a positive integer
`timeout` in seconds, including discovery and execution. Prints go to merged stdout/stderr, with the same
50 KiB/2,000-line output caps as `python`.

In the interactive TUI, the header shows the title (or, without one, the first
non-import code line and line count). While the program runs, its steps appear
with their duration: files read, files edited with `+added -removed`, commands.
A finished program folds to a one-line summary; failed steps stay open with the
end of their output, and a failed program says how many files stay changed.
`ctrl+o` shows the recorded steps with their diffs, the Python code that ran, and
the output sent to the agent. At most 100 steps are kept, with 8 KiB of diff per
step and 64 KiB in total; the display says when steps are missing. A successful
program with no recorded step or warning shows its plain output. A warning appears when the code seems to
write files or start processes without zut; this is a text match and can miss
cases.

Steps are never sent to the model, but they are saved in the session file and
included in session exports. They can hold paths, commands, diffs, and the output
of failed calls, so review an export before sharing it.

Every result also lists for the model the files changed through zut (the first
50), even when the program crashed or timed out. Line counts and LSP diagnostics
appear when the tool that made the change reports them.

The Python API is available as `zut` (also via `import zut`):

- `zut.edit({path: [(old, new), (old, new, "all")]})` edits several files. All
  edits are checked before the first write, so missing or ambiguous text changes
  nothing. Each file is then a normal guarded `edit` call: a refusal or write
  failure part-way stops there and names the files already changed. `"all"`
  replaces every occurrence.
- `zut.sh(command, timeout=120, tail=None)` runs `bash` and returns `.code`,
  `.output`, `.truncated`, and `.timed_out`. It is false on failure instead of
  raising; printing it shows the last `tail` lines and the exit code. Long output
  keeps its beginning and its last 16 KiB.
- `zut.cd(path)` sets the directory for later zut file, search, and `bash` calls
  and for Python file access. It lasts until the program ends.
- `with zut.trial():` restores files changed by `edit`, `write`, and `ast` calls
  when the block ends, including after a crash or timeout. A file that could not
  be restored makes the whole result an error. Calls whose changes cannot be
  undone (LSP edits and raw requests, dangling symlinks, special files, more than 64 MiB of
  originals) are refused inside the block. A trial does not undo shell commands or
  direct Python writes, covers calls from every thread, and overwrites anything
  else written to the same files meanwhile.
- `zut.call(name, /, check=True, **args)` returns a `ToolResult` with `.text`,
  `.data`, `.is_error`, and `.id`. `name` is positional-only; `check` is reserved,
  not forwarded as a tool argument.
- `zut.tools.<name>(**args)` is shorthand; use `zut.call` for names containing
  dots or dashes.
- `zut.search(query, limit=10)` lists matching tool names and summaries;
  `zut.describe(name)` returns the description and schema.
- `zut.result(value)` sets the JSON result printed after Python output.
- Saved snippets live under `$ZUT_HOME/codemode/snippets` (0700 directories,
  0600 `.py` files with a metadata comment header). `zut.save_snippet(name,
  code=None, description=..., scope="project")` saves code, defaulting to the
  current program; the description is required. Project snippets are shared by all
  worktrees of a repository; `scope="global"` shares one everywhere. A project
  snippet hides a global one with the same name;
  names use 1–64 letters, digits, `_`, `.`, or `-`, and code is capped at 256 KiB
  (descriptions: 1 KiB). `zut.snippets()` lists names, descriptions and timestamps;
  `zut.snippet(name)` reads code; `zut.delete_snippet(name)` removes it.
  `zut.run_snippet(name, **inputs)` executes in fresh globals containing `zut`,
  an `inputs` dict, and each input as a variable (except the reserved `zut`,
  `inputs`, `result`, and `__name__`), returning the snippet's `result` variable (or `None`).
  Nested calls retain the same limits and guards. Storage operations require
  unrestricted, unjailed admission and reject symlink escapes. Search includes
  saved snippets (`kind: "snippet"`) and tools (`kind: "tool"`), retaining its
  list interface and `.total`/`.truncated` pagination metadata. Search and
  snippet lists expose `.warnings` for skipped unreadable or invalid entries;
  directory/admission failures still raise errors.
- `zut.ToolDenied` reports a refused nested call. `zut.ToolError` carries
  `.result` when `.is_error` is true, unless `check=False`.
  `zut.CodemodeError` carries `.kind` for bridge errors.

```python
r = zut.tools.glob(pattern="*.go")
print(r.text)
zut.result({"go_files": len(r.data)})
```

Each nested call passes through normal guards and confirmations. Nested calls
cannot invoke `codemode`, `ask_user_question`, `plan`, `rules`, `update_goal`,
`schedule`, or `advisor`; `subagent` allows only `status`, and `sessions` only
`list` and `tree`. Limits: 200 nested calls per run, 1 MiB of text per
nested call (then a truncation marker), a 256 KiB JSON result, and an 8 MiB
serialized request.

With codemode enabled and admissible, MCP tools are hidden from the model's
active tool definitions and reached through `zut.search`, `zut.describe`, and
`zut.call`. Set `"codemode_defer_mcp": false` inside `"experimental"` to opt out.
Jailing makes MCP tools directly visible again; unjailing restores deferral.
A tool result that explicitly activates a deferred tool can also expose it.
The codemode tool description includes sorted MCP server/tool counts, refreshed
for each request as background servers connect (long lists are summarized).

Codemode has the same unrestricted host filesystem, network, and process access
as `python`; it is not a sandbox. It is unavailable while jailed, with restricted
permissions, in packaged agents, or in a strict orchestrator. Sub-agents receive
it when the parent session has it and their own tools include `bash`, `edit`, and
`write`, unless the parent is jailed. As with their other tools, sub-agents run
without per-call confirmation. Their MCP tools stay directly callable.

### Advisor

The advisor is a stronger reviewer model that sees the executor's conversation.
The executor owns the task and decides when to call the no-argument `advisor()`
tool and what to do with its advice.

- **Executor consultations**: call before substantive work (after orientation
  if needed), when stuck or considering a new approach, and before declaring
  done. You can also ask the executor to consult the advisor.
- **Background reviews** (client mode only): after each tool batch the advisor
  reviews what is new. If it has something to say, its note reaches the
  executor before the next model call. One review runs at a time, the advisor
  skips two steps after a note, and it sends at most three background notes
  per request.

Background notes appear in the transcript as `◆ advisor` blocks; notes left
over when a request ends are dropped. If another session changes the advisor
settings, the watcher pauses until this session reloads its tools.

**Privacy:** the advisor receives the whole transcript, including the system
prompt, tool definitions, and tool results, through the advisor model's
provider. Advisor reviews never ask for confirmation; enabling the advisor is
the consent.

The advisor is disabled by default. Configure it in `$ZUT_HOME/config.json`:

```json
{"advisor": {"enabled": true, "model": "anthropic/claude-opus-5-5:high", "mode": "auto", "max_tokens": 2048}}
```

- `model` is `provider/model[:reasoning]`. Reasoning defaults to `high` and is
  clamped to the model; `:off` disables it.
- `mode` is `auto` (default) or `client`.
- `max_tokens` optionally caps each advisor answer.

Slash command:

- `/advisor` shows the current state.
- `/advisor provider/model[:reasoning]` sets the model and enables the advisor.
- `/advisor on` / `/advisor off` toggles it; `on` fails when no model is set.

`--no-tools`, or a `--tools` list without `advisor`, disables the advisor,
including background reviews and executor consultations.

Modes:

- **Client**: zut runs the advisor as separate requests, so any provider pair
  works (for example `openai-codex/gpt-6.1-sol` with a ChatGPT subscription,
  or `openai/gpt-6.1-sol` with an OpenAI API key, as the advisor for any
  executor). The advisor keeps its own conversation: it receives the executor
  context once, then only the new transcript at each review, so it remembers
  what it saw and said. A compaction, fork, or resume starts it fresh, and so
  does a conversation that outgrows half of the advisor model's context
  window: the fresh one keeps the most recent transcript that fits, plus the
  advice already given so the advisor does not repeat itself. It sees the
  conversation transcript but not zut's per-request dynamic context (such as
  turn and plan context).
- **Native**: `auto` picks it when the executor uses first-party Anthropic and
  the executor/advisor pair appears in Anthropic's advisor compatibility
  table; otherwise `auto` uses client mode. Anthropic's server-side advisor
  tool runs inside the executor's request, and only when the executor calls
  it. Native mode therefore has no background reviews. The `:reasoning`
  suffix is ignored. The newest Opus advisors return encrypted advice that zut
  cannot display. Works with subscription OAuth and API keys. Encrypted advice
  is tied to the Anthropic account that produced it, so Anthropic may reject a
  session resumed under another account.

When an Anthropic session switches from native to client mode, earlier
plaintext advice stays visible to the model as text notes and encrypted advice
is dropped from what the model sees.

Advisor tokens are charged at the advisor model's rates and included in session
cost, but not in the context gauge. The advisor is unavailable to subagents,
`/btw` side chats, `codemode`, named agents and zutfile runs, and SDK runtimes.

## Modes

- **Interactive** (default): streaming chat TUI, spinner, cost meter, slash commands. `/settings`, `/subagents`, pickers, and confirmations use focused floating panes over the dimmed live view; below 80 columns, full-width bottom drawers.
- **Print**: `zut -p "prompt"` runs to completion; stdout contains only final assistant text.
- **Stream**: `zut --stream "prompt"` skips TUI, streams assistant text to stdout, tool activity to stderr.
- **Piped input**: stdin implies print unless a mode is explicit. Print/stream/JSON prepend stdin to the positional prompt with a newline: `cat README.md | zut "summarize this text"`.
- **JSON**: `zut --json "prompt"` writes one agent event per stdout line; schema: [docs/rpc.md](docs/rpc.md).
- **RPC**: long-lived `zut rpc` child bridges a daemon session; stdin commands, stdout events/responses, all NDJSON. Any-language embedding; schema: [docs/rpc.md](docs/rpc.md), clients: `examples/rpc/{python,node,shell,go}`.

### Headless orchestration

`--orchestrate` enables bounded resident delegation only in print/stream/JSON, never implicitly. The strict manager-only parent splits non-overlapping child scopes, coordinates workers, and yields rather than implementing/repeating delegated work. Requires `subagent` spawn: default tools or `--tools subagent:spawn`, unavailable with `--no-tools` or packaged-agent `PermissionSet`. Interactive/RPC and `--stats` are incompatible.

Children inherit CLI provider/model/reasoning unless profile/spawn overrides, not the strict manager role. Parent receives profile metadata via `[subagents_list]` before selection; only the selected body and child-specific configuration load afterward. See [docs/subagents.md](docs/subagents.md).

Headless completion waits for every accepted child; `required:true` adds a durable obligation surviving terminal failure/interruption. Print emits final synthesis only; stream emits all parent turns to stdout, tool diagnostics to stderr; JSON preserves all parent events, including completion `user_message` updates. Child output is evidence for the next parent turn, not a host log.

Resident management enforces global fair concurrency (default six turns), optional queue timeout, required-result gating, and cancellation. Limit: 32 completion follow-up waves per headless invocation. Cancellation shuts down parent and all resident children normally; children cannot spawn descendants. Profile manifest/lifecycle: [docs/subagents.md](docs/subagents.md).

If an initial print/stream/JSON request exceeds context, zut compacts existing history and retries the already-appended prompt once. Print emits recovered final text only; stream keeps text on stdout/diagnostics on stderr; JSON suppresses the recoverable first terminal error to preserve successful JSONL. Compaction failure or a second context error is terminal, not general autonomous follow-up. Resident child turns get the same recovery; RPC/SDK/bot/Telegram do not.

A normal turn with no final answer (empty or commentary-only) gets one bounded continuation in the same turn. Interactive shows `Continuing: no final answer received.`; print emits only the recovered answer; stream sends text to stdout, notice to stderr; JSON/RPC emit `turn_recovery` with `reason` (`missing_answer`/`commentary_only`) and `attempt` 1. Still no answer: visible incomplete-turn error, not silent success. Recovery neither guarantees completion nor overrides permissions, confirmations, or denials.

## zutfile agents

Zutfiles share instructions, skills, requirements, and enforced tool permissions. Run a directory, packed `.zut`, short name, or public GitHub source:

```bash
zut run ./my-agent
zut run ./my-agent.zut
zut run frkr/zot-archify
zut run acme/agents/code-reviewer --cwd /path/to/project
```

Single-part names resolve only to local directories/`.zut` archives. Anyone can publish `owner/repository` or a collection's `owner/repository/agent`; no built-in owner, official collection, configured registry, or allowlist. GitHub archives download to temporary storage, are validated/run, then removed on exit; agent data, consent receipts, and sessions persist in `$ZUT_HOME`. Authoring, permissions, packaging, limits: [docs/zutfiles.md](docs/zutfiles.md).

## Embedding

- **Go in-process**: import `github.com/bnema/zut/packages/agent/sdk`; one `Runtime` per project, `Prompt(ctx, text, images)` returns an `Event` channel. Credential-/endpoint-scoped model cache loads before runtime resolution, including dynamic OpenCode Go metadata. `sdk.Config.MaxSteps` zero means unlimited; set `50` to retain the former default. Example: `examples/sdk/`.
- **Any language, out-of-process**: spawn `zut rpc`, exchange NDJSON on stdin/stdout. Schema: [docs/rpc.md](docs/rpc.md); clients: `examples/rpc/`.

Both use the same event schema; transcripts from either can replay through the other.
## Slash commands

TUI and messaging commands ignore name case, not argument case. Type `/` in the TUI for autocomplete.

| Command | Description |
|---|---|
| `/help` | Show keys and commands. |
| `/info` | Show session ID, full transcript path, cwd, provider, and model. |
| `/login` | Open API-key or subscription login. |
| `/logout [provider]` | Clear one provider's credentials, or all if omitted. |
| `/model` | Pick a model, or set it with `/model <id>`. |
| `/profile <1-9>` | Activate a [model profile](#model-profiles). |
| `/reasoning` | Set reasoning for subsequent calls. |
| `/fast` | Toggle fast mode. |
| `/advisor` | Show or set the [advisor](#advisor) model, or turn it `on`/`off`. |
| `/orchestrator` | Toggle proactive delegation. |
| `/goal <objective>` | Start an autonomous interactive mission. |
| `/llama` | Manage the configured llama.cpp router and GGUF models. |
| `/find` | Search sessions and messages across all projects (also `ctrl+f`). |
| `/pin [reason]` | Pin the current session to the top of `/find`, or unpin it. |
| `/fork` | Branch after a past user turn without starting a provider call. |
| `/session` | Inspect, export, import, fork, or browse the current session. |
| `/jump` | Scroll to a turn, optionally filtered with `/jump <text>`. |
| `/btw` | Open a full-context side chat outside the main thread. |
| `/subagents` | Manage resident background agents. |
| `/skills` | Browse discovered SKILL.md files. |
| `/compact` | Summarize the transcript to free context. |
| `/study` | Read the current directory or a supplied path. |
| `/jail` | Confine tools to the cwd. |
| `/unjail` | Remove the session's confinement. |
| `/reload-ext` | Re-read extension manifests, respawn subprocesses, and rebuild the tool registry. |
| `/telegram` | Manage the Telegram bridge (alias `/tg`). |
| `/settings` | Change persistent settings. |
| `/copy [all]` | Copy the last blockquote or fenced code block of the last reply, without `>` markers or fences (the whole reply if it has neither). `/copy all` copies the whole raw Markdown. Uses OSC 52 when supported, otherwise the system clipboard. |
| `/clear` | Clear the transcript. |
| `/detach` | Leave the TUI with the daemon session running for `zut attach <id>`. |
| `/exit` | Close the daemon session and exit zut. |

- `/logout openai-codex` clears ChatGPT/Codex subscription auth but preserves a public OpenAI API key. `/logout kimi` also disables fallback to the official Kimi Code CLI token until you log in to Kimi through zut again.
- `/llama` appears after llama.cpp login is configured. Connect to the router, load/unload/remove cached models, or search/download Hugging Face GGUFs with live progress.
- `/study` runs "Read and understand everything in the current directory." before targeted questions. Supply a typed, drag-dropped, or `@`-selected path to narrow it: `/study [dir:packages/]`, `/study cmd/zut/main.go`.
- `/telegram [connect|disconnect]` opens a picker without an argument. When connected, paired-user DMs become prompts in the running session; assistant replies are mirrored to Telegram.

Extension commands appear below a divider in autocomplete, sorted by name.

### `/goal`

The first interactive request creates a durable user-owned mission. `/goal <objective>` starts/replaces its goal and works immediately. While active, each idle period starts one leased hidden follow-up; queued user input goes first.

The main agent can use `update_goal` to:
- Start a mission when none is active.
- Pause for a decision, resume once settled, settle the goal, or set a bounded next goal.
- Atomically mark an invalid objective `superseded` and replace it within the same mission, never to broaden scope or avoid hard work.

`mission_id` defaults to the current mission and must match if supplied. Subagents cannot start/update missions. Goal state and `/goal history` persist with the session.

Token use is recorded but unlimited unless `config.json` sets a budget:

```json
{
  "goals": {
    "max_token_budget": 1000000
  }
}
```

`max_token_budget` limits new goals; reaching it sets `budget_limited`.

- Output-limit truncation compacts durable state, then resumes in a fresh leased turn; it is not no progress or a blocker.
- A turn without concrete tool action gets one corrective continuation, then becomes `stalled`.
- `esc` cancels only the turn, not the goal. The next message runs first; incidental input is followed by one automatic return to the goal.
- Terminal provider errors block the goal rather than retry forever.
- `/goal` inspects; `/goal history` shows history; only `/goal pause` pauses execution; `/goal resume` continues; `/goal clear` removes it.

Complete-transcript branches inherit goals; earlier forks clear them because the objective may not yet exist. Manual `/compact` retains the active goal without follow-up; use `/goal resume`.

### Shell escape (`!command`)

Prefix a command with `!` to run it without the model. The remainder goes to the `bash` tool's shell in the session cwd, honoring `/jail`:
- Unix: `/bin/bash -c`, then `bash -c` from `PATH`, then POSIX `/bin/sh -c`.
- Windows: `cmd /C`.

Escapes always time out at 600 seconds (10 minutes). Command, merged output, and exit status enter the transcript as user context, without starting a model turn. `esc` cancels; escapes cannot start during an agent turn or another escape.

### `/find`

`/find` or `ctrl+f` opens the Finder, a search over every saved session of the active normal or Zutfile-agent namespace.

Tabs (`tab` switches):
- **Sessions**: sessions that contain every search word, plus sessions whose project, title or pin reason fuzzy-matches the query. An empty query lists [pinned sessions](#pinned-sessions) first, then recent sessions. In daemon mode, running sessions are marked `●`.
- **Messages**: messages that contain every search word, grouped by session.

The preview beside the list shows each match with its role and time. For a session without matches, it shows the session's directory, start and last activity, message counts, model and cost, its first request, and its last reply.

Searching:
- Typing searches immediately. Words match by prefix: `refacto` finds `refactoring`.
- Words shorter than 2 characters are ignored.
- Only user and assistant text is searched; tool calls and results are not.
- All projects by default; `@here` limits results to the current directory.

Keys:
- `↑`/`↓`: pick a session; `ctrl+n`/`ctrl+p`: next/previous match in it.
- `enter`: open the session (resume, switch, fork, or attach, as below). The chat shows it from its end; picking the session that is already open closes the Finder.
- `alt+enter`: preview the session without opening it.
- `ctrl+r`: rename; `ctrl+d` then `y`: delete.
- `alt+p` (`Option+P` with Option-as-Meta on macOS): pin (type an optional reason, then `enter`), or unpin a pinned session.
- `esc`: close.

The active session cannot be deleted. Sessions running elsewhere in the daemon cannot be renamed or deleted from the Finder; in daemon mode, rename and delete wait until the running-session list is known. Sessions open in zut processes running without the daemon are not detected.

Opening a session from another directory asks first:
- `[y]`: switch to that directory and resume.
- `[n]`: fork into the current directory as a new session; the original stays untouched. This is the only option when the original directory no longer exists.
- `esc`: cancel.

Sessions running in the daemon can only be attached. Sessions from the current directory open directly. Opening, switching, and forking are refused while work is active; attaching a running daemon session follows the daemon's own rule.

The preview (`alt+enter`) is a read-only view of the picked session file over the Finder. It does not switch sessions. It opens on the selected match with the search words highlighted and the matched message tinted, or on the last message when nothing matches. For a compacted session, it also shows the archived user and assistant text (from before each compaction) dimmed above the live transcript, and hits in it open there. If a hit is no longer in the session file, a line under the title says so and the preview opens on the next other match, or on the last message.
- `enter`: open the session, as from the list.
- `ctrl+n`/`ctrl+p`: next/previous matching message.
- `↑`/`↓`, `pgup`/`pgdn`, `home`/`end`: scroll.
- `esc`: return to the Finder.

Some terminals send `alt+enter` as a plain `enter`, which opens the session. Others capture it, for example for fullscreen, and zut never receives it.

Resume switches the workspace to the recorded cwd before replay, updating tools, instructions, sandbox, and file suggestions. It restores provider/model, rebuilding the agent if needed. Failed staged switches leave the current session unchanged.

The search index lives in `search/` next to `sessions/` (`$ZUT_HOME/search` by default) and holds words from session transcripts. It updates incrementally each time the Finder opens, so sessions removed outside zut (`zut sessions prune`, `rm`) keep their words in `search/` until the next Finder open. Deleting a session from the Finder removes its words right away. Deleting it is safe; it is rebuilt on the next open.

Tree-navigation branches appear only in `/session tree`. Unavailable with `--no-session`. Fresh interactive sessions get a concise model title after the first real prompt; resume restores it (see AI terminal titles).

#### Pinned sessions

Pin a session to keep it at the top of `/find`:
- `/pin` pins the current session; `/pin <reason>` pins it with a note, for example `/pin resume after the release`.
- On a pinned session, `/pin` unpins it and `/pin <reason>` replaces the reason.
- In the Finder, `alt+p` pins the selected session or unpins it.

With an empty query, pinned sessions come first (oldest pin first) with the pin mark and their reason. A search ranks them like any other session and hides the ones that do not match; a pinned session also matches when its reason contains every search word.

Pins live in `pins.json` beside `sessions/` and `search/` (`$ZUT_HOME/pins.json` by default; each Zutfile agent has its own). They are not part of session files, so they do not travel with an exported session. If `pins.json` is damaged, `/find` shows no pins and `/pin` reports the error; delete the file to start over. A session is saved after its first message; `/pin` needs a saved session.

### `/session`

`/session` opens an operation picker; direct forms include `/session info`, `/session timeline`, `/session export [path]`, `/session import <path>`, `/session fork`, and `/session tree`.

- **`/session timeline`**: read-only floating inspector of the current system prompt, visible messages, reasoning summaries, and tool calls.
  - `up`/`down` or `pgup`/`pgdn`: select an event.
  - `tab`/`shift+tab`: summary, payload, result, schema, or transcript-derived timing.
  - `left`/`right` or `home`/`end`: scroll details; `/`: search; `esc`: return.
  - `ctrl+e`: export JSON to the default export directory, with `0600` permissions where supported.

  Images show MIME/size; private provider signatures and encrypted reasoning are omitted. Review conversation/tool text before sharing. Context estimates use bytes, not exact tokens.
- **`/session export [path]`**: save the running main transcript to `~/Downloads/<timestamp>-<session-id>-<prompt-slug>.zutsession` by default. Override with a path: directories get dated filenames; bare names gain `.zutsession`. Strips metadata cwd to hide filesystem layout. Includes messages, tool calls/results, compactions, usage, **not `/subagents` child journals**. Copy those machine-local conversations manually from child views.
- **`/session import <path>`**: copy a `.zutsession` into `$ZUT_HOME/sessions/<cwd-hash>/` with fresh ID/current cwd, then switch to it. Imports appear in `/find`, `/jump`, and the current-family tree when applicable. Drag-dropped paths work; surrounding quotes are stripped.
- **`/fork`**, also **`/session fork`**: a `/jump`-style picker copies through a past user turn into a new branch, switching without a provider call. Parent stays on disk. Try another question or rewind; tree user rows instead restore editable prompts with images.

  Daemon `/fork`, tree branches, and `/btw` inherit only registered-parent launch settings: cwd, tool/extension policy, confirmation/sandbox, environment, zutfile permissions. No client overrides; unregistered parents fail with `parent session not found`.
- **`/session tree`**: browse root ancestor/descendants, not unrelated cwd roots. Opens immediately; history loads in the background, recent messages first. Rows read oldest to newest like the chat, each with role, date and time to the second, and message text. `up`/`down`, `enter` select available rows; `esc` cancels loading or closes.

  Pre-compaction user/assistant messages remain forkable; tools, compaction checkpoints, shell/image helpers, and internal context are hidden. Messages indent at branch points; `current` marks the endpoint. Empty/detached points have boundary rows. Fork points lost to compaction appear detached under the parent's current tail. Parentless/orphaned sessions are roots.

  User rows branch **before** the message, restoring editable text blocks/images with no provider call until submission. Assistant rows check out safe message boundaries; empty/detached boundaries open an empty editor. Navigation branches appear only in the tree.

  When daemon-attached, user rows check out a hidden branch, then restore the draft after attachment. Edit and Enter to resend there.

  Tree navigation requires a readable complete current family and no active turn, shell escape, compaction, startup/session load, dialog, picker, suggestion, or queued message.

  **Double Escape:** two parsed, unmodified bare `Esc` events within 500 ms open the tree under the same checks, from an idle editor without text/pending images. Intervening keys/timeouts reset; modified Escape does not count. Dialogs, confirmations, panels, pickers, and suggestions retain Escape behavior; busy Escape cancels. If terminal input cannot supply those events, use `/session tree`.

### `/jump`

One row per user prompt shows turn number, tool count, and first prompt line.
- `up`/`down`: select; `enter`: jump; `esc`: cancel.
- Printable characters extend the filter; backspace narrows it.
- `/jump <text>` pre-filters and jumps directly if exactly one turn matches.

Only the viewport changes, not the transcript. The turn appears at the top with `viewing turn N of M, pgdn to catch up`. Reach the bottom with `pgdn` or arrow scrolling to clear the indicator.

### `/btw`

This overlay freezes main context. Each isolated turn sees `system + main transcript + side-chat history so far`, with main tools/guards, including per-tool `--no-yolo` confirmation.

```
/btw                              # open the overlay, type questions interactively
/btw does PUT replace the whole resource?
```

`enter` sends; `esc` cancels calls or closes if idle; `ctrl+c` closes immediately. Replies/tools stay in the overlay, never enter the main transcript or session file, and are never re-read by later main turns.

### `/subagents`

Resident subagents are in-process conversations, not extra `zut` processes, each with stable session ID, provider client, tool registry, cancellation boundary, durable journal, and structured latest-turn result.

> **V0.x breaking changes:** old subprocess state is ignored and unsupported; jobs are never migrated or replayed. Remove old state when no longer needed. The `subagent_spawn`, `subagent_status`, `subagent_stop`, and `subagent_resume` tools are replaced by `subagent` with an `action`. Replace `--tools subagent_spawn` (now selects nothing) with `--tools subagent:spawn`, or `--tools subagent` for all actions. Under `--no-yolo`, "always allow" is per action: approving `subagent:status` never approves `subagent:spawn` or another action.

> For parallel coding, choose `isolation:"worktree"` so children cannot edit the host checkout. Shared mode is for read-only review or explicitly coordinated work. Worktrees prevent accidents; they are not a security sandbox.

```text
/subagents                                      # open the dashboard
/subagents new <task>                           # spawn an agent (shared mode)
/subagents new --agent reviewer <task>          # use a named markdown profile
/subagents new --reasoning high <task>          # set child reasoning
/subagents logs <id>                            # open one agent's transcript
/subagents send <id> <text>                     # send a follow-up turn
/subagents resume <id> <text>                   # explicitly continue a child session
/subagents kill <id>                            # stop a live child
```

- **Dashboard:** bounded child list by latest state change; rows show profile/model, `completed` instead of internal success, relative update time, short ID. `up`/`down`, `enter` open; `esc` closes. With resident children, composer `down` opens it without clearing drafts.
- **Child transcript:** main renderer combines finalized journals with immutable live projection. PgUp loads older bounded pages; Up/Down preserves scrollback; PgDn follows output. `enter` sends follow-ups, retaining drafts until durable acceptance; `esc` closes.
- **Persistence:** managed `transcript.jsonl` stores acceptance/finalized records; `metadata.json` is rebuildable; `result.json` holds up to 256 KiB final visible assistant text; worktrees may add `patch.diff`. Completion updates carry bounded text; child views show full history. Shutdown stops children; relaunch marks queued/running work `interrupted`, never replays. Resume with an explicit prompt.
- **Scheduling:** fair global default: six concurrent turns, one per child (`subagents.max_concurrent` overrides). No queue deadline unless positive `subagents.queue_timeout` durably fails overdue prompts. Required work stays unresolved until an explicit successful follow-up.
- **Limits:** no cumulative token budget/step cap; inherited `--max-steps` defaults to unlimited. Turns have model-context bounds and one compaction recovery. Last-turn prompts reaching 85%, 90%, 95% context get one non-blocking finish-up reminder per band in the next request.
- **Control:** `subagent` action `status` with `agent_id`, `include_result: true` retrieves terminal results without model calls. Check progress/side effects before resume; its `wait` blocks on the answering turn. Resume steers running turns unless `mode: "queue"` schedules next. `interrupt` cancels only the turn, retaining context for wrap-up. See [lifecycle and persistence](docs/subagents.md#lifecycle-and-persistence).
- **Workspace/results:** worktree mode captures a patch and changed-file list without applying it; shared mode uses the host checkout. References: `subagent://<id>`, `subagent://<id>/history`, `subagent://<id>/result`, `subagent://<id>/patch`.

**Proactive delegation:** `/settings` → **proactive delegation** or `/orchestrator` makes the interactive primary delegate implementation, debugging, testing, review, and broad research by default. Answers, quick lookups, few-line edits, and integration stay local.

The starting reply names parts, owners, and delegated profiles. The primary maps dependencies, parallelizes independent work, and uses feature-branch sub-worktrees for multi-part features. Review gates merges; merged worktrees/branches are removed. Blocking work uses `required: true`; the primary yields for host completion, never duplicating active workers' investigation, review, tests, or implementation.

Host-driven asynchronous completion/required-work outcomes persist through `[auto-subagents update]` and `[required-subagents update]`. Never poll status, dashboards, metadata, journals, event logs, or files solely to wait.

Even when off, permitted canonical `subagent` tools/profile metadata support user delegation and active skill workflows: named profiles, reasoning, per-spawn fast overrides, shared/worktree isolation, persisted lifecycle/results. See [docs/subagents.md](docs/subagents.md).

### Named subagent profiles

Discover markdown/frontmatter profiles in `~/.agents/agents/*.md` and `ZUT_AGENT_PROFILES` paths. Available `subagent` action `spawn` supplies `[subagents_list]`: choose a matching `agent` profile, or a clearly described general worker without `agent`. Bodies apply only to the selected child.

Without spawn permission, metadata is omitted; the proactive interactive primary works locally. Explicit headless `--orchestrate` remains manager-only and reports unavailable delegation instead of implementing. See [docs/subagents.md](docs/subagents.md) for discovery, fields, reasoning, and examples.

### `/settings`

`up`/`down` select; `enter` or `space` changes; `esc` closes (or backs out of a sub-view first). Settings save to `$ZUT_HOME/config.json` without restart. Timing differs by setting:

- **web search:** on by default for normal CLI DuckDuckGo search and `web_open` exploration of in-memory references or public URLs. `web_search_enabled: false` removes `web_search`, `web_open`, `web_find`, and `web_click` from the current interactive session and future normal CLI runs unless invocation tool overrides apply. Explicit `--tools web_search`, alone or in CSV, wins for that session and makes the row read-only with an explanation; rerun without it to change the default. Bot, default SDK, and packaged-agent runs never gain access from this setting. See [docs/web-search.md](docs/web-search.md).
- **render images when supported:** inline screenshots and `read` images via terminal image protocol, otherwise text placeholders. `TERM_PROGRAM` detection can be overridden; terminals with no image protocol force the greyed-out row off.
- **terminal alerts:** on by default, immediate; `terminal_alerts_enabled`. Bell on input needs (tool confirmation, question, login, blocked/paused goal), main-session stop, or structured extension alert. Terminal may make it audible, visual, or silent.
- **AI terminal titles:** on by default; `terminal_title_enabled`. One small hidden request to the active model after a fresh interactive session's first real prompt sets `zut: <title>` (max 40 Unicode characters). Saved with the session, restored on resume, never conversation context. Toggle applies immediately; startup context, resumed history, and slash commands never trigger generation. Disable to avoid the extra request.
- **next prompt suggestions:** off by default; `next_prompt_suggestions_enabled`. After each finished turn, one extra request to the active model predicts your next message and shows it dim in the empty input. Tab inserts it without sending. Typing or accepting hides the suggestion until you clear the input. Press `Esc` while the suggestion is visible to dismiss it; pressing `Esc` to clear a draft brings it back. Submitting, starting a new turn, switching sessions, or disabling the setting clears it. The request reuses the prompt cache, so it is cheap with prompt caching and pays the full context without it. Disabled on `github-copilot`, where each prediction would count as a premium request. On subscription logins (Claude, ChatGPT/Codex) each prediction also counts toward the plan's usage limits. Interactive mode only.
- **proactive delegation:** off by default; `/orchestrator` is the shortcut. See `/subagents` and Named subagent profiles above for delegation, permissions, host-driven completion, no-polling rules, and headless `--orchestrate` behavior.
- **fast mode:** off by default; `/fast` is the shortcut, effective next model call. Uses OpenAI Fast service tier for OpenAI, OpenAI Responses, and OpenAI Codex; other providers return unsupported-provider errors. May cost more; availability depends on model/account. Saves to the active profile, restored on profile switch; otherwise `fast_mode`.
- **lsp in main session:** on by default; `lsp_enabled` enables built-in `lsp` and code diagnostics.
- **lsp in sub-agents:** on by default; `subagent_lsp_enabled` applies to newly started children.
- **auto-compact threshold:** `off`, `70%`, `80%`, `85%` (default), `90%`, or `95%` of advertised model context; `auto_compact_threshold`. Controls before/after interactive-turn compaction. Accounting includes uncached input plus provider cache reads/writes, so cached turns still qualify. See `/compact` for recovery, handoff, and cancellation rules; `off` disables only percentage triggers.
- **jail new sessions by default:** off by default; `jail_by_default` confines new interactive, print, JSON, RPC, and background agents to their cwd and updates the current interactive session immediately. `/jail` and `/unjail` apply to the current session and the sessions that follow it (`/clear`, fork, resume), not to the default.
- **show loaded resources at startup:** off by default; immediate; `show_instructions_at_startup`. Compact sections above the transcript list the active Zutfile agent (`zut run`), loaded `AGENTS.md` paths, extensions, and user-installed skills, excluding built-ins.
- **TUI settings:** the status layout around the input is fixed; older `tui_status_position` and `tui_working_position` keys are ignored. **Input style:** `plain` (default prompt line), `lines` (separators above/below), or `block` (user-bubble style). Immediate; key `tui_input_style`. **Symbols:** the pin mark and its reason separator in `/find`. Immediate; key `glyphs`:

  | Value | Pin | Separator |
  |---|---|---|
  | `auto` (default) | `ascii` on the Linux console and other limited terminals, `nerd` elsewhere | |
  | `nerd` | Nerd Font `nf-md-pin` (U+F0403) | `·` |
  | `unicode` | `▲` | `·` |
  | `ascii` | `*` | `-` |

  `auto` needs a Nerd Font outside limited terminals; pick `unicode` or `ascii` otherwise. Limited terminals are a `TERM` of `linux`, `ansi`, `cons25` or `dumb`, a name starting with `linux-` or `cons25-` or ending in `.linux`, `vt` followed by a digit, or a name ending in `-m` or `-mono`. tmux and screen report their own `TERM`, so set `glyphs` explicitly there.
- **reasoning level:** off, minimum, low, medium, high, xhigh, max; saved in `config.json`, effective next call. Selector shows only distinct supported levels; non-reasoning models offer only `off`. Opt-in `max` is native on GPT-5.6 and adaptive-thinking Claude; other backends clamp to highest accepted effort. `/reasoning` opens it; `Ctrl+R` cycles supported levels.
- **color theme:** `auto` follows terminal foreground/background, ANSI palette, color depth, and supported live appearance changes. Fixed dark/light palettes and JSON overlays from `$ZUT_HOME/themes` or loaded extensions are available. Active custom files safely reload; invalid edits retain the last valid appearance, persistent deletion resets to auto. See [docs/themes.md](docs/themes.md).
- **model profiles:** nine shared provider/model/reasoning/fast-mode favorites. `enter` opens a slot's `/model` picker; `left`/`right` selects reasoning without changing the live model; `enter` saves; `backspace` clears. Active-slot edits apply/save model and reasoning immediately; `/fast` applies/saves its fast preference. Other-slot assignments leave the live model unchanged, even during a turn. Clearing the active slot detaches it without changing the live model. See [Model profiles](#model-profiles).

Dictation (`Alt+V`) has no settings row: configure `dictation` in `config.json` with `recorder`, `max_seconds`, and `language`. See [Dictation](#dictation).

### Model profiles

Use `Ctrl+1` ... `Ctrl+9` in the editor, or `/profile 1` ... `/profile 9`:
- Empty slots open `/model`: pick a model, adjust reasoning with `left`/`right`, then `enter` saves/activates using current fast mode. `esc` cancels unchanged. A slot concurrently cleared elsewhere also opens the picker.
- Assigned slots restore model, clamped reasoning, and fast mode, keeping transcript and accumulated cost across providers.
- Active-slot `/model`, `/reasoning`, `Ctrl+R`, and `/fast` changes save back automatically. Pick another slot first to preserve a favorite. Without an active slot, reasoning/fast changes save as plain `reasoning`/`fast_mode`.
- Status shows `[1]` ... `[9]`. Switching is forbidden during a turn; `/settings` assignment/clearing is allowed.

Daemon sessions share nine slots; edits appear immediately everywhere, but active slots are per-session. Attachment requires matching live model/reasoning/fast mode. Startup mismatches (resume/CLI options), rescue model swaps, and credential reloads detach without overwriting favorites.

If switching succeeds but saving fails, **model switched; profile not saved** means the live model stays and the slot detaches. Fix saving, then reselect.

Merge these fields into `$ZUT_HOME/config.json` while zut is closed. `quick_model_shortcuts` positions are 1–9; `active_model_profile` stores the default slot:

```json
{
  "active_model_profile": 1,
  "quick_model_shortcuts": [
    {"provider": "openai-codex", "model": "gpt-6-astra", "reasoning": "medium", "fast_mode": true},
    {"provider": "openai", "model": "gpt-5.6-sol", "reasoning": "max", "fast_mode": false}
  ]
}
```

- `{}` is an empty position. Hand edits affect later-created sessions.
- Missing, `0`, or out-of-range `active_model_profile` means no active slot; edits save as plain settings until selection. Activating sets the new-session default; clearing that slot resets it to `0`.
- Legacy model-only slots load: missing/empty `reasoning` and missing `fast_mode` mean off.
- Startup uses profile defaults, normalizes provider aliases, and clamps reasoning. Unavailable provider/model repairs the profile to the resolved fallback, preserving fast mode. CLI options and session restoration retain precedence; fast mode still requires provider support.
- Favorites are separate from named Zutfile and subagent profiles.

**AZERTY/terminals:** Ctrl with the French top row (`&`, `é`, `"`, `'`, `(`, `-`, `è`, `_`, `ç`) selects 1–9 without Shift; modified digits work too. Zut requests Kitty/CSI-u or xterm modifyOtherKeys reporting. If a terminal/multiplexer reserves the chord or sends ambiguous legacy control bytes, configure enhanced forwarding or use `/profile N`. Bare punctuation and ambiguous bytes are never reinterpreted. macOS Command also works when the terminal forwards Super.

### `/skills`

Lists discovered SKILL.md names, sources, descriptions; built-ins hidden. `enter` previews; `up`/`down`/`pgup`/`pgdn` scroll; `esc` returns. Reopening rediscovers edits. User discovery follows directory symlinks, skips cycles/dangling links, preserves nested aliases. Extension skills stay within their directory.

`p`/`g` toggle project/global pins. The session folds their bodies once into a fresh session's first genuine user prompt (interactive or headless); a read-only pending-selection notice leaves the editor unchanged. Resume and fork never reload pins. Pins save invocation, not tokens. See [pinning skills](docs/skills.md#pinning-skills) for storage, lifecycle, modes.

### `/compact`

A structured model summary replaces the transcript with one synthetic user message, preserving recent exchanges verbatim and resetting context. Use around 80%. Manual `/compact` never silently starts work. When the provider probably still has the conversation in its prompt cache, zut tries to reuse it; an unusable reply costs a second request (see [providers](docs/providers.md)).

State that must not drift is not summarized. zut rebuilds it from agent state at every compaction and places it before the summary, word for word: active `rules`, the skills used in the session (their `rules` frontmatter or a truncated body, within the limits in [skills](docs/skills.md#skills-after-compaction)), and the first 12 `plan` steps. No model rewrites this block, so repeated compactions do not reword it.

The chat marks the compaction with `── compacted · ~182k tokens · older messages not in model context · ctrl+o ──` (`ctrl+o` shows the summary). Earlier messages stay visible: when a compacted session is resumed or switched to, the end of its archived history appears dimmed above that line, within the usual resume tail of 80 messages, with a `N older messages` line when more exist. Archived messages are display-only; the model context is unchanged. The `/find` preview (`alt+enter`) shows all archived user and assistant text.

Automatic compaction runs in the background at the `/settings` threshold (`off`, `70%`, `80%`, `85%` default, `90%`, `95%`). `Compacting conversation history` appears as the activity above the input, with `(auto)` beside the context percentage. `esc` aborts without changing the transcript. `off` keeps manual compaction and automatic compaction/retry for context-window or payload-too-large responses.

Structural unfinished tails and model-token-limit output continue as before; truncated-output continuation is a separate priority rule. After successful after-turn threshold compaction:
- Visible assistant text promising future work may get at most two hidden, bounded recovery continuations. Completed text settles; newer queued user input wins.
- Interrupted sessions retain outstanding hidden handoffs on resume, including portable export/import, without showing them as chat messages.
- Only complete-effective-transcript branches retain handoffs. Earlier-turn `/fork` or `/session tree` selections and all pre-compaction-history branches drop them and start no hidden continuation.

Requests/compaction retain at most 32 KiB per tool result, 128 KiB total tool text, newest preferred. Omissions are marked for the model; full output stays visible and session-stored.

### `/jail`

Roots an accident-prevention sandbox at the session working directory:
- `read`, `write`, `edit`, `grep`: resolve paths, including symlinks, and reject outside targets.
- `worktree`: repository root, Git metadata, and resolved destination must all stay inside.
- `bash`: rejects obvious escapes (`sudo`, `rm -rf /`, leading `cd /`, `cd ..`, `cd ~`, `chmod -R`, `dd of=/`, and similar), plus outside-pointing shell arguments/redirections.

The location row below the input shows the `jailed` tag next to the working directory. Persist across launches with `/settings` → **jail new sessions by default**; `/unjail` unlocks the current session and the sessions that follow it (`/clear`, fork, resume), but does not change that setting.

This is not a hard security boundary. For real isolation, run zut in docker or a proper sandbox.

## Sessions

Interactive and print/json runs save JSONL transcripts in `$ZUT_HOME/sessions/<cwd-hash>/` unless `--no-session`. Resume with `--continue`, `--resume`, `--session <path>`, or TUI `/find`. Resume restores the recorded provider/model, rebuilding the agent if needed; failed rebuilds leave the current session intact. Empty sessions are deleted on close.

Usage checkpoints may store sanitized `retry_lifecycle` attempts, backoffs, terminal state, and allowlisted failure category, never raw provider errors or response bodies. Provider-context reconstruction ignores this metadata.

Outside the TUI, `zut sessions prune` groups sessions with missing working directories, showing counts and sizes for selection and confirmed permanent deletion. It rechecks selected directories before deletion; errors other than "not found" preserve sessions.

Unmounted paths can look deleted, and other zut processes' open sessions cannot be detected. Mount remote filesystems and ensure no live session uses a selected group before deleting.

`--older-than` prunes by last activity, including existing directories; `--cwd PATH` limits it to one directory. Units: `m` minutes, `h` hours, `d` 24-hour days, `w` 7-day weeks, `mo` calendar months, `y` calendar years. Files are rechecked before deletion and preserved if recently active.

```sh
zut sessions prune --dry-run                         # list missing-directory groups
zut sessions prune --older-than 4h --dry-run         # inspect four-hour inactivity
zut sessions prune --older-than 1mo --cwd ~/project  # select old sessions in one directory
zut sessions prune --older-than 1y --all             # select all matches, then confirm
zut sessions prune --older-than 30d --all --yes      # delete without prompting
```

`--all` selects every match but still confirms; `--yes` requires `--all` and skips prompts. Malformed, unreadable, and symlinked entries are reported and preserved. Scans cover `$ZUT_HOME/sessions/`, including named-agent namespaces, not explicit session files elsewhere.

To preview cleanup of old resident subagent journals, run `zut subagents prune --dry-run`.
See [pruning stored subagents](docs/subagents.md#pruning-stored-subagents) for age and safety rules.

## Daemon and sessions

A local daemon owns sessions. `zut`, `zut -p`, `--stream`, `--json`, `zut rpc`, and Telegram create or attach as clients. The first client auto-starts detached `zut daemon run`, printing `Starting zut daemon…` then `zut daemon ready (1.2s)` on stderr. An existing daemon produces no startup message.

```sh
zut ls [--json]                    # open daemon sessions
zut tree [--json]                  # sessions and subagents
zut attach [id|title-prefix]       # TUI; no argument: latest detached session in this directory
zut kill <id>...                   # exact IDs or unique ID prefixes
zut daemon status                 # pid, version, uptime, session count
zut daemon start|stop|restart      # starts empty
zut daemon logs [-f]               # print/follow log
zut daemon run [--idle-gc-hours N] # foreground; close detached idle sessions after N hours (default 24; 0 disables)
```

TUI event bursts recover automatically by replaying retained daemon events; if the ring has expired, the client refreshes its snapshot instead. Intentional takeovers and session closure still end attachment. Stream recovery and end reasons are recorded in `$ZUT_HOME/logs/client.log`.

Every daemon starts empty, including after crashes or auto-spawn. Old transcripts remain resumable, not detached live sessions. Startup best-effort deletes old `daemon/state.json` (possibly containing client environment secrets) and stale `daemon/sessions/` review journals; saved schedules remain.

Agents can see and message other sessions with the `sessions` tool ([Tools](#tools)).

TUI `/detach` leaves the session running and prints its `zut attach` command; `/exit` closes it. In daemon mode, idle or busy `ctrl+c` opens `Q quit · D detach · Esc cancel` after dialog handling or idle-input clearing:

- Q closes like `/exit`; failure keeps it open. After cleanup and terminal restoration, surviving transcripts get a `zut --resume <daemon-id>` hint. Resume creates a new live session; older transcripts still resume by UUID. No hint for `--no-session` or deleted empty transcripts.
- D acts like `/detach`.
- Esc or any other key cancels without interrupting the turn.
- A second `ctrl+c` forces exit after a bounded close attempt, reporting close errors as an exit notice.

Headless runs close on exit unless `--keep-session`, which leaves them in `zut ls` and reattachable.

Linux `zut daemon install` writes `~/.config/systemd/user/zut-daemon.service` with `Restart=on-failure` and prints `systemctl --user` commands; `--now` runs them. `zut daemon uninstall [--now]` reverses this.

Paths and logging:

- Socket: `$XDG_RUNTIME_DIR/zut/daemon.sock`, fallback `$ZUT_HOME/run/daemon.sock`; Windows: `%LOCALAPPDATA%\zut\run\daemon.sock`. Override with `ZUT_DAEMON_SOCKET`.
- Lock, pid, schedules: `$ZUT_HOME/daemon/`.
- Daemon log: `$ZUT_HOME/logs/daemon.log`, `0600`, rotates at 10 MiB to one backup, `daemon.log.1`. Oversized logs rotate on startup; later rotation precedes a write exceeding the limit. Records are not split.
- Interactive startup timings (session created, attached, first frame): `$ZUT_HOME/logs/client.log`, `0600`. Concurrent clients may append; rotation to `client.log.1` occurs only when opened over 10 MiB.
- Go panics and fatal runtime errors are also appended to `$ZUT_HOME/logs/client-crash.log` (TUI) and `$ZUT_HOME/logs/daemon-crash.log`, created with mode `0600` (best effort, no rotation).
- `ZUT_DAEMON_LOG=debug|info|warn|error` sets each process's level from its environment; default/unknown values use `info`. Restart the daemon to change its level. Default daemon logs include `daemon ready total=…`, `session ready total=…`, and `client disconnect` with client kind and reason (except during shutdown); `debug` adds startup/session phase timings (config, MCP servers, extensions, skills, session file) and shared MCP server stderr.

In the daemon environment, `ZUT_DAEMON_PPROF=1` or `true` enables pprof at `127.0.0.1:0` (OS-selected port); empty/unset disables it. Other values specify loopback `host:port`, including port `0`. Only loopback IPs and `localhost` (pinned to `127.0.0.1`) are accepted.

The bound address is logged and written to `$ZUT_HOME/daemon.pprof`, removed on shutdown. Listen failures are non-fatal; profiling stops with the daemon. Restart to apply changes. Endpoints expose process data to local users.

```sh
ZUT_DAEMON_PPROF=1 zut daemon
go tool pprof http://$(cat ~/.local/state/zut/daemon.pprof)/debug/pprof/heap
# fish:
go tool pprof http://(cat ~/.local/state/zut/daemon.pprof)/debug/pprof/heap
```

Examples use Linux defaults. Prefer `ZUT_HOME` if set, otherwise `$XDG_STATE_HOME/zut` if set. macOS defaults to `~/Library/Application Support/zut`; Windows to `%LOCALAPPDATA%\zut`.

Limitations:

- Bot services do not restart with the daemon. Run `zut telegram-bot start` again for a new session and polling.
- Windows autospawn is untested.
- Linux, macOS, FreeBSD, NetBSD, OpenBSD: socket peers must match the daemon UID, in addition to permissions (`0600` socket in your private directory).
- Windows: socket directory ownership must be the current user (Administrators when elevated), with a protected DACL granting access only to that user. zut applies it only to directories it creates or its default socket directory; it refuses non-private custom `ZUT_DAEMON_SOCKET` directories. There is no per-connection UID check.
- DragonFly BSD, Solaris, illumos, AIX, Plan 9, js, wasip1: daemon startup fails closed; daemon-backed modes are unavailable.
- These checks do not isolate same-user processes or privileged administrators.

## Providers

Built-in providers:

- **Subscription-capable**: Anthropic Claude Pro/Max (`anthropic`), OpenAI Codex / ChatGPT Plus/Pro (`openai-codex`), Kimi Code (`kimi`), SuperGrok/X Premium (`xai`), GitHub Copilot (`github-copilot`).
- **Direct API**: Anthropic, OpenAI Chat Completions, OpenAI Responses, DeepSeek, Google Gemini, Kimi/Moonshot, Moonshot CN, Groq, Cerebras, xAI, Together AI, Hugging Face Router, OpenRouter, Mistral, Z.AI, Xiaomi/MiMo token-plan regions, MiniMax global/CN, Fireworks, Vercel AI Gateway, OpenCode/OpenCode Go.
- **Cloud/platform**: Amazon Bedrock, Google Vertex AI, Azure OpenAI, Cloudflare Workers AI, Cloudflare AI Gateway.
- **Local/compatible**: Ollama, llama.cpp router, OpenAI-compatible local endpoints via `--base-url`.

`/login` stores keys or subscription credentials. `/model` lists only providers available through env vars, `auth.json`, Kimi CLI fallback, local Ollama, or a configured llama.cpp router.

## Models

`--list-models` and `/model` draw from three sources across built-in providers (the picker filters by availability):

- **Catalog**: baked-in Claude, GPT/Codex, Gemini/Gemma, Kimi/Moonshot, DeepSeek, Groq Llama/Gemma/Compound, OpenRouter, Bedrock/Vertex IDs, Azure OpenAI deployments, Copilot, and other provider entries.
- **Live**: provider model endpoints queried with stored keys; cached 24h in `$ZUT_HOME/models-cache.json`, refreshed in the background at startup. OpenCode Go joins `https://opencode.ai/zen/go/v1/models` with limits, prices, names, reasoning, and wire-adapter metadata from `https://models.dev/api.json` (the linked provider page's JSON source). Its cache is credential-fingerprint/endpoint scoped; SDK runtimes load matching metadata before resolving. Catalog listing proves neither consent nor regional eligibility, quota, or account access.
- **Speculative**: upstream-generator IDs not yet public. They return 404 until released.

The `/model` picker has an `all` tab plus one tab per provider (`tab`/`shift+tab`). Without a query, `all` groups models under provider headers (the current model's provider first), newest version first. Dated snapshots of a listed alias (`claude-opus-4-5-20251101`) stay hidden until you type. Typing fuzzy-matches provider, name, and ID (`opus46` finds `claude-opus-4-6`), literal matches first. Rows show the name, `speculative`/`snapshot`/`live` notes, the ID, and `●` on the current model; the line under the list shows context, max output, prices per 1M tokens, and reasoning levels. `←`/`→` (or `H`/`L`) change reasoning; `enter` selects.

The status-line context meter compares last-turn usage with the advertised context window. Historical tool-result text sent to providers is bounded, preserving call/result structure. Displayed and saved tool output remains complete.

### Model fallback (rescue)

Recoverable errors open a **rescue** model picker over chat: expired token (`401`), permission denied (`403`), rate limit (`429`), outage (`502`/`503`/`504`), or transient network failure.

Rescue uses `/model`'s list without tabs or groups (rows read `provider · name`, with the same fuzzy query and detail line), excluding the failed model and including only providers available through env vars, `auth.json`, Kimi CLI fallback, or ollama. `↑`/`↓` selects; `enter` retries the **same prompt**; `esc` dismisses. `tab` shows the full, pane-wrapped error; scroll with arrows or `PageUp`/`PageDown`, then `tab`/`esc` returns.

Shared OpenAI / Anthropic / Kimi / DeepSeek / Google / OpenAI-Codex HTTP streaming clients silently retry transient HTTP failures and connection-reset / EOF-before-headers errors up to four times (250ms, 750ms, 750ms, 750ms). Open streams get up to five reconnect attempts.

Separately, five minutes of stream silence triggers one immediate retry (`idle timeout (1/1)`); a second silent stream fails. Embedders configure `core.Agent.MaxIdleRetries` (`0` disables), independently of `MaxRetries`. Cancellation and context deadlines are never retried. Follow-ups queued during a stall go with the retry.

Rescue **drops launch-time `--api-key` and `--base-url`**, rebuilding with env / `auth.json` / provider defaults to avoid bad or provider-specific overrides. Use `/model` to retain overrides.

Candidates come from active credentials; no configuration needed. Bad-request, context-length, and serialization errors remain normal errors, not rescue candidates.

### Custom models

Use `$ZUT_HOME/models.json` (`$XDG_STATE_HOME/zut/` if set, otherwise the platform default above) to add or override catalog entries:

```json
{
  "providers": {
    "openai": {
      "models": [{
        "id": "gpt-5.5",
        "name": "GPT-5.5",
        "reasoning": true,
        "reasoningLevelMap": {"minimum": "low", "max": ""},
        "contextWindow": 400000,
        "maxTokens": 128000
      }]
    }
  }
}
```

Model fields: `id` (required), `name`, `reasoning`, `reasoningLevelMap`, `contextWindow`, `maxTokens`, `baseUrl`, `priceInput`, `priceOutput`, `priceCacheRead`, `priceCacheWrite`.

Optional `reasoningLevelMap` overrides protocol defaults. Keys: `minimum`, `low`, `medium`, `high`, `xhigh`, `max`. Map equivalent levels to each other; identity mappings such as `"max": "max"` enable levels beyond protocol defaults; `""` or `off` removes a level. `/reasoning` and requests use the same effective map.

Provider normalization:

- `openai-codex`, `openai-responses` → `openai`
- `anthropic-messages` → `anthropic`
- `moonshot`, `moonshot-ai`, `kimi-code` → `kimi`
- `deepseek-chat`, `deepseek-ai` → `deepseek`

Built-in IDs also work directly: e.g. `groq`, `openrouter`, `github-copilot`, `amazon-bedrock`, `google-vertex`, `azure-openai-responses`, `fireworks`, `vercel-ai-gateway`, `mistral`, `xai`.

User entries show `source: user` in `--list-models` and override baked-in/live metadata without hiding other entries. Missing/invalid files are silently ignored.

#### Custom providers

Unknown provider IDs define custom providers. Set provider `baseUrl` and `api`: `openai` (default, Chat Completions), `openai-responses` (Responses), or `anthropic` (Messages). Unknown `api` warns and falls back to `openai`. Model `baseUrl` overrides provider `baseUrl`.

```json
{
  "providers": {
    "my-company": {
      "baseUrl": "https://llm.mycompany.com/v1",
      "api": "openai",
      "models": [{"id": "company-llm-v2", "name": "Company LLM v2"}]
    }
  }
}
```

Custom providers appear in `--list-models`, `/model`, and `/login`. `models.json` holds no secrets. Supply keys through `/login`, `--api-key`, or upper-snake-case env vars (`my-company` → `MY_COMPANY_API_KEY`). Configured URLs also work keyless. Custom keys are saved without probing; invalid keys fail on first call.

Provider `"auth": "none"` ignores inherited, CLI, env, and stored credentials for inference/discovery and never executes command-backed keys. Use only for trusted keyless endpoints.

Provider `"discover": true` opts into OpenAI-style `/models` discovery and requires provider `baseUrl`. Discovered defaults: 32K context, 4K output; explicit entries override metadata. Failed refreshes retain the in-memory list; background discovery never executes command-backed credentials. See [custom model discovery](docs/providers.md#custom-model-discovery) for schema and limits.

For password-manager keys, add a matching `$ZUT_HOME/auth.json` entry:

```json
{
  "additional_api_key_creds": {
    "my-company": {
      "api_key_command": {
        "program": "op",
        "args": ["read", "op://Work/OpenAI/credential"],
        "timeout_ms": 120000
      }
    }
  }
}
```

Provider IDs must match in `models.json` and `auth.json`. Select directly:

```bash
zut --provider my-company --model company-llm-v2
```

### Kimi Code

Kimi supports the Kimi Coding endpoint and Moonshot OpenAI-compatible chat API.

```bash
zut --provider kimi
```

Defaults: model `kimi-for-coding`, URL `https://api.kimi.com/coding/v1`.

Credential order: `--api-key` → `KIMI_API_KEY` → `MOONSHOT_API_KEY` → `$ZUT_HOME/auth.json` → official CLI token `~/.kimi/credentials/kimi-code.json` (unless `/logout kimi` disabled it).

`/login` supports keys or Kimi Code subscription device-code OAuth: opens verification URL, waits for browser approval, saves to `auth.json`, and auto-refreshes.

For direct Moonshot keys or compatible endpoints:

```bash
zut --provider kimi --model kimi-k2-0905-preview --base-url https://api.moonshot.ai/v1 --api-key "$KIMI_API_KEY"
```

Kimi K3 routes: `kimi/k3`, `moonshotai/kimi-k3`, `moonshotai-cn/kimi-k3`, `opencode-go/kimi-k3`, `openrouter/moonshotai/kimi-k3`, `vercel-ai-gateway/moonshotai/kimi-k3`. All have a 131,072-token output limit. Add other Kimi/Moonshot IDs under `kimi` in `models.json`.

### xAI

Use `XAI_API_KEY` or `/login` subscription option `Sign in with SuperGrok or X Premium`. It opens a prefilled device-authorization URL and auto-refreshes the stored token. Default: `grok-4.5` via Responses API.

### DeepSeek

DeepSeek uses its OpenAI-compatible chat API.

```bash
zut --provider deepseek
```

Defaults: `deepseek-v4-pro`, `https://api.deepseek.com/v1`. Catalog: `deepseek-v4-pro` (reasoning), `deepseek-v4-flash`, matching current `GET https://api.deepseek.com/models` IDs. Add others under `deepseek` in `models.json`.

Credential order: `--api-key` → `DEEPSEEK_API_KEY` → `$ZUT_HOME/auth.json`.

`/login → api key` probes `/v1/models` once, then stores the key under `deepseek` in `auth.json`.

> **API key only:** no DeepSeek subscription OAuth. `/login subscription` lists only Anthropic, OpenAI, and Kimi; DeepSeek appears only in `/login → api key`.

> **Text-only wire format:** DeepSeek rejects multimodal content (`unknown variant image_url, expected text`). zut silently drops outgoing user/tool `ImageBlock` parts, retaining text and stored images. Switching to vision-capable Claude, GPT-4o/5, or Gemini sends images again.

For mirrors, gateways, or self-hosted endpoints:

```bash
zut --provider deepseek --base-url https://my-deepseek-mirror.example.com/v1 --api-key "$DEEPSEEK_API_KEY"
```

### Google Gemini

Google Gemini uses the [AI Studio Generative Language API](https://aistudio.google.com/).

```bash
zut --provider google
```

Defaults: `gemini-2.5-pro`, `https://generativelanguage.googleapis.com`. Catalog also includes `gemini-2.5-flash`, `gemini-2.5-flash-lite`, `gemini-2.0-flash`, `gemini-2.0-flash-lite`. `/v1beta/models` discovery adds IDs visible to your key.

Credential order: `--api-key` → `GEMINI_API_KEY` → `GOOGLE_API_KEY` → `$ZUT_HOME/auth.json`.

`/login → api key` probes `/v1beta/models` once, then stores the AI Studio key under `google` in `auth.json`.

> **API key only:** Gemini Advanced / Google One AI Premium consumer subscriptions provide no OAuth tokens. Selecting Google under `/login subscription` falls back to the key form. For OAuth/service-account auth, use `google-vertex`.

> **Free-tier limits:** AI Studio caps vary by model, per minute/day. Pro is strictest (a few requests/minute, ~50/day); Flash/Flash-Lite allow more. Pro returning 429 `"You exceeded your current quota"` while Flash works means Pro free-tier RPD exhaustion. Use Flash for agent loops or [enable billing](https://aistudio.google.com/app/apikey) on the project; the same key becomes pay-as-you-go (Pro: `$1.25/M` input, `$10/M` output).

Reasoning: `--reasoning off|minimum|low|medium|high|xhigh|max`, `/reasoning`, or `/settings` **reasoning level**. `max` is opt-in above `xhigh`: native on GPT-5.6, GPT-6, and adaptive-thinking Claude; unsupported providers clamp to their highest effort. Budget-based providers retain model/provider caps.

Gemini 3.x uses `thinkingLevel` (`MINIMAL`/`LOW`/`MEDIUM`/`HIGH`). Gemini-3-Pro has a `LOW` minimum and uses `HIGH` for medium-or-higher requests. `off` omits reasoning config except for always-on thinking models; Gemini 2.0 has no thinking config.

Claude Opus 5.5:

- Anthropic: `--provider anthropic --model claude-opus-5-5`, 500,000 context tokens.
- Copilot: `--provider github-copilot --model claude-opus-5.5`, 1,000,000 context tokens, subject to account access.
- Output: up to 128,000 tokens. Always-on adaptive thinking: `low`, `medium`, `high`, `xhigh`, `max`; default/`off`/`minimum` use `low`. Selector hides unsupported levels.
- Catalog prices per million: $4 input, $20 output, $0.20 cache reads, $5 cache writes. Copilot billing follows your plan.

GPT-6 Sol/Luna: select `gpt-6-sol` or `gpt-6-luna` with `--provider openai`, `openai-responses`, `openai-codex`, or `github-copilot` (API keys or Codex/Copilot subscriptions). Both use Responses API, up to 128,000 output tokens, and `low` through `max` reasoning. Context: OpenAI 272,000; Codex 500,000 working budget; Copilot 1,000,000. Subscription access depends on account availability and organization policy.

Add Gemini IDs under `google` in `models.json`.

### Gemini Enterprise Agent Platform (formerly Google Vertex AI)

[Gemini Enterprise Agent Platform](https://cloud.google.com/products/gemini-enterprise-agent-platform) is Google's enterprise/GCP Gemini endpoint. `google-vertex` supports Cloud API keys and `service_account` / `authorized_user` files, not consumer Google login or full ADC (metadata-server/workload-identity credentials).

```bash
zut --provider google-vertex
```

Environment, read at construction:

- `GOOGLE_CLOUD_PROJECT`: required GCP project ID.
- `GOOGLE_CLOUD_LOCATION`: default `us-central1`.

Credential order:

1. `GOOGLE_CLOUD_API_KEY`: GCP console key sent as `x-goog-api-key`, no token exchange.
2. `GOOGLE_APPLICATION_CREDENTIALS`: supported JSON file path.
3. Default ADC file from `gcloud auth application-default login`: Unix `~/.config/gcloud/application_default_credentials.json`; Windows `%APPDATA%\gcloud\application_default_credentials.json`.

Supported file types:

- `type: "service_account"`: signs a private-key JWT and exchanges it for a short-lived token.
- `type: "authorized_user"`: exchanges client ID, client secret, and refresh token for a short-lived token.

Tokens are cached in memory and refreshed on demand. Without credentials: `vertex: no auth — set GOOGLE_CLOUD_API_KEY or GOOGLE_APPLICATION_CREDENTIALS`.

### Local models with ollama

[ollama](https://ollama.com) serves a local OpenAI-compatible API; any pulled model works.

```bash
ollama pull qwen3.5:4b
zut --provider ollama --model qwen3.5:4b
```

Local defaults: `http://localhost:11434`, no API key.

### Ollama Cloud with OLLAMA_API_KEY

`OLLAMA_API_KEY` from [ollama.com/settings/keys](https://ollama.com/settings/keys) selects Ollama Cloud without `--base-url`:

```bash
export OLLAMA_API_KEY=...
zut --provider ollama --model gemma4:31b
```

Endpoint precedence:

1. `--base-url` wins; `--base-url http://localhost:11434` forces local even with a key.
2. Model/provider `baseUrl` in `models.json`.
3. A real key (`--api-key`, `OLLAMA_API_KEY`, `/login`) selects `https://ollama.com/v1`.
4. No key: local, no auth.

`/login → api key → Ollama` saves to `auth.json`. `--api-key` overrides env/stored keys.

Remote/authenticated example:

```bash
zut --provider ollama --model llama3 --base-url https://my-server.com/v1 --api-key my-token
```

Save model settings to avoid repeated flags:

```json
{
  "providers": {
    "ollama": {
      "models": [{
        "id": "qwen3.5:4b",
        "name": "Qwen 3.5 4B",
        "contextWindow": 32768,
        "maxTokens": 8192
      }]
    }
  }
}
```

`ollama` uses OpenAI Chat Completions and also works with vLLM, LM Studio, LocalAI, and other compatible servers.

### Local models with llama.cpp router mode

zut manages GGUF files and loaded-model inference through a recent [llama.cpp](https://github.com/ggml-org/llama.cpp) router's OpenAI-compatible API. This is separate from Ollama (normally port `11434`; use provider `ollama`).

Install/update llama.cpp, e.g. macOS Homebrew:

```bash
brew install llama.cpp
# or, when already installed
brew upgrade llama.cpp
```

Create a GGUF directory; start `llama-server` without `--model`, `-m`, or `-hf` (those select single-model mode, not the required router API).

```bash
mkdir -p ~/llama-models

llama-server \
  --models-dir ~/llama-models \
  --no-models-autoload \
  --jinja \
  --host 127.0.0.1 \
  --port 8080 \
  -ngl 999 \
  -c 32768
```

`--no-models-autoload` delegates loading to `/llama`; `--jinja` enables chat templates for better tool calls. `-ngl 999` requests maximum GPU offload; `-c 32768` caps each loaded model at 32K context. Adjust for your hardware.

Check router mode before configuring zut:

```bash
curl http://127.0.0.1:8080/health
curl http://127.0.0.1:8080/models
```

`/models` must return JSON with a `data` array. A 404 usually means an outdated server, wrong port, or single-model mode.

In `/login → api key → llama.cpp`, enter router URL `http://127.0.0.1:8080`; leave the key empty for local-only use. Omit `/v1`; zut derives inference URLs. URL/key are saved in `$ZUT_HOME/auth.json`.

Or use environment variables:

```bash
export LLAMA_BASE_URL=http://127.0.0.1:8080
export LLAMA_API_KEY=optional-secret
```

For auth, pass the matching server `--api-key`. Keep `--host 127.0.0.1` unless remote access is needed.

`/llama` lets you:

- inspect router model states;
- search Hugging Face GGUF repositories;
- choose quantization and download with byte progress;
- explicitly load/unload models;
- press `d` to request confirmed deletion of downloaded cache models.

zut cannot remove `--models-dir` or preset models; delete them at their source. Router deletion removes the selected cached GGUF, but some llama.cpp versions retain shared artifacts such as `mmproj`; remove the repository cache directory manually if unneeded.

Hugging Face search uses `HF_TOKEN` when set. Gated repositories need prior approval and an authorized `HF_TOKEN` in `llama-server`, which performs downloads.

`/model` refreshes the router and lists only loaded models under `llama.cpp`; unloaded models cannot infer. Load with `/llama`, then select with `/model`.

Ollama's internal model storage is not a llama.cpp GGUF source. Download via `/llama`, or put GGUFs in `~/llama-models` and restart the router to discover manually added files.
## Clipboard images

In main chat, `ctrl+v` tries images before text. `[clipboard image #N]` markers attach on submit; `esc` or `ctrl+c` clears them with the input. Wayland needs `wl-paste` (`wl-clipboard`); X11 uses `xclip` when available. Images over 32 MiB fall back to text paste.

## Dictation

`Alt+V` starts recording; press again to stop and transcribe. `Esc` cancels without uploading. The transcript inserts at the cursor without submitting, with any model/provider.

Below the editor, red `● REC mm:ss` shows the recorder and live microphone levels. Upload shows a spinner, duration, size, and service; insertion briefly shows word count, service, and transcription time.

**Requirements.** Use `/login` OpenAI/ChatGPT OAuth (as for `openai-codex`), not an API key. Errors: `Dictation needs a ChatGPT login (/login)`, `ChatGPT login expired, run /login`, or `No speech detected` for silence.

**Recorder.** First on `PATH`: `pw-record`, `parecord`, then `ffmpeg` (PulseAudio on Linux; AVFoundation `:0` on macOS). Windows requires `dictation.recorder`, e.g. `["ffmpeg", "-loglevel", "error", "-f", "dshow", "-i", "audio=Microphone (device name)", "-ac", "1", "-ar", "16000", "-c:a", "pcm_s16le", "-y", "{output}"]`. Omit `-nostdin` for graceful stopping.

**Configuration.** Optional keys in `$ZUT_HOME/config.json`:

```json
{
  "dictation": {
    "recorder": ["pw-record", "--rate", "16000", "--channels", "1", "--format", "s16", "--container", "wav", "{output}"],
    "max_seconds": 600,
    "language": "fr"
  }
}
```

- `recorder`: argv, no shell; must contain `{output}` and write WAV.
- `max_seconds`: auto-stop/transcribe timeout; default `600`, range `1`–`1800`. Other values fail config loading.
- `language`: ISO-639-1 hint, e.g. `fr`; omitted means auto-detect.

**Privacy and limitations.** Private temporary WAV (16 kHz mono), deleted after transcription. Uploads go to ChatGPT's private, undocumented `chatgpt.com/backend-api/transcribe`, which may change or stop without notice. OpenAI retains audio (reportedly 30 days).

## Inline images

Tool images (e.g. `read` on PNG) render inline in **Ghostty**, **Kitty**, **iTerm2**, and **WezTerm**. Other terminals show MIME type, dimensions, and byte size. `ZUT_INLINE_IMAGES` controls this:

| Value | Effect |
|---|---|
| unset (default) | Detect via `TERM_PROGRAM`; placeholders in VS Code and Herdr. |
| `iterm`, `iterm2` | Force iTerm2 OSC 1337. |
| `kitty` | Force Kitty graphics. |
| `off`, `none` | Always show placeholders. |

Herdr support is experimental: enable `experimental.kitty_graphics`, then opt in with `ZUT_INLINE_IMAGES=kitty`.

Image frames fully repaint to prevent stale pixels on scroll, costing one terminal flash per frame. Use `ZUT_INLINE_IMAGES=off` to avoid it.

## Tool rendering

Each tool call renders as a `▌ name args` header followed by indented output in theme colors.

- **Code changes** (`edit`, `write`, and `ast` rewrites) always render in full. Diffs show real file line numbers, `⋮` between hunks, and green/red row tints; written files show as added lines. The header shows `+N -M` change counts. LSP diagnostics follow the change as warning-colored text.
- **While streaming**, `write` and `edit` show a fixed-height window: a progress row plus the last 12 rows of the content being written (for `edit`, the current edit's old text as `-` rows, then its new text as `+` rows).
- **Other tools** collapse results longer than ~12 lines to a preview with `... (N more lines, ctrl+o to expand)`.
- **`bash`** shows its command only in the header, truncated to fit. `ctrl+o` also shows the full `$ command` line above the output.

Diff tints come from the theme (`diff_add_bg`, `diff_del_bg`; see [docs/themes.md](docs/themes.md)).

### Tool arg width

Headers summarize the primary `path`, `command`, or query on one line, truncated at 60 cells (e.g. `web_answer What is the best architecture to implement resilience wit...`). Override with:

```sh
ZUT_TOOL_ARG_WIDTH=120 zut   # up to 120 cells
```

| Value | Effect |
|---|---|
| unset (default) | 60 cells. |
| integer in `[20, 500]` | Use this many cells. |
| anything else | Fall back to 60. |

## Compact input

Sent messages default to background-tinted bubbles with a left `▌` bar and blank padding rows above/below (three rows for one line). `compact_input` removes tint and padding, leaving `▌ your text` per wrapped row:

```json
{
  "compact_input": true
}
```

| Value | Effect |
|---|---|
| unset / `false` (default) | Padded, tinted bubble. |
| `true` | One gutter line per wrapped row. |

`ZUT_COMPACT_INPUT` overrides config: `1`/`true`/`on`/`compact` forces compact; `0`/`false`/`off`/`bubble` forces bubbles.

```sh
ZUT_COMPACT_INPUT=1 zut   # compact, just this run
```

## Queued messages

While the agent works, `enter` steers text and screenshots into its active turn. Pending messages appear above the input as `sliding in: <text> [image]` until delivered, in order, before the next model call.

- The running tool finishes; remaining calls in its batch get skipped with error results so the agent can reconsider. Sub-agent reports/host events do not skip tools.
- Submit any number. Unread accepted messages continue in a follow-up turn; compaction delays delivery until it finishes.
- Telegram submissions wait for separate turns and replies.
- `alt+up` recalls the newest queued user message with image markers, skipping host events/reports. Without a known message, normal editor/scroll navigation applies.
- `esc` cancels the turn, recalls that message, and drops stale follow-ups. `ctrl+c` never interrupts a busy turn.
- Daemon recall appends the draft/images on a new line if you edit during retrieval. Only one recall runs; another `esc` requests cancellation after retrieval.
- Daemon `ctrl+c` opens the quit/detach menu above. In-process, it arms the exit hint; repeat within two seconds to exit.

Recall keys: `Alt+↑` (`Option+↑` on macOS); `Alt+Shift+↑` in Vev (pane navigation owns `Alt+↑`); `Option+Shift+↑` in macOS VS Code terminals. The `$TERM_PROGRAM`-aware hint appears only when a user message can be recovered.

Busy slash commands:
- Immediate: `/help`, `/info`, `/jump`, `/btw`, `/find`, `/pin`, `/skills`, `/reasoning`, `/settings`, `/jail`, `/unjail`, `/exit`.
- Cancel the turn first: `/clear`, `/compact`, `/login`, `/logout`, `/model`, `/reload-ext`, `/cd`, `/llama`, `/fork`, `/session fork`. The command waits for the turn, compaction or `!command` to stop, then runs; `esc` drops it, and a failed cancel drops it with an error. Running background agents alone do not hold it back.

## Keys (interactive mode)

### Input

| Key | Action |
|---|---|
| `enter` | Submit (steers the active turn if the agent is busy). |
| `alt+enter` | Newline. |
| `tab` | Complete selected slash command/file/path; else insert a shown next prompt suggestion; otherwise next model profile (empty slot opens picker). |
| `shift+tab` | Previous model profile (empty slot opens picker). |
| `esc` | A shown next prompt suggestion is dismissed first, without clearing input or arming the tree gesture. Busy: cancel turn. Idle: clear input. Two parsed bare `Esc` presses within 500 ms open `/session tree` only with an idle, empty editor. Dialogs, busy/queued work, and modified keys retain precedence. |
| `ctrl+c` | Idle: clear input/queue. Otherwise daemon: Q quit / D detach / Esc cancel menu; Ctrl+C again forces quit. In-process: exit hint; repeat within 2s to exit. Outside the menu, `esc` cancels running turns. |
| `ctrl+d` | Exit on empty input. |
| `ctrl+l` | Redraw the screen. |
| `ctrl+v` | Paste text into focused chat, side chat, dialog, filter, or credential input. Main chat attaches images to the next prompt via macOS pasteboard, Wayland `wl-paste`, or X11 `xclip`. Linux text uses `wl-paste`, `xclip`, or `xsel`; native bracketed paste needs none. |
| `ctrl+o` | Expand/collapse long tool results (read, bash, worktree, grep, glob, lsp, web_search, …). `edit`, `write`, and `ast` rewrites always render in full. |
| `ctrl+r` | Cycle supported reasoning levels; applies to future calls and persists in `config.json`. |
| `ctrl+f` | Open the [Finder](#find) to search sessions and messages. |
| `ctrl+1` ... `ctrl+9` | Activate persistent model/reasoning/fast-mode profile; empty slots open picker. French AZERTY Ctrl + top-row symbols work if forwarded. Rejected during turns. See [Model profiles](#model-profiles); fallback: `/profile N`. |
| `alt+v` | Start/stop-and-transcribe dictation; `esc` cancels. Needs ChatGPT login. See [Dictation](#dictation). |
| `@` | Browse working-directory files/directories. |

### File picker (`@`)

| Key | Action |
|---|---|
| `@` | Open picker at input start or after a space. |
| `up`, `down` | Navigate the file list. |
| `right` | Open the selected directory. |
| `left` | Go back to the parent directory. |
| `enter` | Insert selected file/directory chip (`[file:name]` or `[dir:name/]`). |
| `esc` | Close the file picker. |

Filter with `@read` to show entries containing "read". File chips expand to full paths on submit. Dropped files and directories also become chips.

### Editor line navigation

| Key | Action |
|---|---|
| `ctrl+a`, `ctrl+e` | Jump to start or end of line. |
| `alt+left`, `alt+right` | Jump one word back or forward. |
| `ctrl+u`, `ctrl+k` | Delete to start or end of line. |
| `ctrl+w`, `alt+backspace` | Delete the previous word. |
| `up`, `down` | Move in multiline input. Top edge: `up`/`down` browse older/newer prompts. Bottom edge: `down` opens resident-subagent picker if children exist, preserving draft. |

### Chat scroll

| Key | Action |
|---|---|
| `pgup`, `pgdn` | Scroll one page up or down. |
| `up`, `down` (editor empty, not browsing prompt history) | Scroll three lines; `down` opens resident-child picker first if available. Most terminals route the mouse wheel here. |

## Extensions

Opt-in subprocess JSON-RPC extensions work in any language; none are installed by default. They register commands/tools, block or rewrite tool args, gate turns before model calls, and rewrite visible assistant text. Hot-reload with `/reload-ext`.

### Install and manage

```bash
zut ext install <path|git-url>   # copy / clone into $ZUT_HOME/extensions/
zut ext install --build=go <path> # explicitly build/install local Go source
zut ext list                      # installed extensions
zut ext doctor                    # load, registration, conflict diagnostics
zut ext logs <name> [-f]          # print / tail stderr log
zut ext enable <name>             # re-enable
zut ext disable <name>            # keep files
zut ext remove <name>             # delete directory
```

Local installs validate `extension.json` and extension-relative executable paths. Builds are never implicit: use `--build=go` for local Go source; other languages must supply artifacts/launchers. Failed validation/builds leave no partial install.

`doctor` reports manifest errors, disabled/shadowed extensions, load errors, ready/auto-ready state, commands/tools, conflicts, warnings, and stderr log paths; normal startup remains fail-soft.

Develop with repeatable `zut --ext <path>`: no install, and working copies override installed namesakes.

### Updating extensions

`zut update` updates the binary and installed git extensions. Daemons keep the old binary until `zut daemon restart`; version mismatches print a reminder, even when zut is up to date. No automatic restart. If the daemon protocol is incompatible, `zut daemon stop` and `zut daemon restart` fall back to SIGTERM on Linux only, after acquiring a stable process handle and verifying that the recorded process has the daemon lock file open while the lock is held. If verification is unavailable or fails, or on other platforms, the error identifies the PID to stop manually. When `zut daemon restart` or `zut daemon stop` closes an attached interactive TUI, it restores the terminal and prints `session closed: daemon stopped`, followed by `Resume this session: zut --resume <id>` if the session transcript still exists.

`zut update --restart-daemon` installs then runs the equivalent restart (starts a missing daemon). Sessions restore idle, not mid-turn. If already up to date, only a mismatched daemon restarts; otherwise: `zut: daemon already runs <version>; nothing to restart`. Restart failure returns an error but leaves the new binary installed. `zut update --check` only checks; it cannot combine with `--restart-daemon`.

Per extension:
- Skip disabled extensions and those without `.git/` (e.g. `zut ext install ./local-path`).
- Stash dirty/untracked files (e.g. `todos.json`, `config.json`), `git pull --ff-only`, then pop. Pop conflicts leave markers and a warning.
- Git failures (divergence, offline, etc.) report `failed` and continue; they never abort `zut update`.
- No post-pull build (`go build`, `npm install`, `make`). Authors should commit runnable artifacts (binary/transpiled JS). Otherwise build explicitly, reinstall, or `/reload-ext` a working copy.

### Theme-only extensions

`extension.json` plus `theme.json` or `themes/theme.json` needs no executable/subprocess. Themes appear in `/settings` with their source. See [docs/themes.md](docs/themes.md).

### Reference

Go, TypeScript, Node, and shell examples: `examples/extensions/`. Protocol and SDK API (`packages/agent/ext`): [docs/extensions.md](docs/extensions.md).

## Skills

Skills are folder-local `SKILL.md` files with YAML frontmatter. Startup discovery adds names to the system prompt; the built-in `skill` tool loads bodies on demand.

Defaults: built-ins plus user skills in:
- `./.zut/skills/<name>/SKILL.md` (project)
- `$ZUT_HOME/skills/<name>/SKILL.md` (global)
- `./.claude/skills/<name>/SKILL.md`, `~/.claude/skills/<name>/SKILL.md` (Claude-compatible)
- `./.agents/skills/<name>/SKILL.md`, `~/.agents/skills/<name>/SKILL.md` (agent-compatible)

User roots scan recursively. Nested skills retain frontmatter `name` and accept root-relative slash paths, e.g. `systems-backend/subskills/golang-patterns`.

Frontmatter, authoring, and `examples/skills/`: [docs/skills.md](docs/skills.md).

## Telegram bot (bridge)

Both modes run in the daemon: bridge the current TUI session, or run a separate headless bot session for phone DMs.

### From inside the TUI

`/telegram` opens **connect**, **disconnect**. Direct commands: `/telegram connect`, `/telegram disconnect` (alias `/tg`).

When connected:
- Paired-user DMs prompt the same session; switch between phone and terminal.
- TUI messages mirror as `you: ...`, replies as `zut: ...`.
- Telegram messages remain their own bubbles (no mirror); replies have no prefix.

The daemon bridge survives `/detach`. It refuses to poll a bot already used by the bot service: competing long polls lose messages.

### Bot service

```bash
zut telegram-bot setup     # paste/verify/save BotFather token
zut telegram-bot start     # run in daemon; start daemon if needed
zut telegram-bot stop      # stop bot and close session
zut telegram-bot logs -f   # bot daemon-log lines; omit -f to print/exit
zut telegram-bot status    # masked config + running state
zut telegram-bot reset     # forget token and paired user
# `zut tg ...` aliases every subcommand
```

One headless session appears in `zut ls`, using `start`'s cwd, environment, and flags. Daemon restarts do not restart it; the next `start` creates a new session. Old transcripts remain resumable.

Setup:
1. Ask [@BotFather](https://t.me/BotFather) for `/newbot`; copy its token.
2. Run `zut telegram-bot setup`; paste the token.
3. Run `zut telegram-bot start` in the agent's working directory.
4. Send the bot `/start`. The first user claims it (`allowed_user_id`); all others are rejected.

DMs become prompts. Photos and `image/*` documents download for vision-capable models. Case-insensitive bot commands: `/help`, `/status`, `/stop` (cancel turn). Config: `$ZUT_HOME/bot.json`, mode 0600.

Both bridges remove existing webhooks before long polling, preserving pending updates. Telegram forbids simultaneous webhooks and `getUpdates`; do not share this token with a webhook service.

Normal flags apply: `--provider`, `--model`, `--cwd`, `--reasoning`, `--continue`, `--no-session`, `--no-tools`, etc. Example: `zut tg start -c --model claude-opus-4-1` resumes the latest session on Opus.

### Architecture: protocol-agnostic bot core

`packages/agent/modes/bot` owns turn queues, prompting, `/start`, `/help`, `/status`, `/stop`, status formatting, and per-turn credential refresh. Transports implement `BotAdapter`: inbound polling, replies, typing indicator, optional protocol-specific status. Telegram's adapter is in `packages/agent/modes/telegram`.

Add Discord, Slack, Signal, etc. with a new adapter package and subcommand; no runner, agent, or core changes. Channel IDs are adapter-owned opaque strings, not protocol-specific shared types.

## Development

```bash
make help      # list the important developer commands
make build     # build ./bin/zut as 0.0.0-dev
make test      # go test -race ./...
make test-fast # go test ./...
make lint      # golangci-lint + go vet + gofmt check
make lint-install # install the pinned golangci-lint version
make fmt       # gofmt -w .
make install   # install the current checkout with go install
make go-install # install the latest published module version
make release VERSION=0.1.0 # cross-compile release binaries
```

Source layout (single Go module, four packages under `packages/`):

```
cmd/zut/  main()
packages/provider/  LLM client surface, model catalog, streaming clients
packages/provider/auth/  credential store, api-key probe, oauth, login server
packages/core/  agent loop, sessions, cost tracking, compaction
packages/tui/  terminal raw-mode, input parser, editor, renderer, markdown, view
packages/agent/  cli wiring, arg parsing, system prompt, config
packages/agent/lsp/  LSP clients, server discovery, linters, diagnostics
packages/agent/extensions/  extension subprocess manager
packages/agent/extproto/  extension wire-format types
packages/agent/modes/  interactive tui, print, json, dialogs
packages/agent/modes/bot/  protocol-agnostic bot runner (BotAdapter interface)
packages/agent/modes/telegram/  telegram adapter, api client, daemon
packages/agent/tools/  read, write, edit, bash, worktree, grep, glob, lsp, web search, goals, sandbox
packages/agent/skills/  skill discovery, frontmatter parser, skill tool
packages/agent/subagents/  named profiles and resident background runtime
packages/agent/sdk/  public Go SDK for embedding zut in-process (package sdk)
packages/agent/ext/  public Go SDK for writing extensions (package ext)
```

Downstream consumers can depend on individual packages:
`go get github.com/bnema/zut/packages/core` pulls only `core` and its transitive deps (today: `provider`), no agent or TUI code.

## License

MIT
