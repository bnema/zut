# zut RPC

`zut rpc` runs the agent runtime as a subprocess that speaks newline-delimited JSON on stdin and stdout. Use it from any language that can spawn a process and read/write its pipes — Go, TypeScript, Python, Rust, shell, anything.

For a Go program embedding the runtime in-process, use the `packages/agent/sdk` SDK instead. The wire format below mirrors the SDK's types one-for-one so consumers can share parsing code.

## Quick start

```bash
# spawn zut rpc; talk to it from a shell
( echo '{"id":"1","type":"prompt","message":"hello"}'; sleep 5 ) \
  | zut rpc --provider anthropic
```

You'll see one JSON object per line on stdout: a response acknowledging the prompt, a stream of events (`text_delta`, `tool_call`, `tool_result`, `usage`), then `done`.

## Process model

- `zut rpc` is a client of the local zut daemon (started automatically if needed). The agent runs in one daemon session; the `zut rpc` process bridges this protocol to it.
- One `zut rpc` process serves **one cwd, one model, one session**.
- For multiple projects, spawn multiple processes.
- Concurrency: at most one prompt or compact in flight at a time. A second one queues until the first finishes; aborting fires immediately.
- The process exits when stdin closes, after in-flight work finishes. Ctrl+C aborts the running turn. On exit the daemon session is closed unless `--keep-session` is passed; a kept session stays in `zut ls` and can be reattached with `zut attach`.
- `clear` moves the bridge to a fresh successor session transparently.

## Flags

`zut rpc` accepts the same flags as the other modes: `--provider`, `--model`, `--cwd`, `--api-key`, `--base-url`, `--system-prompt`, `--append-system-prompt`, `--reasoning`, `--max-steps`, `--no-tools`, `--tools`, `--no-context-files`, `--no-session`, `--keep-session`. `--no-yolo` has no effect (warning on stderr).

RPC agents use the same resolved system-prompt policy as other modes. A custom `--system-prompt` replaces the built-in identity and docs guidance, while shared harness guidance and append addenda remain present. Shared guidance asks agents to verify changes with checks appropriate to their scope and report which checks ran and what remains unverified.

## Auth

If the environment variable `ZUTCORE_RPC_TOKEN` is set on the spawned process, the first line on stdin **must** be a `hello` command containing the matching token:

```json
{"id":"0","type":"hello","token":"shared-secret"}
```

If absent or wrong, the response carries `success:false` and the process exits. Without `ZUTCORE_RPC_TOKEN` set, no auth is required (the spawning process is implicitly trusted; if it can spawn `zut` it can also read your `auth.json` directly).

## Wire format

Every line in either direction is one JSON object terminated by `\n`. Object boundaries follow newline boundaries — no multi-line JSON.

### Frame types

| `type` | Direction | Description |
|---|---|---|
| any command (`prompt`, `abort`, ...) | client → server | Request |
| `response` | server → client | Reply to one command, correlated by `id` |
| any event (`text_delta`, `tool_call`, ...) | server → client | Stream notification (no `id`) |

## Commands

All commands share an optional `id` field; if present, the matching `response` echoes it. Use `id` to correlate replies with requests, especially when several requests are in flight.

### `hello`

```json
{"id":"0","type":"hello","token":"shared-secret"}
```

Response:

```json
{"type":"response","id":"0","command":"hello","success":true,
 "data":{"protocol_version":1,"version":"0.0.4","provider":"anthropic","model":"claude-opus-4-5"}}
```

Required as the first message when `ZUTCORE_RPC_TOKEN` is set; optional otherwise.
Extension alerts (`ext_alert`) are held until a successful `hello`, including
when no token is configured. Clients that want alerts must send `hello`.
The bridge buffers up to 64 alerts, dropping the oldest on overflow, and
flushes them in arrival order after the successful `hello` response. Failed
authentication does not release buffered alerts. Subsequent alerts are sent
immediately.

### `prompt`

```json
{"id":"1","type":"prompt","message":"fix the failing test","images":[]}
```

Optional `images` is `[{"mime_type":"image/png","data":"<base64>"}]`.

Response is immediate (the turn is starting):

```json
{"type":"response","id":"1","command":"prompt","success":true,"data":{"started":true}}
```

Then a stream of event objects (see below) until the turn ends with `{"type":"done"}`.

### `abort`

Cancel the active prompt or compact.

```json
{"id":"2","type":"abort"}
```

Response: `{"type":"response","id":"2","command":"abort","success":true}`.

If the turn was streaming, the next events you see will be a `turn_end` with `stop:"aborted"` then `done`.

### `compact`

Summarise the current transcript into one synthetic user message. Same lifecycle as `prompt` (immediate response, then events).

```json
{"id":"3","type":"compact"}
```

Final event: `{"type":"compact_done","summary":"<text>"}`.

