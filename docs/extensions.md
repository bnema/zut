# zut extensions

Extensions are opt-in subprocesses speaking NDJSON over stdin/stdout (any language). None are installed by default. They can register slash commands and LLM tools, subscribe to or intercept lifecycle events, open interactive panels, push status/widgets/alerts, persist per-branch state, and bundle skills or themes.

Theme-only extensions (containing `theme.json` or `themes/theme.json` and no `exec`) do not spawn a subprocess; see [themes.md](themes.md).

## Discovery & manifest

Search order (project-local shadows global by `name`):

1. `./.zut/extensions/<name>/extension.json`
2. `$ZUT_HOME/extensions/<name>/extension.json`

Manifest (`extension.json`):

```json
{
  "name": "weather",
  "version": "1.0.0",
  "exec": "./weather",
  "args": [],
  "language": "go",
  "description": "current weather for a city",
  "skills": ["skills"],
  "enabled": true
}
```

| Field | Meaning |
|---|---|
| `name` | Required; must match `hello.name` |
| `exec` | Required for protocol extensions; path relative to manifest (or `PATH` launcher) |
| `args` | Optional argv passed to `exec` |
| `version`, `language`, `description` | Optional metadata |
| `skills` | Optional relative directories inside the extension containing `<name>/SKILL.md` or `SKILL.md` |
| `enabled` | Defaults to `true` |

## CLI & hot reload

```bash
zut ext list                              # installed extensions
zut ext doctor                            # validate manifests, loads, conflicts, log paths
zut ext install <path|git-url>            # copy or shallow-clone into $ZUT_HOME/extensions/
zut ext install --build=go <local-path>   # build local Go source, then install
zut ext enable|disable|remove <name>
zut ext logs <name> [-f]                  # print or tail $ZUT_HOME/logs/ext-<name>.log
zut --ext ./my-ext                        # one-run dev load (repeatable, overrides installed)
zut --no-ext                              # skip discovery (explicit --ext still loads)
```

`zut ext install` never builds implicitly; use `--build=go` for local Go source. Inside the TUI, `/reload-ext` restarts all extensions and rebuilds the tool registry.

## Lifecycle

1. Host spawns enabled extensions with stderr redirected to `$ZUT_HOME/logs/ext-<name>.log`.
2. Extension sends `hello` (`protocol_version: 2`); host replies with `hello_ack` (active `provider`, `model`, `cwd`, `extension_dir`, `data_dir`, `session`). Never write non-protocol output to stdout.
3. Extension sends `register_command`, `register_tool`, and `subscribe`, then `ready`.
4. On exit or `/reload-ext`, host sends `shutdown` and waits up to 2s for `shutdown_ack` before SIGTERM/SIGKILL.

A crashing extension does not take down `zut`.

## Wire protocol (version 2)

One JSON object per line, discriminated by `type`. Request/response frames correlate via `id`.

### Extension → host

| `type` | Key fields | Purpose |
|---|---|---|
| `hello` | `protocol_version: 2`, `name`, `version`, `capabilities` | Required first frame. Include `"tool_cancel"` to receive `tool_cancel` frames |
| `register_command` | `name`, `description` | Register slash command (case-insensitive) |
| `register_tool` | `name`, `description`, `schema`, optional `deferred`, `interactive` | Register LLM tool. Built-in/reserved names cannot be overridden |
| `subscribe` | `events[]`, `intercept[]` | Subscribe to or intercept lifecycle events (send before `ready`) |
| `ready` | — | Signal initial registrations complete |
| `command_response` | `id`, `action` (`prompt\|insert\|display\|open_panel\|noop`), payload, optional `error` | Reply to `command_invoked` |
| `tool_result` | `id`, `content[]` (`text`/`image`), optional `is_error`, `activate_tools[]`, `details` | Reply to `tool_call`. `details` (≤256 KiB JSON) is persisted as branch-scoped extension state and excluded from provider requests |
| `event_intercept_response` | `id`, optional `block`, `reason`, `modified_args`, `replace_text`, `context` | Reply to `event_intercept` within 5s (timeout = allow) |
| `submit` | `text` | Submit/queue a user prompt (interactive host only) |
| `panel_render` / `panel_close` | `panel_id`, `title`, `lines[]`, `footer` | Update or close an open panel |
| `status` | `key`, `level`, `text` | Set/clear persistent status item (empty `text` clears) |
| `widget` / `widget_clear` | `id`, `position` (`above_input`), `title`, `lines[]` | Set/clear persistent chrome widget |
| `notify` / `clear_notes` | `level` (`info\|success\|warn\|error`), `message` | One-shot notice or clear extension notes |
| `alert` | `kind` (`bell`), optional `reason` | Host-owned terminal/RPC alert |
| `shutdown_ack` | — | Acknowledge `shutdown` |

