# Local daemon protocol (version 2)

The protocol uses UTF-8 NDJSON over a local AF_UNIX socket: one JSON object
per line, no pretty-printing. Each request has an opaque string `id`; exactly
one `result` echoes it. Notifications have no `id`. Unknown optional fields
are ignored. Frame size is limited to 32 MiB by the transport implementation.

## Connection and versions

Socket: Linux `$XDG_RUNTIME_DIR/zut/daemon.sock`, falling back to
`$ZUT_HOME/run/daemon.sock`; Windows `%LOCALAPPDATA%\zut\run\daemon.sock`.
`ZUT_DAEMON_SOCKET` overrides it. Directory permissions are 0700, socket 0600
where supported. There is no remote transport or multi-user access.

Send `hello` first. A protocol-version mismatch is a hard error. A binary
version mismatch prints `daemon is running zut <v>; run "zut daemon restart"`
and continues. `client_kind` is `tui`, `headless`, `cli`, or `bot`.

```json
{"id":"1","type":"hello","protocol_version":4,"client_version":"0.0.0-dev","client_kind":"tui","pid":123}
{"id":"1","type":"result","ok":true,"data":{"protocol_version":4,"daemon_version":"0.0.0-dev"}}
```

## Requests

The examples show the exact frame layout. Session IDs and titles below are
synthetic. `create.spec` is `session.CreateSpec`; `env` and `args` are captured
by the creating client, never inherited from daemon process cwd/environment.
Credentials are shared through the auth store, not sent through this protocol;
clients must not place credential values in creation args or env.

```json
{"id":"2","type":"create","spec":{"cwd":"/workspace","env":[],"args":[],"resume_path":"","fork":null,"headless":false}}
{"id":"3","type":"attach","session":"s1","after_seq":0,"controlling":true}
{"id":"4","type":"detach","session":"s1"}
{"id":"5","type":"close","session":"s1","reason":"user_exit"}
{"id":"6","type":"clear","session":"s1"}
{"id":"7","type":"list"}
{"id":"8","type":"tree"}
{"id":"9","type":"snapshot","session":"s1"}
{"id":"10","type":"port","session":"s1","method":"submit","params":{"in":{"text":"hello","images":[],"mode":"auto","origin":"user","from":null}}}
{"id":"11","type":"daemon_stop","graceful_ms":2000}
{"id":"12","type":"daemon_status"}
```

A fork uses `"fork":{"parent_path":"/sessions/parent.jsonl","up_to_message":3,"hidden":false}`.
`up_to_message` counts message rows copied, matching `core.BranchSession` and
`BranchSessionHidden`, not a zero-based message index. Root/cwd/version come
from creation and assembly dependencies. Forks require a registered parent and
inherit its working directory, arguments, environment and zutfile permissions;
client overrides are replaced. The daemon binds `parent_path` to the matched
registered transcript path before assembly. Unknown parents fail with
`parent session not found`.

For historical tree branching, send `fork.history_segment` (a zero-based
segment index from the parent's history) together with `up_to_message` and
`hidden: true`. Omit `history_segment` for ordinary effective-transcript forks.
The daemon/assembly reads and materializes the selection from the validated
registered parent's transcript with inherited policy. Out-of-range segments
or message boundaries are rejected. No client-supplied branch is resumed:
combining `fork` and `resume_path` is rejected with `invalid fork request`.
The registry retains the resolved parent path at registration, and fork reads
check the opened file with `os.SameFile` against its identity at lookup.
This is not full inode pinning against a same-uid local attacker.

`attach` replays events strictly after `after_seq` before live delivery.
A sequence outside retention fails with `event sequence too old`; an
`after_seq` ahead of the daemon's current sequence (for example after a daemon
restart) counts as too old; fetch a
snapshot and attach after its `seq`. Retention is 8192 events or 16 MiB,
whichever limit is reached first. A new controlling attach detaches the old
controller. Non-controlling subscribers do not take control.

## Results

```json
{"id":"4","type":"result","ok":true}
{"id":"3","type":"result","ok":false,"error":"event sequence too old"}
{"id":"12","type":"result","ok":true,"data":{"pid":123,"version":"0.0.0-dev","uptime_ms":1000,"sessions":1}}
```

`error` and `data` are optional. Errors are diagnostic strings, never serialized
Go error objects. Result data contracts:

| Request | Successful `data` |
| --- | --- |
| hello | `HelloData`: `protocol_version`, `daemon_version` |
| create | `CreateData`: the `session.Info` fields for the new session, plus optional `pre_output` (zutfile `entry.pre` shell output: up to 64 KiB of captured output plus a truncation marker, shown once by the creating client; omitted when empty or by older daemons) |
| attach | `session.Info` for the attached session |
| detach, close, daemon_stop | omitted |
| clear | `session.Info` for the successor |
| list | array of `session.Info` |
| tree | `session.Tree` (`workspaces` → `repo_root`, `sessions` → `info`, `residents`) |
| snapshot | `session.Snapshot` |
| port | method return value, or omitted for error-only methods |
| daemon_status | `DaemonStatusData`: `pid`, `version`, `uptime_ms`, `sessions` |

## Port dispatch

Method names are snake_case. `params` is an object keyed by the Go argument
names below (snake_case); context is transport-owned and never serialized.
Payload fields use the snake_case JSON tags in `session`.
`Input.host_event` is an optional boolean (default false); the turn cluster queues
it as `core.QueuedMessage.HostEvent`. Other input fields are `text`, `images`,
`mode`, `origin`, `from`, and optional `hidden` (provider messages carrying Meta,
appended before the prompt by the turn cluster). `Input.no_skill_pins` is an
optional boolean (default false): clients set it on generated prompts (for
example `/study` or extension prompt actions) so they never consume the pinned
skills armed for the conversation's first genuine user prompt.
`ExtInsertEvent.submit` is optional (default false);
when true, the attached client executes the inserted input rather than only
inserting it into the editor.

`Info` can also report the following optional fields (older daemons omit them):

- `jailed`: the live tool sandbox lock state. `false` means unlocked;
  omission means unknown. `set_jail` changes the current session only, not
  the `jail_by_default` setting for new sessions. Applying
  `jail_by_default` through `apply_settings` persists the default and also
  sets the current session's lock to the same value.
- `no_yolo`: the session was launched with `--no-yolo`.
- `sessions_disabled`: the session was launched with `--no-session`, so no
  session file is persisted.
- `auth_method`: the credential method classification (`oauth` or `apikey`
  when known), never credentials. It can change after a model switch or
  credential reload.
- `extension_commands`: the slash commands registered by the session's
  extensions, each `{"name":"cmd","description":"..."}` (bare name, no
  leading slash). Filled when the session is built and republished in an
  `info` event after `reload_extensions`; omitted when none are registered.
  Clients complete and route these names through `invoke_extension_command`;
  when the field is absent (older daemons) a client may still try the RPC
  and report its error.

`Info.advisor` is the persisted advisor configuration: `enabled`, `model`
(canonical `provider/model[:reasoning]`, omitted when unset), and `mode`
(`auto` or `client`). Older daemons omit it. `set_advisor` takes
`{"advisor":{"model":"provider/model:reasoning"}}` (which also enables the
advisor) or `{"advisor":{"enabled":false}}`, validates the model and its
credential, persists the change, refreshes the session tools, and returns the
resulting status. Enabling without a configured model fails.
`Info.advisor.effective` is the advisor path in use, `native` or `client`; it
is omitted until the session builds its agent, or when no advisor applies.

`CreateSpec.no_advisor` (create and fork) disables the advisor for that
session; `/btw` side chats set it, and forks inherit it.