### `get_state`

Snapshot of the runtime.

```json
{"id":"4","type":"get_state"}
```

Response data:

```json
{
  "provider": "anthropic",
  "model": "claude-opus-4-5",
  "cwd": "/path/to/zut",
  "message_count": 12,
  "busy": false,
  "usage": {"input": 1234, "output": 567, "reasoning": 123, "cache_read": 890, "cache_write": 0, "cache_measured_prompt": 1234, "cache_measured_read": 890, "cost_usd": 0.0123}
}
```

### `get_messages`

Full transcript.

```json
{"id":"5","type":"get_messages"}
```

Response data: `{"messages": [<message>, ...]}`. See **message shape** below.

### `clear`

Drop the entire transcript. Equivalent to the `/clear` slash command.

```json
{"id":"6","type":"clear"}
```

### `set_model`

Switch model within the same provider.

```json
{"id":"7","type":"set_model","model":"claude-sonnet-4-5"}
```

Cross-provider swaps require relaunching `zut rpc` with the new `--provider`.

### `set_reasoning`

Set the reasoning level for subsequent prompts without restarting the process. Accepted values are `off`, `minimum`, `low`, `medium`, `high`, `xhigh`, and `max`.

```json
{"id":"8","type":"set_reasoning","reasoning":"max"}
```

The `max` tier is sent natively to supported models and clamped for other backends.

### `get_models`

List models known for the current provider.

```json
{"id":"8","type":"get_models"}
```

Response data: `{"models":[{"id":"...","provider":"...","context_window":200000,"max_output":8192,"reasoning":true}, ...]}`.

### `ping`

Health check.

```json
{"id":"9","type":"ping"}
```

Response: `{"type":"response","id":"9","command":"ping","success":true,"data":{"pong":true}}`.

## Events

Stream notifications during a `prompt` or `compact`. None carry an `id`.

