# MCP servers

Native [Model Context Protocol](https://modelcontextprotocol.io) client supporting `stdio` and streamable `http` transports (legacy HTTP+SSE is unsupported). Exposed tools appear as `mcp__<server>__<tool>`.

## Configuration

Loaded from two JSON files (project replaces global on name collision):

- `$ZUT_HOME/mcp.json` (global)
- `<cwd>/.zut/mcp.json` (project)

> **Executable configuration:** `zut` launches configured stdio commands and connects to HTTP endpoints at startup without a trust prompt or sandbox. Review `.zut/mcp.json` before running in untrusted repositories, or pass `--no-mcp`.

```json
{
  "mcpServers": {
    "filesystem": {
      "command": "npx",
      "args": ["-y", "@modelcontextprotocol/server-filesystem", "."]
    },
    "docs": {
      "type": "http",
      "url": "https://example.com/mcp",
      "bearerTokenEnvVar": "DOCS_MCP_TOKEN"
    }
  }
}
```

| Field | Transport | Meaning |
|---|---|---|
| `type` / `transport` | both | `stdio` (default with `command`) or `http` / `streamable-http` (default with `url`) |
| `command`, `args` | stdio | Executable and arguments |
| `env`, `envVars` | stdio | Extra env vars / host vars to pass through (minimal base env; API keys not inherited) |
| `cwd` | stdio | Working directory (relative to zut cwd) |
| `url` | http | Streamable HTTP endpoint |
| `headers`, `envHeaders` | http | Static headers / header → host env var |
| `bearerTokenEnvVar` | http | Sends `Authorization: Bearer <value>` |
| `enabled`, `required` | both | `enabled: false` skips; `required: true` aborts startup on failure |
| `enabledTools`, `disabledTools` | both | Allowlist, then denylist of raw MCP tool names |
| `startupTimeoutSec`, `toolTimeoutSec` | both | Startup (default 30s) and per-call (default 300s) budgets |
| `shared` | stdio | Share one process across daemon sessions in the same cwd (default `true`; invalid on `http`) |

`${VAR}` and `${VAR:-default}` expand in `command`, `args`, `cwd`, `env`, `url`, and `headers`.

## CLI

```bash
zut mcp add fs -- npx -y @modelcontextprotocol/server-filesystem .
zut mcp add docs --url https://example.com/mcp --bearer-token-env-var DOCS_MCP_TOKEN
zut mcp add local --project -- ./bin/server
zut mcp list [--json]
zut mcp get NAME [--json]
zut mcp status [NAME]          # connect and list tools
zut mcp remove NAME [--project]
zut mcp login|logout NAME      # OAuth PKCE for HTTP servers
```

### HTTP OAuth

`zut mcp login NAME` runs OAuth authorization code + PKCE via loopback callback and stores tokens in `$ZUT_HOME/mcp-auth.json` (`0600`, keyed by server URL). Explicit `bearerTokenEnvVar` or `Authorization` headers override stored OAuth. Startup never triggers a browser flow automatically.

## Runtime & sharing

- Optional servers connect in the background in daemon sessions; only `required` servers block session creation. Dropped connections reconnect on the next call (the failed call is not retried).
- Negotiates MCP `2025-06-18` (accepts `2025-03-26`, `2024-11-05`), supports `ping`, `roots/list`, `tools/list` pagination, `notifications/tools/list_changed`, and resources (`mcp_list_resources`, `mcp_read_resource`).
- Text results are capped at 50 KiB; tool names are sanitized and capped at 64 chars. Treat MCP output and server `instructions` as untrusted data.
- **Shared stdio servers**: daemon sessions with identical launch config and session folder share one process (stopped 10 min after the last session closes). Set `"shared": false` for stateful or session-isolated servers.

## Selection, codemode, and subagents

- `--no-mcp` / `--no-tools` disable MCP. With `--tools`, pass `mcp` or exact `mcp__<server>__<tool>` names.
- Packaged agents (`zut run`), standalone bots, and Go SDK runtimes do not start MCP servers.
- `--no-yolo` gates MCP tools like any other tool (`readOnlyHint` is advisory, not a security boundary).
- With `experimental.codemode`, MCP tools are deferred from active definitions and accessed via `zut.search` / `zut.describe` / `zut.call` (set `experimental.codemode_defer_mcp: false` to keep them directly visible).
- Under `--orchestrate`, the manager-only parent sees only `readOnlyHint: true` MCP tools + resource tools; workers receive all MCP tools. Subagent profiles and `subagents.allowed_tools` accept `mcp` or exact tool names.
