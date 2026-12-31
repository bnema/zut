# zut

Single-binary Go coding-agent harness: provider-neutral agent loop, local session daemon, terminal UI, native MCP/LSP clients, and subprocess JSON-RPC extensions.

## Install

```bash
# macOS / Linux (verifies SHA-256 against checksums.txt)
curl -fsSL https://git.bnema.dev/zut/raw/main/install.sh | bash

# Go
go install github.com/bnema/zut/cmd/zut@latest

# From source
git clone https://git.bnema.dev/zut.git
cd zut
make build        # ./bin/zut
```

Windows (PowerShell):

```powershell
iwr -useb https://git.bnema.dev/zut/raw/main/install.ps1 | iex
```

Prebuilt archives and `checksums.txt` are published at [git.bnema.dev/zut/releases](https://git.bnema.dev/zut/releases).

## Usage

```bash
zut                                  # interactive TUI
zut "fix the failing test"           # interactive TUI with pre-filled prompt
zut -p "list exported functions"     # print final response and exit
cat diff.patch | zut "review this"   # piped stdin implies print mode
zut --stream "explain this package"  # stream text to stdout, tool activity to stderr
zut --json "refactor main.go"        # newline-delimited JSON events
zut -p --orchestrate "implement X"   # bounded subagent delegation + final synthesis
zut rpc                              # bidirectional NDJSON over stdin/stdout

zut -c                               # resume latest session for cwd
zut -r [id]                          # pick or resume (daemon ID / UUID); attaches if still live
zut ls [--json]                      # list live daemon sessions
zut tree [--json]                    # show sessions by project, with branches and subagents
zut notes [--all] [--json]           # show project notes (--all: every project)
zut attach [id|title-prefix]         # attach TUI to a running daemon session
zut kill <id>...                     # stop daemon sessions
zut daemon status|start|stop|restart # manage the local session daemon

zut run <dir|.zut|owner/repo>        # run a portable zutfile agent
zut ext list|install|doctor|remove   # manage extensions
zut mcp list|add|remove|status       # manage MCP servers
zut tg setup|start|stop|status       # manage Telegram bridge
zut update [--check]                 # update binary and git extensions
zut --list-models                    # list available models
zut --help                           # full flag and subcommand reference
```

Run `/help` inside the TUI for slash commands and keybindings.

## Authentication & state

Credentials are resolved in order:

1. `--api-key`
2. Provider environment variable (`ANTHROPIC_API_KEY`, `OPENAI_API_KEY`, `GEMINI_API_KEY`, `MISTRAL_API_KEY`, `DEEPSEEK_API_KEY`, `OPENROUTER_API_KEY`, etc.)
3. `$ZUT_HOME/auth.json` (mode `0600`), populated via `/login` or `api_key_command`

`/login` supports API keys and subscription OAuth flows (Anthropic, OpenAI Codex, Kimi, Mistral, xAI, GitHub Copilot). Subscription flows reuse published CLI OAuth client IDs and may be revoked by providers; API keys are the stable default.

All persistent state lives under `$ZUT_HOME` (`$XDG_STATE_HOME/zut` when set; otherwise `~/.local/state/zut` on Linux, `~/Library/Application Support/zut` on macOS, `%LOCALAPPDATA%\zut` on Windows):

```text
$ZUT_HOME/
├── config.json         # provider, model, theme, proxy, and runtime settings
├── auth.json           # API keys and OAuth tokens (0600)
├── models.json         # optional custom providers and models
├── sessions/           # JSONL transcripts grouped by cwd
├── AGENTS.md           # optional global instructions appended to system prompt
├── SYSTEM.md           # optional identity override
├── skills/             # user SKILL.md files
├── themes/             # user theme JSON overlays
└── extensions/         # installed extensions
```

Project instructions are loaded by walking `AGENTS.md` from the filesystem root to cwd and appending them to the system prompt (`--no-context-files` skips this).

## Capabilities

- **Modes**: interactive TUI, print (`-p`), stream (`--stream`), NDJSON (`--json`), JSON-RPC (`zut rpc`), and Telegram bridge (`zut tg` / `/telegram`).
- **Provider refusals**: when a provider's safety filter declines a request, zut discards the reply without running its tools and shows the category, explanation and request ID the provider sent. The interactive UI also offers to switch model and retry, except when only rephrasing can help; `/btw` side chats only show the error.
- **Session daemon**: sessions run in a local AF_UNIX daemon so you can `/detach`, `zut attach`, inspect running work (`zut ls`, `zut tree`), or run scheduled cron prompts (`schedule`). Closing the terminal leaves the session live; resuming it (`-r`, `-c`, `--session`) attaches to it, taking control from any other client. Launch options such as `--no-yolo` or `--model` cannot be applied to a live session and are refused: use `zut attach <id>`, or `zut kill <id>` first. Headless runs never attach and are refused.
- **Session search**: `/find` searches every project and shows one row per session, including the branches made by going back in `/session tree`. It opens the branch you last wrote in; text found only in another branch gets its own row, tagged `older version`. Deleting a session from `/find` deletes all its branches, but not copies made with `/fork`.
- **System state** (Linux): the main agent sees the CPU load, available RAM, swap and free disk space of the machine with each message, and again during a turn when free RAM or disk moves by more than 10% of its total or free RAM falls below 15% or free disk below 10 GiB. Sub-agents do not get it.
- **Parallel work**: each main session with the `sessions` tool sees which other sessions are in progress, with what they do now, their goal, branches and sub-agents for its own project, and one line each for other projects. It is warned when another session changed the same file, even in another worktree. The view is sent again only when its own project changes. What a session does now is its plan step, or a line zut writes with one small extra model request per message you send; a change of that line alone sends the view again at most every 5 minutes. Providers that bill such requests separately, like GitHub Copilot, only show plan steps and the first title. Files changed by shell commands are not tracked, and idle sessions leave the view 10 minutes after their last turn.
- **Messages between sessions**: agents can message each other with the `sessions` tool, for example to announce a merged branch or a coming conflict. A running session reads the message at its next step; a session with no turn in the last 10 minutes, or none since it was opened, is woken only if you agree. Two sessions can exchange 10 messages until you type in either one, and an approval given in one session never applies to another.
- **Project notes**: an agent can leave a short note for its project (a decision, a changed interface, an area to avoid). Other main sessions with the `sessions` tool read it at their next step, and later ones get the last 5 notes of the project when they start. A note wakes nobody, is never an approval, holds at most 500 characters and is kept 7 days. A session can write 10 notes until you type in it, and a project keeps its latest 200. `zut notes` shows them.
- **Built-in tools**: `read`, `write`, `edit`, `grep`, `glob`, `ast` (`ast-grep`), `bash`, `python`, `worktree`, `lsp`, `web_search` / `web_open` / `web_find` / `web_click`, `plan`, `rules`, `update_goal`, `ask_user_question`, `subagent`, `skill`, `schedule`, `sessions`, plus opt-in `codemode` and `advisor`.
- **Parallel reads**: consecutive `read`, `grep`, `glob` and web tool calls run at the same time, up to 8 at once; any other tool runs alone, in order.
- **Providers**: Anthropic, OpenAI / Codex, Google Gemini / Vertex, GitHub Copilot, Amazon Bedrock, Azure OpenAI, Mistral, DeepSeek, Kimi, xAI, Groq, Cerebras, Together, Hugging Face, OpenRouter, Moonshot, Z.AI, Xiaomi, MiniMax, Fireworks, Vercel AI Gateway, OpenCode, Cloudflare AI, Ollama, llama.cpp, and custom OpenAI/Anthropic-compatible endpoints.
- **Extensibility**: native MCP client (stdio and streamable HTTP), subprocess JSON-RPC extensions in any language, `SKILL.md` skills, JSON theme overlays, and portable `.zut` packages.
- **Guardrails**: `--no-yolo` prompts before tool calls in interactive mode; `/jail` confines file/search/LSP/worktree tools to cwd. `/jail` is an accident-prevention guardrail, not a security sandbox (`python` and `codemode` are rejected while jailed; `bash` is not sandboxed).

## Packages & embedding

`zut` is a single Go module (`github.com/bnema/zut`) organized by responsibility:

| Package | Responsibility |
|---|---|
| `packages/core` | Agent loop, message/tool contracts, events, confirmation, sessions, compaction |
| `packages/provider` | Provider clients, streaming, retries, model catalog and discovery |
| `packages/provider/auth` | Credential storage, OAuth flows, token refresh, API-key probing |
| `packages/tui` | Raw-mode terminal input, layout, markdown rendering, themes, inline images |
| `packages/agent` | CLI, daemon/client wiring, config, MCP, LSP, tools, skills, subagents, advisor |
| `packages/agent/sdk` | In-process Go SDK (`Runtime.Prompt` -> `Event` channel); see `examples/sdk/` |
| `packages/agent/ext` | Go SDK for authoring subprocess extensions; see `examples/extensions/` |
| `packages/ignore` | `.gitignore`-style path matching |

`packages/core` depends only on `packages/provider`, with no agent or TUI dependency:

```bash
go get github.com/bnema/zut/packages/core
```

For non-Go embedding, spawn `zut rpc` and exchange NDJSON over stdin/stdout (examples in `examples/rpc/{go,node,python,shell}`).

## Documentation

| Document | Scope |
|---|---|
| [docs/providers.md](docs/providers.md) | Providers, OAuth, custom `models.json`, HTTP proxy, Ollama, llama.cpp |
| [docs/daemon-protocol.md](docs/daemon-protocol.md) | Local AF_UNIX daemon protocol |
| [docs/rpc.md](docs/rpc.md) | `zut rpc` and `--json` NDJSON wire format |
| [docs/extensions.md](docs/extensions.md) | Subprocess JSON-RPC extensions and `packages/agent/ext` SDK |
| [docs/mcp.md](docs/mcp.md) | MCP server configuration and shared stdio servers |
| [docs/codemode.md](docs/codemode.md) | Experimental `codemode` tool: Python API, limits, and access |
| [docs/lsp.md](docs/lsp.md) | Built-in LSP clients and CLI linters |
| [docs/skills.md](docs/skills.md) | `SKILL.md` discovery and frontmatter |
| [docs/subagents.md](docs/subagents.md) | Resident subagents, profiles, and `--orchestrate` |
| [docs/themes.md](docs/themes.md) | Built-in and custom JSON themes |
| [docs/web-search.md](docs/web-search.md) | Public-web search/fetch tools and egress limits |
| [docs/zutfiles.md](docs/zutfiles.md) | Portable `.zut` agent packages and permissions |

## Development

```bash
make build      # build ./bin/zut (0.0.0-dev)
make test       # go test -race ./...
make test-fast  # go test ./...
make lint       # golangci-lint + go vet + gofmt check
make fmt        # gofmt -w .
```

## License

[MIT](LICENSE). Forked from [zot](https://github.com/patriceckhart/zot), originally created by Patric Eckhart.