| `type` | Fields | Meaning |
|---|---|---|
| `turn_start` | `step` | Beginning of one model call (max-steps loop iteration) |
| `request_started` | `provider`, `model`, `scope`, `attempt`, `max_attempts` | A provider (`scope=provider`) or agent (`scope=agent`) request attempt started |
| `cache_diagnostics` | `eligible`, `mode`, `transport`, `continuation` | Sanitized cache-routing state. `eligible` is a conservative local prompt-length estimate; it never includes prompts, IDs, request bodies, or credentials |
| `retry_scheduled` | `scope`, `attempt`, `max_attempts`, `delay_ms`, optional `reason` | The upcoming attempt is scheduled; `delay_ms` is a non-negative integer and is `0` for immediate retries. `reason` is a human-readable string such as `idle timeout (n/N)` for stream idle-timeout retries |
| `user_message` | `content`, `time`, optional `advisor_note` | The submitted prompt as it was added to the transcript. `advisor_note: true` marks a note from the passive advisor rather than user input |
| `assistant_start` | (none) | Provider connection opened; waiting for assistant streaming |
| `text_delta` | `delta` | Partial assistant text. Concatenate to build the full reply |
| `tool_use_start` | `id`, `name` | Provider started streaming a tool call |
| `tool_use_args` | `id`, `delta` | Partial tool-call argument JSON |
| `tool_use_end` | `id` | Provider completed the tool-call argument stream |
| `tool_call` | `id`, `name`, `args` | The model proposed a tool call |
| `server_tool` | `id`, `name`, `phase`, optional `text`, `error_code`, `redacted` | A provider-executed tool (for example Anthropic's native `advisor`) started (`phase=start`) or returned (`phase=result`). `text` is plaintext advice when the provider exposes it; `redacted: true` means the advice is encrypted. zut never executes these tools |
| `tool_execution_started` | `id`, `name` | Guard and confirmation checks passed; the tool is about to execute |
| `nested_tool_started` | `id`, `parent_id`, `name`, `args` | Experimental event emitted by `codemode` for a nested tool call. Emitted only when execution starts; `args` contains normalized execution arguments after guard rewrites. Nested calls never appear in the transcript; consumers may ignore these events. |
| `nested_tool_result` | `id`, `parent_id`, `name`, `is_error`, `denied`, optional `summary` | Experimental event emitted by `codemode` once per nested invocation, including calls denied before execution (which have no started event). `summary` concatenates text content, truncated to 200 bytes at a UTF-8 rune boundary; omitted when empty. Nested calls never appear in the transcript; consumers may ignore these events. |
| `tool_progress` | `id`, `text` | Optional progress line from the tool while it runs |
| `plan_update` | optional `id`, nullable `explanation`, `plan`, optional `changed` | The built-in `plan` tool changed the session checklist. Each plan item has `step` and `status`; `plan` is always the full checklist. `changed` lists the 0-based indices an `add` or `update` touched, so a host can show only those steps; it is omitted for `set`, `remove`, and `clear`. `id` is the tool-call id that produced the update; it is omitted when empty. |
| `tool_result` | `id`, `is_error`, `content` | Tool finished |
| `assistant_message` | `content`, `time` | Final assistant message after the model turn ends |
| `usage` | `input`, `output`, `reasoning`, `cache_read`, `cache_write`, `cache_measured_prompt`, `cache_measured_read`, `cost_usd`, `cumulative`, optional `external` | Per-turn + cumulative tokens / cost. Cache ratios use only the measured cache fields; `reasoning` is null when unavailable. `external` is true when a tool such as the advisor spent the tokens: they count toward cost, not context size. |
| `turn_end` | `stop`, optional `error` | One model call finished. `stop` is `end`, `continue`, `tool_use`, `length`, `error`, or `aborted`. `continue` ends one inference, not the logical task: the agent issues another model call in the same turn |
| `turn_recovery` | `reason`, `attempt` | The turn ended without a final answer, so the agent appended one bounded continuation. `reason` is `missing_answer` or `commentary_only`; `attempt` is always 1 |
| `done` | (none) | The whole prompt/compact completed (success or error) |
| `error` | `message` | Non-fatal error message |
| `compact_done` | `summary` | Compaction finished, summary text included |
| `ext_alert` | `extension`, `kind`, optional `reason` | An extension requested a host alert; RPC clients can map it to their own notification UI. |
| `ext_widget` | `extension`, `id`, `position`, `title`, `lines` | Persistent extension widget update. Interactive zut renders widgets above the input; RPC clients choose their own layout. |
| `ext_widget_clear` | `extension`, `id` | Remove one persistent extension widget. |
| `ext_chrome_clear` | `extension` | The extension exited; discard all persistent status/widget chrome owned by it. |

A `compact` request emits request-lifecycle, `assistant_start`, and summary
`text_delta` events before `compact_done`. It does not emit model-loop turn or
tool events.

## Message shape

Used by `get_messages` and inside `user_message` / `assistant_message` events.

```json
{
  "role": "user",
  "content": [<content_block>...],
  "time": "2026-04-19T11:30:00Z"
}
```

### Content block types

```json
{"type": "text", "text": "..."}
{"type": "image", "mime_type": "image/png", "bytes": 12345}
{"type": "tool_call", "id": "toolu_xyz", "name": "read", "args": {"path": "..."}}
{"type": "tool_result", "call_id": "toolu_xyz", "is_error": false, "content": [<content_block>...]}
{"type": "server_tool", "kind": "advisor_tool_result", "id": "srvtoolu_xyz", "name": "advisor", "redacted": true}
```

A `server_tool` block records a provider-executed tool. `kind` is `server_tool_use` or `advisor_tool_result`; results may carry `advisor_text` (plaintext advice), `redacted`, or `error_code`. The provider's opaque payload is never included.

Image bytes are reported as a count rather than embedded base64 to keep transcript dumps small. Tool results may nest text and image blocks.

## Reference clients

See `examples/rpc/` for working implementations in:

- `shell` — `bash` + `jq` one-liner
- `python` — `subprocess.Popen` + `json.loads` per line
- `node` — `child_process.spawn` + `readline`
- `go` — direct subprocess wrapper (the `packages/agent/sdk` SDK is the in-process Go API)

## Versioning

The separate [local daemon protocol](daemon-protocol.md) is version 2; its version is not the RPC `hello` schema version shown above.

The `protocol_version` field in the `hello` response is the major version of this schema. Backwards-incompatible changes bump it. Within a major version the schema only grows: new events, commands, and optional event fields may appear — such as the `id` field on `plan_update` — so consumers must ignore fields they do not recognize.

Live tool snapshots may additionally include `calls`, an optional array of at
most eight recent nested-call display records: `id`, `name`, optional
`args_summary`, legacy `args`, `done`, `is_error`, `denied`, and `summary`.
Optional `started_at` times a call, and optional `step` describes a finished one:
`name`, `target`, `is_error`, `denied`, `duration_ms`, `exit_code`, `added`,
`removed`, and the bounded end of a failed call's `output`. A live tool may also
carry `started_at`.
New snapshots omit raw `args`; `args_summary` and `summary` are capped at 200
bytes at a UTF-8 boundary. Started calls have `done: false`; results update the
same ID while it remains in the tail. Denied-before-start calls may have no args.
Optional `calls_total`, `calls_running`, `calls_errors` (excluding denials),
`calls_denied`, and `calls_earlier` counters describe all calls, including those
outside the tail. Optional `calls_active` lists running IDs, including those no
longer in the tail, so clients can correlate later results after reconnecting.
The legacy `nested` strings remain available as a bounded eight-entry tail.
Neither field changes model-visible tool results.