`CreateSpec.jail` (optional boolean) sets the new session's live sandbox
lock: `true` locks, `false` unlocks, omitted keeps the `jail_by_default`
setting. Successors keep the live state of the session they replace: the
daemon sets it from the predecessor's `Info.jailed` on `clear` and on every
fork (ignoring any client value, like the rest of the fork's launch policy),
falling back to the predecessor's own creation value when `jailed` is
unknown. Clients resuming a file from a picker pass the current session's
`jailed` when known. Older daemons ignore the field.

`Info.profiles` lists the nine model profile slots as `QuickModelShortcut`
objects (`provider`, `model`, optional `reasoning` and `fast_mode`, matching
config.json); an entry with empty `provider` and `model` is unassigned. Older
daemons omit it. `Info.active_profile` is this session's active slot (1-9),
omitted when none. While a slot is active, model, reasoning, and fast-mode
changes are saved into it. `assign_profile` and `clear_profile` may run during
a turn unless they switch the model; `apply_profile` on an unassigned slot fails
with `model profile empty`.

`Info.skill_pins` lists the pinned skills armed for the next genuine user
prompt of a fresh conversation: `pending` (`name`, optional `project` and
`global` scope flags) and optional `warnings` (unavailable pins, or a pin
preference load failure). It is omitted when nothing is pending, after the
pins were included in a prompt, and by older daemons. Pins arm on fresh
sessions (including `/clear` successors) and, in interactive sessions, again
after `change_cwd`; they are folded into the first `user` (or interactive
`telegram`) input without `no_skill_pins` when its turn starts, so queued
input stays raw. While pins are pending a busy `auto` submission waits for the
next turn instead of steering. `toggle_skill_pin` may run during a turn and
refreshes `skill_pins`.

`Info.run` stays `running` while resident sub-agents run, even after the main
turn ends. In that state `Info.activity.kind` is `waiting_residents` and
`activity.since` is the start of the wait; it stays fixed until the wait ends.
Clients should tolerate activity kinds they do not recognize.

| Method | Params | Successful data |
| --- | --- | --- |
| info | `{}` | Info |
| snapshot | `{}` | Snapshot |
| subscribe | `{"after_seq":0}` | omitted; subsequent event notifications |
| submit | `{"in":Input}` | omitted |
| abort, compact, reload_extensions, reload_credentials | `{}` | omitted |
| cancel_queued | `{"id":"q1"}` | omitted |
| slide_back_queued | `{}` | Input |
| clear_queued_user | `{}` | omitted; drops queued user input, keeps host events, publishes `queue` (older daemons reply `unsupported port method`) |
| predict_next_prompt | `{}` | `{"text":"..."}`; the likely next user message from a side request that reuses the cached prompt prefix. `text` is empty when the session is headless or not idle (turn, queue, pending request, compaction, or running residents) or the model has no confident guess. Client cancellation does not reach the daemon; the daemon stops the request after 20s, on a newer prediction, input, a turn or compaction start, or session close. Publishes no events and records no usage. Requires control (older daemons reply `unsupported port method`) |
| answer_confirmation | `{"req_id":"r1","decision":ConfirmDecision}` | omitted |
| answer_question | `{"req_id":"r1","answers":[QuestionAnswer]}` | omitted |
| resolve_deferred | `{"id":"d1","action":"dismiss"}` | omitted |
| set_model | `{"provider_name":"provider","model":"model"}` | omitted |
| set_reasoning | `{"level":"high"}` | omitted |
| set_fast_mode, set_jail | `{"enabled":true}` | omitted |
| apply_profile | `{"n":1}` | omitted |
| assign_profile | `{"slot":1,"profile":{"provider":"openai","model":"gpt-5","reasoning":"high","fast_mode":true},"activate":true}` | omitted |
| clear_profile | `{"slot":1}` | omitted |
| apply_settings | `{"patch":SettingsPatch}` | omitted |
| set_advisor | `{"advisor":{"model":"provider/model:reasoning","enabled":true}}` (fields optional) | AdvisorStatus (older daemons reply `unsupported port method`) |
| set_goal | `{"command":{"op":"set","objective":"task"}}` | omitted |
| change_cwd | `{"path":"/workspace"}` | omitted |
| set_title | `{"title":"task"}` | omitted |
| run_shell | `{"command":"ls"}` | ShellResult: `output`, `is_error`, `cancelled` |
| toggle_skill_pin | `{"name":"skill","global":false}` | omitted |
| invoke_extension_command | `{"name":"command","args":"text"}` | omitted |
| extension_panel_input | `{"ext":"extension","panel_id":"panel","key":{"type":"panel_key","panel_id":"panel","key":"enter","text":""}}` | omitted |
| resident_list | `{"offset":0,"limit":20}` (optional fields) | `{"residents":[ResidentSnapshot],"total":1}` |
| resident_history | `{"child_id":"child","older_cursor":"","limit":200}` | `{"items":[ResidentHistoryItem],"older_cursor":"next"}` |
| resident_action | `{"command":{"op":"stop","child_id":"child","prompt":""}}` | omitted |
| sessions_query | `{}` | Tree |
| skill_list | `{}` | `{"cwd":"/workspace","skills":[SkillEntry],"pins":{}}` (SkillEntry: `name`, optional `aliases`, `description`, `body`, `path`, `source`, `disable_model_invocation`); the user-visible skills (built-ins excluded) and the session cwd's pin preferences, read-only and allowed during a turn and for non-controlling clients. `body` is the skill's markdown, used to view a skill and expand `/skill:<name>`. `cwd` identifies the workspace used for both skills and pins; clients discard a reply whose `cwd` is not the session's current one. Empty `global`, `project`, and `warnings` fields are omitted. A pin load failure leaves `pins` empty and adds a warning (older daemons reply `unsupported port method`) |

A reply that exceeds the frame size limit returns `result too large` without
closing the connection. This can happen when `skill_list` contains many full
skill bodies.

When `change_cwd` opens a new transcript, the daemon moves its file lock and
live fork-parent lookup to the new `Info.SessionPath`. The previous transcript
is no longer registered as a live fork parent. If the new lock cannot be
taken, the directory change still applies and the reply is an error containing
`directory changed, but lock session file`. The new transcript starts
untitled and without a checklist: the session publishes an empty `title` and
`plan` before `messages_replaced`.

Busy `submit` calls with `mode: "auto"` steer human (`user` or `telegram`)
input into the active turn at the next safe model/tool boundary. Hidden context,
compaction, and an unavailable agent fall back to waiting for a turn. When an
auto-compaction or a model rescue then resumes work, waiting input that is
eligible to steer joins the resumed turn at its first safe boundary instead of
waiting for it to end; a manual
`compact` starts no turn, so its waiting input runs as the next one. Host-origin
`auto` submissions retain their existing queue behavior; `mode: "queue"` explicitly
waits for a subsequent turn. The Telegram bot uses `queue` to preserve one reply
per submission, including when a user-origin turn is active. Pending steering appears in snapshots and `queue`
events until injection. These core-owned items have an empty controller queue ID;
use `slide_back_queued` to recall user input, not `cancel_queued`. An accepted
message left unread at successful turn completion starts a continuation.

Types from `core`, `tools`, and `provider` retain their existing JSON field
spelling; the lossless codecs preserve interface-valued content. The panel key
is the existing `extproto.PanelKeyFromHost` (no additional key type).
Agent `turn_end` and `error` typed values may include optional `Canceled: true`;
new clients restore `context.Canceled` identity while retaining the error text.
Older peers can omit or ignore this field.
`reload_extensions` is refused while the session is busy. Tool refreshes
requested by a reload are applied when the session is idle.

`run_shell` runs `!command` with the session's working directory, environment,
and live bash policy (jail and permission rules). It is refused while busy and
has a 600-second timeout. The daemon streams `shell_output` chunks and appends
the final terminal log as user context marked `shell_escape` (at most 64 KiB).
Clients must not fall back to local execution if the daemon lacks `run_shell`.
Live `shell_output` chunks are valid UTF-8: a multibyte character split across
writes is held until it completes (an unfinishable one ends as U+FFFD), and the
64 KiB live budget is cut on a character boundary. Output arriving faster than
the session publishes is coalesced, so one event can carry several lines; all
buffered live output is published before the shell context message and
any successful `run_shell` reply. Invalid bytes are replaced with U+FFFD before
counting toward the budget.

The daemon runs `!command` itself and never accepts client-executed shell
output into the transcript; there is no `append_shell_context` request.

The client marks `run_shell` requests with `"cancellable":true`. On context
cancellation it sends a `{"type":"cancel_request","request_id":"…"}`
notification on the same connection. The daemon cancels only that in-flight
request; disconnect also cancels it. The client stops waiting for the reply,
but the daemon can still publish and persist the cancelled shell's output.
Closing the session also cancels the shell. If the runner stops within the close
wait, the daemon publishes its buffered output and saves its context before
closing, without starting queued prompts. An outstanding shell call may return
`ErrClosed` rather than the result.
`SettingsPatch` omits orchestration: `Args.Orchestrate` is launch-only through
`CreateSpec.Args`. Nil setting pointers mean unchanged. `GoalCommand.op` is
`set|pause|resume|clear|complete`; any other op fails with `goal: unknown
operation`. Goal status and history are not ops: clients read them from
`Info.goal`, `Snapshot.goal_history`, and `goal` events; deferred action is `dismiss|send_to_agent`;
resident operation is `stop|interrupt|resume`.

## Bot services

The daemon hosts protocol bots; `telegram` is the only kind. Requests never
carry credentials: the daemon reads the bot token from `$ZUT_HOME/bot.json`
(mode 0600) and never logs it. Bot diagnostics go to the daemon log.

```json
{"id":"20","type":"bot_start","spec":{"kind":"telegram","cwd":"/workspace","env":[],"args":["--model","m"]}}
{"id":"21","type":"bot_stop","kind":"telegram"}
{"id":"22","type":"bot_status","kind":"telegram"}
{"id":"23","type":"telegram_bridge","session":"s1","on":true}
```

`bot_start` creates one headless session from `cwd`, `env` and `args` (as
`create` would) and runs the bot against it inside the daemon. Each DM is
submitted with origin `telegram`; the final assistant text of each run started
from Telegram is sent back. The session appears in `list` and can be attached.
A second `bot_start` for a running kind fails with `bot is already running`.
An unconfigured bot fails before any session is created. If the bot session
ends while the service runs (idle GC, `zut kill`), a new session replaces it.

`bot_stop` stops the service and closes its session (reason `bot_stopped`);
the session file stays resumable. Stopping a kind that is not running succeeds.

Bot services are not restarted after a daemon restart. The next `bot_start`
creates a new session; previous transcripts remain resumable.

`telegram_bridge` with `on:true` mirrors the paired Telegram chat into an
existing session: DMs are submitted with origin `telegram`, prompts typed by
the user are sent as `you: <text>`, and each finished run's final assistant
text is sent to the chat. It runs in the daemon and keeps working while the
session is detached. Turning it on for another session moves it there.
`on:false` stops it when it is bound to `session` (any session when `session`
is empty). The bridge ends with its session or the daemon. A bridge and a bot
service cannot poll the same bot: whichever starts second fails with
`bot is already running`. Bridged and bot sessions get web search disabled
(no confirmation surface in Telegram).

| Request | Successful `data` |
| --- | --- |
| bot_start, bot_stop, bot_status | `BotStatusData`: `kind`, `running`, `session`, `started_at`, `username`, `paired_user_id`, `last_error` (why the service ended on its own), `bridge` (`TelegramBridgeData` when a bridge is active) |
| telegram_bridge | `TelegramBridgeData`: `active`, `session`, `username`, `paired_user_id` |

A daemon whose session factory does not host bots answers every bot request
with `this daemon does not host bots`.

## Notifications and event payloads

```json
{"type":"event","session":"s1","seq":42,"kind":"title","data":{"title":"task"}}
{"type":"detached_by_other","session":"s1"}
{"type":"closed","session":"s1","successor":"s2","reason":"cleared"}
```

`reason` is the optional session close reason (for example `cleared`, `killed`,
or `idle_gc`); older daemons omit it. `successor` is omitted when there is none.
When the daemon stops, all subscribers receive `closed` with reason
`daemon_stop` and no successor after sessions have been closed.
`/clear` closes the old session and creates a successor with the same launch
configuration; its old transcript
remains resumable. A slow consumer receives a final `attach` event with
`{"state":"detached","reason":"slow_consumer"}` and its subscription closes.
That final event is subscriber-local, using the sequence of the event that could
not be delivered; authoritative replay still contains the original event.

Go event constants and payload types have distinct names to avoid namespace
collisions. `Event.Data` carries the following concrete payloads:

| Kind / Go constant | Payload type | `data` fields |
| --- | --- | --- |
| agent / EvAgent | core.AgentEvent in Event.Agent | existing `modes.EventToJSON` shapes, extended losslessly by the agent-event codec |
| shell_output / EvShellOutput | ShellOutputEvent | chunk |
| info / EvInfo | InfoEvent | info |
| queue / EvQueue | QueueEvent | queue |
| pending / EvPending | PendingEvent | pending |
| pending_resolved / EvPendingResolved | PendingResolvedEvent | id, outcome |
| deferred / EvDeferred | DeferredEvent | deferred |
| note / EvNote | NoteEvent | note (level, text) |
| ext_chrome / EvExtChrome | ExtChromeEvent | ext_chrome |
| ext_panel / EvExtPanel | ExtPanelEvent | op (`open|update|close`), panel |
| ext_alert / EvExtAlert | ExtAlertEvent | alert |
| ext_display / EvExtDisplay | ExtDisplayEvent | ext, text |
| ext_insert / EvExtInsert | ExtInsertEvent | text, optional submit |
| plan / EvPlan | PlanEvent | plan (map of core.PlanUpdate) |
| goal / EvGoal | GoalEvent | goal, status, optional history (prior goals, oldest first, as `Snapshot.goal_history`; older daemons omit it, so keep the snapshot copy) |
| title / EvTitle | TitleEvent | title; empty clears the title |
| compaction / EvCompaction | CompactionEvent | phase (`start|done|failed`), summary |
| messages_replaced / EvMessagesReplaced | MessagesReplacedEvent | none; refetch Snapshot |
| inter_session / EvInterSession | InterSessionEvent | from, text |
| attach / EvAttach | AttachEvent | state, reason |
| closed / EvClosed | ClosedEvent | reason, successor |

`ExtStatus` and `ExtWidget` mirror the existing interactive extension chrome;
`ExtPanel` associates `ext` with `spec` (`extproto.PanelSpec`). Notes contain
`level` and `text`. Pending rescue options contain `error` and `candidates`
(`provider/model` strings). Confirmation/question details retain existing core
and tools types. Session attach state is always `attached` or `detached`.

Detached confirmation/question requests are denied and recorded for review;
client disconnect or detach resolves already pending requests the same way.
Inter-session sending requires an attached sender whose current input origin is
not `inter_session`. Listing and tree queries are always allowed. Every daemon start begins with an empty session registry. Previous session
transcripts remain available through the normal resumable sessions list. The
daemon does not persist open sessions or client environments in `state.json`;
startup deletes any old `state.json` and stale daemon session review journals
on a best-effort basis. `schedules.json` and core JSONL transcripts are untouched.

Resident list/history are read-only port methods. List order, paging defaults,
and transcript cursor validation follow the resident manager. History includes
finalized messages and tool payloads; an empty older cursor selects the newest
page. Missing paging fields default to zero: list offset is zero and a zero
list limit returns only the total. A negative list offset or limit is rejected,
and list limits above 200 are clamped to 200. History limit defaults to 200 and
is capped at 1000. An invalid child ID (empty, `.`, `..`, or containing a path
separator) is rejected. Older daemons reject these
additive methods as unsupported; clients report a daemon-restart hint.

Each `session.Info` resident summary carries an optional `history_rev`
counter. The daemon increments it only when the child's finalized history
grows (a user, assistant, tool-call, or tool-result record), not on streaming
deltas. Clients reload `resident_history` only when it or the resident state
changes. Older daemons omit it; a missing value reads as zero, so such clients
reload on state changes only. The counter restarts at zero when the daemon
restarts.

Agent kind `server_tool` (`core.EvServerTool`) reports a provider-executed
tool such as the native advisor, with the fields documented in `docs/rpc.md`.
Message content may contain `provider.ServerToolBlock` (codec content kind
`server_tool`); the lossless codec keeps its opaque `Raw` payload so replay
works, while `modes.EventToJSON` projections omit it.

A `user_message` carrying an advisor note keeps `Meta["zut_advisor_note"]`
through the lossless codec; projections expose it as `advisor_note`, as
documented in `docs/rpc.md`.

Unknown agent event kinds are ignorable and still advance the subscription sequence. Protocol version mismatches fail at hello; run `zut daemon restart` after upgrading.

`zut daemon stop` and `zut daemon restart` negotiate the running daemon’s hello version solely to send `daemon_stop`, including older-protocol daemons. Normal session connections still require the current protocol version. Shutdown waits for the daemon lock to be released before restart.

### Live nested calls

Live tool snapshots may additionally include `calls`, an optional array of at
most eight recent nested-call display records: `id`, `name`, optional
`args_summary`, legacy `args`, `done`, `is_error`, `denied`, and `summary`.
Optional `started_at` times a call, and optional `step` describes a finished one:
`name`, `target`, `dir`, `is_error`, `denied`, `duration_ms`, `exit_code`,
`files`, `added`, `removed`, and the bounded end of a failed call's `output`. A live tool may also
carry `started_at`.
New snapshots omit raw `args`; `args_summary` and `summary` are capped at 200
bytes at a UTF-8 boundary. Started calls have no `done` field; results update the
same ID while it remains in the tail. Denied-before-start calls may have no args.
Optional `calls_total`, `calls_running`, `calls_errors` (excluding denials),
`calls_denied`, and `calls_earlier` counters describe all calls, including those
outside the tail. Optional `calls_active` lists running IDs, including those no
longer in the tail, so clients can correlate later results after reconnecting.
The legacy `nested` strings remain available as a bounded eight-entry tail.
Neither field changes model-visible tool results.

The typed `nested_tool_started` event value also carries an optional `Target`, and
`nested_tool_result` an optional `Step` that includes the bounded diff. A finished
tool result carries optional `Activity`: the retained steps (with `diff`, and
`reverted` for changes a trial undid), the totals of the
changes that remain, and why the program stopped. Peers must tolerate their
absence.
