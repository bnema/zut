# zutfile agents

A zutfile packages an agent's instructions, skills, and enforced tool permissions into a directory or a zstd-compressed `.zut` archive.

## Quick start

```text
reviewer/
├── manifest.json          # required: identity, requirements, permissions
├── AGENT.md               # optional: instructions (appended by default)
├── skills/                # optional: <name>/SKILL.md
└── assets/                # optional: static files (not auto-loaded)
```

```json
{
  "zutfile": 1,
  "name": "code-reviewer",
  "version": "0.1.0",
  "description": "Reviews a repository without modifying it.",
  "runtime": { "min_zut": "0.2.76" },
  "model": { "requires": ["tools"], "min_context": 64000 },
  "permissions": {
    "fs": { "read": ["${workspace}"], "write": [] },
    "bash": { "mode": "none" }
  },
  "requirements": { "os": ["darwin", "linux", "windows"], "bin": [] }
}
```

```bash
zut inspect ./reviewer
zut run ./reviewer "Review the auth package"
zut pack ./reviewer                    # writes code-reviewer.zut + SHA-256 digest
zut verify ./code-reviewer.zut
zut run ./code-reviewer.zut
```

## Commands & resolution

| Command | Purpose |
|---|---|
| `zut run <ref> [prompt]` | Run a local directory, `.zut` archive, or public GitHub reference |
| `zut pack [dir] [output]` | Validate and pack into a deterministic zstd `.zut` archive |
| `zut inspect <ref>` | Validate and print metadata, digest, permissions, and file list |
| `zut verify <file.zut>` | Validate archive integrity, layout, and print SHA-256 digest (no publisher signature verification) |

Reference resolution:
- Single-part name (`my-agent`): local directory or `.zut` archive only.
- Two parts (`owner/repo`) or more (`owner/repo/path`): local-first, then temporary download from public GitHub (removed on exit; private repos unsupported).
- Full GitHub URLs (`https://github.com/owner/repo/tree/main/path`) are also accepted.

Standard CLI flags (`--provider`, `--model`, `--print`, `--stream`, `--json`, `--cwd`, `-c`, `-r`) work after `<ref>`, bounded by the manifest's permissions.

## Manifest reference

| Field | Behavior |
|---|---|
| `zutfile` | Required; must be `1` |
| `name` | Required; lowercase `[a-z0-9._-]+` |
| `version`, `description`, `license` | Optional metadata |
| `runtime.min_zut` | Minimum `zut` version (dev builds fail non-empty minimums) |
| `model.requires` | `tools`, `reasoning` (`vision` currently fails closed) |
| `model.min_context`, `model.preferred` | Minimum context window and ordered fallback model IDs |
| `requirements.os`, `requirements.bin` | Checked before consent (Go OS names; binaries on `PATH`) |
| `entry.pre` | Runs once at startup (`!cmd` runs as shell escape with 600s timeout; plain text runs as first turn) |
| `entry.default_prompt` | Pre-fills interactive editor (or runs in headless mode) when no CLI prompt is given |
| `replace_system_prompt` | `true` replaces built-in identity with `AGENT.md` (append addenda remain) |

## Permissions

Empty or omitted scopes deny access.

- **Filesystem (`permissions.fs.read` / `write`)**: enforced by `read`, `write`, `edit`, `grep`, and `worktree` (symlink-resolved). Variables: `${workspace}` (cwd) and `${agent_data}` (`$ZUT_HOME/agents/<name>/data/`). Relative paths resolve under `${workspace}`.
- **Bash (`permissions.bash.mode`)**:
  - `none` (default): all bash calls denied.
  - `ask`: launch-time consent required on every run (not cached).
  - `allowlist`: `allow: ["git", "go"]` checks every command in `;`, `&&`, `||`, and pipes; rejects command substitution, redirection, and newlines.
- **Unenforced scopes (fail-closed)**: non-empty `permissions.net.allow`, `permissions.env.read`, bundled `extensions/` with `extension.json`, and symlinks are rejected. Native `web_*` tools are unavailable to packaged agents.

## Consent, data, and sessions

- First run prompts for consent with expanded permissions and caches approval by artifact digest under `$ZUT_HOME/agents/<name>/consents/<digest>.json` (`bash: ask` is never cached).
- Headless automation requires `-y` / `--yes` or `ZUT_AGENT_CONSENT=1`.
- Persistent data lives in `$ZUT_HOME/agents/<name>/data/`.
- Sessions are isolated under `$ZUT_HOME/sessions/agents/<name>/`.

## Archive limits

Max compressed `.zut`: 100 MiB; max single entry: 64 MiB; max total extracted: 256 MiB. Absolute paths and parent traversal are rejected.