### Host → extension

| `type` | Key fields | Meaning |
|---|---|---|
| `hello_ack` | `protocol_version`, `zut_version`, `provider`, `model`, `cwd`, `extension_dir`, `data_dir`, `session` | Handshake reply; use `cwd` for project path and `data_dir` for extension state |
| `command_invoked` | `id`, `name`, `args` | User invoked a registered slash command |
| `tool_call` | `id`, `name`, `args` | Model called a registered tool (60s reply timeout unless `interactive: true`) |
| `tool_cancel` | `id` | Best-effort cancellation for abandoned `tool_call` (opt-in via `"tool_cancel"` capability) |
| `event` | `event`, payload, optional `session`, `state` | One-way lifecycle notification |
| `event_intercept` | `id`, `event`, payload | Interceptable gate: `tool_call`, `turn_start`, `assistant_message`. A `tool_call` that is cancelled or times out while an interceptor is deciding is refused; the interceptor's own timeout still allows it |
| `panel_key` | `panel_id`, `key`, optional `text` | Keypress while panel is focused |
| `panel_close` | `panel_id` | User dismissed the panel |
| `shutdown` | — | Graceful shutdown request |

### Events & interception

- **Observable events**: `session_start`, `session_opened`, `session_switched`, `session_forked`, `session_compacted`, `turn_start`, `tool_call`, `tool_confirmation_requested`, `assistant_message`, `turn_end`.
- **Interceptable events**:
  - `tool_call`: `block` with `reason` (returned as tool error) or rewrite full JSON args with `modified_args`.
  - `turn_start`: `block` before model call, or inject bounded hidden `context`.
  - `assistant_message`: `block` or rewrite user-visible text with `replace_text` (transcript keeps original).
- **Interactive tools** (`"interactive": true`): no reply timeout; allowed only in the interactive TUI (rejected in print/JSON/RPC/bot/scheduled/subagent runs). Must honor `tool_cancel` and `shutdown`.
- **Deferred tools** (`"deferred": true`): hidden until activated via `tool_result.activate_tools`.

## Minimal example (Python)

```python
#!/usr/bin/env python3
import json, sys

def emit(obj):
    sys.stdout.write(json.dumps(obj) + "\n")
    sys.stdout.flush()

emit({"type": "hello", "protocol_version": 2, "name": "hello-py", "version": "1.0.0", "capabilities": ["commands"]})
for line in sys.stdin:
    msg = json.loads(line)
    if msg["type"] == "hello_ack":
        emit({"type": "register_command", "name": "hellopy", "description": "say hi"})
        emit({"type": "ready"})
    elif msg["type"] == "command_invoked":
        emit({"type": "command_response", "id": msg["id"], "action": "prompt", "prompt": "Say hi in one sentence."})
    elif msg["type"] == "shutdown":
        emit({"type": "shutdown_ack"})
        break
```

## Go SDK (`packages/agent/ext`)

```go
e := ext.New("hello", "1.0.0")
e.Command("hello", "say hi", func(args string) ext.Response {
    return ext.Prompt("Greet me in one short sentence.")
})
e.Tool("weather", "Current weather.", schema, func(args json.RawMessage) ext.ToolResult {
    return ext.TextResult("sunny")
})
e.Run()
```

Additional SDK methods: `OnHello`, `DeferredTool`, `InteractiveTool`, `InterceptToolCall`, `InterceptToolCallX`, `InterceptTurnStart`, `InterceptAssistantMessage`, `SetStatus`, `SetWidget`, `ClearWidget`, `Alert`.

Working examples in `examples/extensions/`: `hello` (Go), `clock` (Node), `weather` (tool), `guard` (interceptor), `todo` (interactive panel), `scratchpad` (TypeScript).

## Security

Extensions run with the user's full filesystem and network permissions—no sandbox. Install only extensions you trust.
