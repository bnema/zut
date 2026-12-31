# Resident subagents

Subagents are independent `core.Agent` conversations resident in the same `zut` process. Each child has its own session ID, provider client, tool registry, cancellation boundary, and journal. Children start fresh (no parent transcript) and cannot spawn descendants.

## Profiles

Discovered from `~/.agents/agents/*.md` and `ZUT_AGENT_PROFILES`:

```markdown
---
name: reviewer
description: Read-only code reviewer
tools: [read, grep]
model: openai-codex/gpt-5.6-luna
thinking: high
systemPromptMode: replace
inheritProjectContext: false
inheritSkills: false
fastMode: false
---

Inspect the requested scope and report evidence-backed findings.
```

- `tools` is a capability boundary: omitted inherits the child-safe tool set, `[]` grants no tools, an explicit list replaces the default (intersected with `subagents.allowed_tools`). Pass `mcp` to include MCP tools.
- Spawn-level `model`, `provider`, `reasoning`, and `fast_mode` override profile values.

## `subagent` tool

One tool with five `action` values. Gate per action with `--tools subagent:<action>` or grant all with `--tools subagent`. Under `--no-yolo`, approvals are scoped per action.

| Action | Key arguments | Behavior |
|---|---|---|
| `spawn` | `task`, optional `title` (short label shown to the user and to other sessions), `agent`, `model`, `provider`, `reasoning`, `fast_mode`, `required`, `wait` (1–300s), `isolation` (`shared` \| `worktree`) | Accepts and starts a child; returns `subagent://<id>`. Asynchronous unless `wait` is set |
| `status` | optional `agent_id`, `include_result`, `watch` (1–60s) | Lists up to 20 in-scope children or inspects one child's state, live activity, or saved result (`include_result: true`) |
| `resume` | `agent_id`, `prompt`, optional `mode` (`steer` \| `queue`), `wait` | Sends a follow-up to a live/stopped child (`steer` injects into current turn; `queue` runs after) |
| `interrupt` | `agent_id` | Cancels the running turn, keeping the child live with its transcript |
| `stop` | `agent_id` | Stops a live child (and cleans an idle successful temporary worktree) |

- Unwaited completions arrive via host completion updates (in interactive mode they slide into the active turn or start a new turn when idle). If the turn is aborted or fails, pending reports wait for the next turn. Changing directory starts a new conversation: waiting reports are discarded, and a sub-agent turn accepted before the change that ends later only shows a short note (status and task), never reaching the model. Those sub-agents keep running and stay listed; a new turn started on one after the change reports normally, while a `steer` into its still-running old turn sends no completion update: with `wait`, the resume call returns the result itself. Do not poll `status` in a loop.
- `required: true` creates a durable obligation that stays unresolved until an explicit successful completion.

### Context usage

`status` entries and completions report how full each child's context window is, so the parent can choose between `resume` and a fresh `spawn`. The tool guidance tells the parent to give new work to a fresh child above 70%. A failed required child is still resumed, since a replacement does not resolve it.

```json
"context": {"used_tokens": 231000, "max_tokens": 272000, "percent": 84, "compactions": 1}
```

A completion shows the same data as `context: 84% (231000/272000 tokens), compactions: 1`. The size is what the child's last model response measured. `compactions` counts how often its history was replaced by a summary; right after one, the size is unknown until the next response. `context` is absent when neither is known.

## Interactive management (`/subagents`)

- `/subagents` (or `Down` from an empty main composer): list and open resident child sessions.
- `/subagents new <task>`, `/subagents logs <id>`, `/subagents kill <id>`, `/subagents resume <id> <prompt>`.

## Orchestration

- **Interactive** (`/orchestrator`): proactive delegation—implementation, testing, review, and broad research delegate to workers while quick answers/edits and integration stay local.
- **Headless** (`--orchestrate` with `-p` / `--stream` / `--json`): strict manager-only parent that splits disjoint scopes, delegates work, and waits for all accepted children before synthesizing.

## Worktree isolation

With `isolation: "worktree"`, `zut` creates a detached Git worktree and captures `patch.diff` and `changed_files` on completion or non-cancelled failure. Captured patches are never applied automatically; inspect via `status` with `include_result: true`.

Logical references (never filesystem paths): `subagent://<id>`, `subagent://<id>/history`, `subagent://<id>/result`, `subagent://<id>/patch`.

## Lifecycle, limits, and pruning

State lives under `$ZUT_HOME/subagents/<child-id>/` (`transcript.jsonl`, `owner.lock`, `metadata.json`, `result.json`, optional `patch.diff`).

- **Concurrency**: global scheduler defaults to 6 concurrent turns (`subagents.max_concurrent`), optional `subagents.queue_timeout`, `subagents.allowed_tools`, `subagents.allowed_roots`.
- **Context handling**: non-blocking reminders at 85% / 90% / 95% context usage; one automatic compaction recovery per turn on context overflow, counted in `context.compactions`.
- **Process exit**: running turns are marked `interrupted` and never auto-replayed; resume explicitly with a new prompt.
- **Pruning**: stop all `zut` processes for `$ZUT_HOME`, then run `zut subagents prune --dry-run` (default `--older-than 7d`) and `zut subagents prune [-y]`. Active children, unresolved required children, worktrees, and patches are kept.
- **Parent activity**: a child is pruned only if its parent session and every descendant of that session are also older than the age. Forks and hidden `/session tree` branches, at any depth and in all managed stores, count as activity of the parent. A session is as recent as the later of its file modification time and the start time in its header. The child is kept when the parent cannot be verified: no session file, a duplicate ID or a cycle among the parent and its descendants, or a descendant that cannot be inspected.
- **Unreadable session files**: a session file with an unreadable header could be anyone's fork. One modified within the age keeps the children of every session parent. While any unreadable file exists, whatever its age, a session whose parent has no session file may descend from anyone through it: if such a session or one of its descendants is within the age, it also keeps them all, and an open session with such an ancestor keeps everything in the automatic purge. Removing or repairing the unreadable file lifts both. A session store that cannot be listed, a link to a missing target, or a session header whose ID or parent changes during a run keeps them too.
- **Limits**: children of a host that had no session are pruned on their own age. Sessions stored outside the managed stores (`--session <path>`) are not counted. Without unreadable files, deleting an intermediate fork detaches its descendants from the parent.
- **Automatic purge**: each daemon run makes at most one background pass, started right after its first session has been created (new, resumed, forked or headless) and is listed as open, once that session has reconciled its stored children. A failed create does not start it, a daemon that never opens a session never purges, and there is no periodic timer. The pass applies the `zut subagents prune` rules above with the default age of 7 days (not configurable). On top of what the command keeps, it always keeps the children of sessions open in that daemon and of their ancestors (including a session resumed without credentials or with `--no-session`), and the children of hosts that had no session. It keeps everything on Windows. The daemon log gets one line of counts, without paths or IDs, when the pass has something to report: children deleted, deletions that failed, children kept because a lineage could not be verified (`kept_unverified`), and staging directories left behind by earlier runs (`leftover_staging`, to inspect by hand). The same line counts the children kept because their parent has no session file in the managed stores (`kept_parent_missing`); they are kept on every start, so they alone do not produce it. The manual command remains the way to choose an age, preview with `--dry-run`, or remove the children of hosts that had no session. Sessions open in other processes (without the daemon) are only protected by their file modification times. Clients do not resume their sessions by themselves after a daemon restart, so a session quiet for more than 7 days that you resume by hand only after the pass has lost its finished children. A session file rewritten in place by an external tool during the pass may go unnoticed.
