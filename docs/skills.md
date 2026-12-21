# zut skills

A skill is a reusable Markdown instruction file (`SKILL.md`) with YAML frontmatter. At startup, `zut` adds a short manifest of discovered skills to the system prompt; the model loads full bodies on demand via the `skill` tool.

## Format

```markdown
---
name: code-review
description: Run a self-review pass on a recent change.
rules:
  - Read the full diff before commenting.
  - Report findings by severity; never edit files.
allowed-tools: [read, bash]
---

# Code review

1. Read the diff...
```

| Field | Required | Purpose |
|---|---|---|
| `name` | no | Identifier (defaults to directory name) |
| `description` | yes | One-line summary shown in the system prompt |
| `disable-model-invocation` | no | `true` hides from the model manifest; invoke explicitly via `/skill:<name>` |
| `rules` | no | Standing rules preserved verbatim after context compaction (use YAML block list `- item`) |
| `allowed-tools`, `permissions` | no | Informational only (rendered in body, not enforced) |

## Discovery

Scanned recursively in priority order (first match per name wins; files >256 KiB are skipped):

1. `./.zut/skills/<name>/SKILL.md`
2. `$ZUT_HOME/skills/<name>/SKILL.md`
3. `./.claude/skills/<name>/SKILL.md` and `~/.claude/skills/<name>/SKILL.md`
4. `./.agents/skills/<name>/SKILL.md` and `~/.agents/skills/<name>/SKILL.md`
5. Extension-bundled skills (`extension.json` `"skills": [...]`)
6. Built-in embedded skills

Nested skills retain their frontmatter `name` and also accept their root-relative slash path (e.g. `systems-backend/subskills/golang-patterns`). Pass `--no-skill` to disable all skills.

## Invocation & pinning

- **On demand**: model calls `skill` tool.
- **Explicit**: `/skill:<name> [request]` expands the full skill body into a user message.
- **Browse & pin**: `/skills` lists discovered skills. Press `p` (project) or `g` (global) to pin a skill; pinned skills are preloaded once into the first user prompt of a fresh session (stored in `$ZUT_HOME/skill-pins.json`). Keep pins small—full bodies stay in context until compaction.

## Compaction

When a session compacts, `zut` appends an **Active skills** section for up to the 16 most recently used skills (~24k char budget): `rules` verbatim if present, otherwise the first ~6k characters of the body.

Examples live in `examples/skills/`.
