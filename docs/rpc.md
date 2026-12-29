# zut RPC

`zut rpc` bridges a daemon session to newline-delimited JSON on stdin/stdout for out-of-process embedding from any language. For in-process Go embedding, use `packages/agent/sdk`.

## Quick start

```bash
( echo '{"id":"1","type":"prompt","message":"hello"}'; sleep 5 ) \
  | zut rpc --provider anthropic
```

## Process model & flags

- One `zut rpc` process owns one daemon session (one cwd, one model). Spawn multiple processes for multiple workspaces.
- At most one `prompt` or `compact` runs at a time; additional requests queue. `abort` cancels immediately.
- Closing stdin exits after in-flight work completes. The daemon session closes on exit unless `--keep-session` is passed.
- Accepts standard CLI flags (`--provider`, `--model`, `--cwd`, `--api-key`, `--base-url`, `--system-prompt`, `--append-system-prompt`, `--reasoning`, `--max-steps`, `--no-tools`, `--tools`, `--no-context-files`, `--no-session`, `--keep-session`). `--no-yolo` is ignored with a stderr warning.
- A model that zut does not list for the provider is sent as is, with a `warning: ...` line on stderr for each session (again after `clear`); no frame reports it.

## Authentication

When `ZUTCORE_RPC_TOKEN` is set, the first stdin line must be a matching `hello` frame; otherwise `zut rpc` returns `success: false` and exits. Without `ZUTCORE_RPC_TOKEN`, `hello` is optional (required only if you want buffered `ext_alert` events flushed).

## Wire format

One JSON object per line (`\n`-delimited).

| Frame | Direction | Correlation |
|---|---|---|
| command (`prompt`, `abort`, ...) | client → server | optional `id` |
| `{"type":"response","id":...,"command":...,"success":bool,"data":...}` | server → client | echoes `id` |
| event (`text_delta`, `tool_call`, ..., `done`) | server → client | none |

## Commands

| `type` | Fields | Response `data` |
|---|---|---|
| `hello` | optional `token` | `{"protocol_version":1,"version":"...","provider":"...","model":"..."}` |
| `prompt` | `message`, optional `images` (`[{"mime_type","data"}]`) | `{"started":true}` (followed by events until `done`) |
| `abort` | — | omitted |
| `compact` | — | starts compaction; ends with `compact_done` + `done` |
| `get_state` | — | `{"provider","model","cwd","message_count","busy","usage"}` |
| `get_messages` | — | `{"messages":[...]}` |
| `clear` | — | omitted (moves to a fresh session) |
| `set_model` | `model` (same provider) | omitted |
| `set_reasoning` | `reasoning` (`off\|minimum\|low\|medium\|high\|xhigh\|max`) | omitted |
| `get_models` | — | `{"models":[{"id","provider","context_window","max_output","reasoning"}]}` |
| `ping` | — | `{"pong":true}` |

## Events

| `type` | Fields | Meaning |
|---|---|---|
| `turn_start` | `step` | Model-loop iteration started |
| `request_started` | `provider`, `model`, `scope`, `attempt`, `max_attempts` | Provider or agent request attempt started |
| `retry_scheduled` | `scope`, `attempt`, `max_attempts`, `delay_ms`, optional `reason` | Retry scheduled |
| `cache_diagnostics` | `eligible`, `mode`, `transport`, `continuation` | Sanitized cache-routing state |
| `user_message` | `content`, `time`, optional `advisor_note`, optional `session_message` (`id`, `title`, `cwd` of the sending session) | Prompt, advisor note or message from another session added to transcript |
| `assistant_start` | — | Provider stream opened |
| `text_delta` | `delta` | Partial assistant text |
| `tool_use_start` / `tool_use_args` / `tool_use_end` | `id`, `name` / `delta` | Streaming tool-call arguments |
| `tool_call` | `id`, `name`, `args` | Proposed tool call |
| `tool_execution_started` | `id`, `name` | Guards passed; tool starting |
| `tool_progress` | `id`, `text` | Progress line from running tool |
| `tool_result` | `id`, `is_error`, `content` | Tool finished |
| `server_tool` | `id`, `name`, `phase`, optional `text`, `error_code`, `redacted` | Provider-executed tool (e.g. native advisor) |
| `nested_tool_started` / `nested_tool_result` | `id`, `parent_id`, `name`, ... | Experimental `codemode` nested calls |
| `plan_update` | optional `id`, `explanation`, `plan`, optional `changed` | Built-in `plan` checklist updated |
| `assistant_message` | `content`, `time` | Final assistant message for the turn |
| `usage` | `input`, `output`, `reasoning`, `cache_read`, `cache_write`, `cache_measured_prompt`, `cache_measured_read`, `cost_usd`, `cumulative`, optional `external` | Token/cost accounting |
| `turn_end` | `stop` (`end\|continue\|tool_use\|length\|error\|aborted`), optional `error` | Model call finished |
| `turn_recovery` | `reason` (`missing_answer\|commentary_only`), `attempt` | One-shot empty-turn continuation |
| `compact_done` | `summary` | Compaction completed |
| `error` | `message` | Non-fatal error |
| `done` | — | Prompt or compact finished |
| `ext_alert` | `extension`, `kind`, optional `reason` | Extension alert |
| `ext_widget` / `ext_widget_clear` / `ext_chrome_clear` | `extension`, ... | Extension chrome updates |

Read-only tool calls can overlap: match events by `id` and `parent_id`, not by the latest start. `tool_result` and the `nested_tool_result` events of one parallel group arrive in request order.

Events omit the display metadata of `codemode` calls (step details and saved activity). Live tool snapshots belong to the [daemon protocol](daemon-protocol.md#live-nested-calls).

## Message shape

Used in `get_messages`, `user_message`, and `assistant_message`:

```json
{"role": "user", "content": [<block>...], "time": "2026-04-19T11:30:00Z"}
```

Content blocks:

```json
{"type": "text", "text": "..."}
{"type": "image", "mime_type": "image/png", "bytes": 12345}
{"type": "tool_call", "id": "toolu_xyz", "name": "read", "args": {"path": "..."}}
{"type": "tool_result", "call_id": "toolu_xyz", "is_error": false, "content": [<block>...]}
{"type": "server_tool", "kind": "advisor_tool_result", "id": "srvtoolu_xyz", "name": "advisor", "redacted": true}
```

Images report byte size rather than base64 in transcript dumps.

## Reference clients & versioning

- Examples: `examples/rpc/{shell,python,node,go}`.
- `protocol_version` in `hello` is the RPC schema major version (independent of [daemon-protocol.md](daemon-protocol.md)). Within a major version, new event types and optional fields may be added; ignore unknown fields.
