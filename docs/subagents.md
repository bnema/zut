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
| `spawn` | `task`, optional `title` (short label shown to the user), `agent`, `model`, `provider`, `reasoning`, `fast_mode`, `required`, `wait` (1–300s), `isolation` (`shared` \| `worktree`) | Accepts and starts a child; returns `subagent://<id>`. Asynchronous unless `wait` is set |
| `status` | optional `agent_id`, `include_result`, `watch` (1–60s) | Lists up to 20 in-scope children or inspects one child's state, live activity, or saved result (`include_result: true`) |
| `resume` | `agent_id`, `prompt`, optional `mode` (`steer` \| `queue`), `wait` | Sends a follow-up to a live/stopped child (`steer` injects into current turn; `queue` runs after) |
| `interrupt` | `agent_id` | Cancels the running turn, keeping the child live with its transcript |
| `stop` | `agent_id` | Stops a live child (and cleans an idle successful temporary worktree) |

- Unwaited completions arrive via host completion updates (in interactive mode they slide into the active turn or start a new turn when idle). Do not poll `status` in a loop.
- `required: true` creates a durable obligation that stays unresolved until an explicit successful completion.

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
- **Context handling**: non-blocking reminders at 85% / 90% / 95% context usage; one automatic compaction recovery per turn on context overflow.
- **Process exit**: running turns are marked `interrupted` and never auto-replayed; resume explicitly with a new prompt.
- **Pruning**: stop all `zut` processes for `$ZUT_HOME`, then run `zut subagents prune --dry-run` (default `--older-than 7d`) and `zut subagents prune [-y]`. Active children, unresolved required children, worktrees, and patches are kept.
