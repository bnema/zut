# Local daemon protocol

UTF-8 NDJSON over a local `AF_UNIX` socket: one JSON object per line, 32 MiB frame limit. Requests carry an opaque string `id` echoed by one `result`, which [parts](#large-results) may precede; notifications have no `id`. Unknown optional fields are ignored.

Current wire protocol version: **4**.

## Connection

Socket path:
- Linux: `$XDG_RUNTIME_DIR/zut/daemon.sock` (fallback `$ZUT_HOME/run/daemon.sock`)
- Windows: `%LOCALAPPDATA%\zut\run\daemon.sock`
- Override: `ZUT_DAEMON_SOCKET`

Directory permissions are `0700`, socket `0600` where supported. Local single-user transport only.

Send `hello` first. Protocol-version mismatch is a hard error (run `zut daemon restart`). Binary-version mismatch warns and continues. `client_kind` is `tui`, `headless`, `cli`, or `bot`.

```json
{"id":"1","type":"hello","protocol_version":4,"client_version":"0.0.0-dev","client_kind":"tui","pid":123}
{"id":"1","type":"result","ok":true,"data":{"protocol_version":4,"daemon_version":"0.0.0-dev"}}
```

## Requests

`create.spec` is `session.CreateSpec` (`cwd`, `env`, `args`, `resume_path`, `fork`, `headless`, optional `jail`, `no_advisor`). Clients capture `cwd`, `env`, and `args` themselves; credentials live in the auth store, never in creation args/env.

| Type | Key fields | Result `data` |
|---|---|---|
| `hello` | `protocol_version`, `client_version`, `client_kind`, `pid` | `{"protocol_version", "daemon_version"}` |
| `create` | `spec` | `session.Info` + optional `pre_output` |
| `attach` | `session`, `after_seq`, `controlling` | `session.Info` |
| `detach` | `session` | omitted |
| `close` | `session`, `reason` | omitted |
| `clear` | `session` | successor `session.Info` |
| `list` | — | `[]session.Info` |
| `tree` | — | `session.Tree` |
| `snapshot` | `session`, `seq_only` | `session.Snapshot` |
| `port` | `session`, `method`, `params` | method return value or omitted |
| `bot_start` | `spec` (`kind:"telegram"`, `cwd`, `env`, `args`) | `BotStatusData` |
| `bot_stop` | `kind` | `BotStatusData` |
| `bot_status` | `kind` | `BotStatusData` |
| `telegram_bridge` | `session`, `on` | `TelegramBridgeData` |
| `daemon_status` | — | `{"pid", "version", "uptime_ms", "sessions"}` |
| `daemon_stop` | `graceful_ms` | omitted |

Error results return `{"id":"...","type":"result","ok":false,"error":"..."}`.

### Large results

A request with `"accept_parts": true` accepts a result of any size. When its `data` exceeds 1 MiB, the daemon sends it as `result_part` frames, then a `result` without `data`:

```json
{"id":"7","type":"result_part","data":"eyJpbmZvIjp7Li4u"}
{"id":"7","type":"result_part","data":"Li4ufX0="}
{"id":"7","type":"result","ok":true}
```

Decode the base64 `data` of each part and join the bytes in order: they are the JSON of the result `data`. Events and other results may arrive between two parts.

Without `accept_parts`, a result over the frame limit fails with `result too large` and the connection stays open.

### Attach, replay, and forks

- `snapshot` returns the state at one `seq`, however long it takes to send. Events published meanwhile have a higher `seq`: attach after the snapshot's `seq` to receive each of them once. With `seq_only`, only `info` and `seq` are filled.
- `attach` replays events strictly after `after_seq` before live delivery. Retention is 8,192 events or 16 MiB. If `after_seq` is outside retention (or ahead of the daemon), `attach` fails with `event sequence too old`; fetch a new `snapshot` and attach after its `seq`.
- A new `controlling: true` attach detaches the previous controller (`detached_by_other`).
- `create` never opens a second session on a transcript: when this daemon already has it open, it fails with `session is already open in this daemon as <id>`; when another process holds its lock, with `session file is open in another daemon`. The TUI sends `list` first and attaches to a session whose `session_path` matches its `resume_path`, unless the launch carries more than session selection.
- Forks pass `fork: {"parent_path", "up_to_message", "hidden", "history_segment"?}` against a registered parent session, inheriting its working directory, args, env, and permissions. `hidden` marks a `/session tree` branch: `/find` groups it with its parent as one session, while other forks are sessions of their own. Combining `fork` and `resume_path` is rejected.

## Port methods

`port` dispatches snake_case session methods with snake_case `params`:

| Method | Params | Result `data` |
|---|---|---|
| `info`, `snapshot`, `sessions_query` | `{}` | `Info` / `Snapshot` / `Tree` |
| `subscribe` | `{"after_seq": 0}` | omitted (starts event stream) |
| `submit` | `{"in": Input}` | omitted |
| `abort`, `compact`, `reload_extensions`, `reload_credentials`, `clear_queued_user` | `{}` | omitted |
| `cancel_queued` | `{"id": "..."}` | omitted |
| `slide_back_queued` | `{}` | `Input` |
| `predict_next_prompt` | `{}` | `{"text": "..."}` |
| `answer_confirmation` | `{"req_id", "decision"}` | omitted |
| `answer_question` | `{"req_id", "answers"}` | omitted |
| `resolve_deferred` | `{"id", "action": "dismiss\|send_to_agent"}` | omitted |
| `set_model` | `{"provider_name", "model"}` | omitted |
| `set_reasoning` | `{"level"}` | omitted |
| `set_fast_mode`, `set_jail` | `{"enabled": true}` | omitted |
| `apply_profile`, `clear_profile` | `{"n": 1}` / `{"slot": 1}` | omitted |
| `assign_profile` | `{"slot", "profile", "activate"}` | omitted |
| `apply_settings` | `{"patch": SettingsPatch}` | omitted |
| `set_advisor` | `{"advisor": {"model"?, "enabled"?}}` | `AdvisorStatus` |
| `set_goal` | `{"command": {"op": "set\|pause\|resume\|clear\|complete", ...}}` | omitted |
| `change_cwd`, `set_title` | `{"path"}` / `{"title"}` | omitted |
| `run_shell` | `{"command"}` (cancellable via `cancel_request`) | `{"output", "is_error", "cancelled"}` |
| `skill_list` | `{}` | `{"cwd", "skills", "pins"}` |
| `toggle_skill_pin` | `{"name", "global"}` | omitted |
| `invoke_extension_command` | `{"name", "args"}` | omitted |
| `extension_panel_input` | `{"ext", "panel_id", "key"}` | omitted |
| `resident_list` | `{"offset", "limit"}` | `{"residents", "total"}` |
| `resident_history` | `{"child_id", "older_cursor", "limit"}` | `{"items", "older_cursor"}` |
| `resident_action` | `{"command": {"op": "stop\|interrupt\|resume", "child_id", "prompt"}}` | omitted |

Notes:
- `submit` with `mode: "auto"` while busy steers human (`user`/`telegram`) input at the next safe boundary; `mode: "queue"` waits for the next turn.
- A message from another session (`inter_session`) joins the running turn at the next model call, or starts a turn when idle. An inactive target (no turn in the last 10 minutes, or none since it was opened) is woken only after the user agrees. If the turn is aborted or fails before taking it, it waits for the next turn. Waiting messages are kept in memory only and are lost if the session closes.
- `tree` groups open sessions by project: all worktrees of a repository, or a directory outside any repository. A session is listed under the project of its working directory and under each project that it or its sub-agents wrote to in the last two hours; a directory outside any repository is listed only for a session without such writes. A file system that does not answer in time is described by what was last read from it. `work` and `resident_work` (by sub-agent ID) hold `branches`, and `conflicts` when a session asks for its own view.
- `run_shell` executes `!command` in the daemon under the session's cwd, env, and bash/jail policy (600s timeout, 64 KiB output cap). Send `{"type":"cancel_request","request_id":"..."}` to cancel.

## Notifications and event kinds

Server-to-client notifications:

```json
{"type":"event","session":"s1","seq":42,"kind":"title","data":{"title":"task"}}
{"type":"detached_by_other","session":"s1"}
{"type":"closed","session":"s1","successor":"s2","reason":"cleared"}
```

Event `kind` values:

| Kind | Payload (`data` / `agent`) |
|---|---|
| `agent` | `core.AgentEvent` in `agent` (lossless codec; mirrors `docs/rpc.md`) |
| `shell_output` | `chunk` |
| `info` | `info` (`session.Info`) |
| `queue` | `queue` |
| `pending`, `pending_resolved` | `pending` / `id`, `outcome` |
| `deferred` | `deferred` |
| `note` | `note` (`level`, `text`) |
| `ext_chrome`, `ext_panel`, `ext_alert`, `ext_display`, `ext_insert` | extension UI updates |
| `plan` | `plan` (`core.PlanUpdate`) |
| `goal` | `goal`, `status`, optional `history` |
| `title` | `title` (empty clears) |
| `compaction` | `phase` (`start\|done\|failed`), `summary` |
| `messages_replaced` | refetch `snapshot` |
| `attach` | `state` (`attached\|detached`), `reason` |
| `closed` | `reason`, optional `successor` |

### Live nested calls

Live tools in a `snapshot` may carry `started_at` and these optional `codemode` fields:

| Field | Content |
|---|---|
| `calls` | Last 8 calls: `id`, `name`, `args_summary`, `done`, `is_error`, `denied`, `summary`, `started_at`, `step` |
| `calls[].step` | Finished call: `name`, `target`, `dir`, `is_error`, `denied`, `duration_ms`, `exit_code`, `files`, `added`, `removed`, `output` (bounded end, failed calls only) |
| `calls_total`, `calls_running`, `calls_errors`, `calls_denied`, `calls_earlier` | Counters over all calls (`calls_errors` excludes denials) |
| `calls_active` | IDs of all running calls, including those outside `calls` |

`args_summary` and `summary` are capped at 200 bytes. `args` and `nested` are legacy fields.

In agent events, `nested_tool_started` may carry `Target`, `nested_tool_result` a `Step` with its bounded `diff`, and a finished tool result an `Activity` (retained steps, change totals, stop reason). Peers must tolerate their absence. None of these fields reach the model.

Detached confirmation and question requests are denied and recorded as deferred items. On daemon start, the session registry starts empty; prior transcripts remain resumable from disk.
