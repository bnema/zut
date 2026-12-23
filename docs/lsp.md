# LSP and linter support

Built-in `lsp` tool for code intelligence and diagnostics via stdio JSON-RPC language servers and non-shell CLI linters.

## Configuration

Merged in increasing precedence:

1. Built-in defaults (Go, Rust, TS/JS, Python, C/C++, YAML, JSON, shell, plus ESLint, golangci-lint, Ruff)
2. `$ZUT_HOME/lsp.json`
3. `<cwd>/.pi/lsp.json`, `<cwd>/.omp/lsp.json`
4. `<cwd>/lsp.json`, `<cwd>/.lsp.json`, `<cwd>/.zut/lsp.json`

```json
{
  "servers": {
    "gopls": {
      "command": "gopls",
      "fileTypes": [".go"],
      "rootMarkers": ["go.mod", "go.work"]
    },
    "eslint": {
      "kind": "cli",
      "command": "eslint",
      "args": ["--format", "json"],
      "parser": "eslint-json",
      "mode": "files",
      "fileTypes": [".js", ".jsx", ".ts", ".tsx"],
      "rootMarkers": ["eslint.config.js", ".eslintrc"]
    }
  }
}
```

Set `"autoDetect": false` to disable built-in providers, or `"disabled": true` on an individual entry.

| Field | Meaning |
|---|---|
| `kind` | `lsp` (default) or `cli` |
| `command`, `args`, `env` | Executable (project-local bins preferred over `PATH`), args, extra env |
| `fileTypes`, `languageId`, `rootMarkers` | File matching, optional LSP language ID, workspace root detection |
| `isLinter` | Diagnostics-only LSP server |
| `parser` | CLI parser: `eslint-json`, `golangci-lint-json`, `ruff-json`, `sarif`, or generic |
| `mode` | CLI scope: `files` (supports `{files}` placeholder) or `workspace` |
| `settings`, `initializationOptions` | LSP configuration / init payloads |
| `idleTimeoutSeconds` | Idle LSP shutdown timeout (default `300`, negative disables) |

## Actions

Every action has a `timeout_ms` budget (default 30,000 ms, max 120,000 ms):

- `diagnostics` — merged LSP + CLI diagnostics for a file, glob, or workspace (`run_cli: false` skips CLI linters)
- `definition`, `type_definition`, `implementation`, `references`, `hover` — 1-based `line` and `column`
- `symbols` — document symbols, or workspace symbols with `query`
- `rename` — applies `WorkspaceEdit` (`apply: false` previews)
- `code_actions` — lists actions (`apply: true` applies edits)
- `status`, `reload`, `capabilities`, `request` (raw JSON-RPC method + `params`)

Disable per run with `--no-lsp`, or select explicitly with `--tools lsp`. Toggle persistently in `/settings` (`lsp_enabled`, `subagent_lsp_enabled`).

## Server lifecycle

- A language server starts on first use and is reused until it has been idle for `idleTimeoutSeconds`.
- A server that exits is replaced on the next call, and the documents it had open are sent to the new one. Until then `status` shows it as `stopped` with the reason.
- A server that accepts no input for 30 seconds is killed. A call whose own timeout ends earlier returns without killing it.
- A start fails when the server exits during initialization or does not finish it within 12 seconds. `status` then shows `error`, or `missing` when the command cannot be found. A call that is cancelled or reaches its own timeout during a start does not count as a failure.
- After three failures in a row (failed starts, or stops within a minute of starting), the server is not started again until `reload`.

## Diagnostics & safety

- Diagnostics are deduplicated, severity-sorted, and capped (50 per query; 8 items / 2s budget attached automatically after `write`, `edit`, `ast` rewrites, LSP `rename`, and applied `code_actions`).
- Commands run directly without a shell; returned workspace edits are confined to the session workspace and reject resource operations.
- **Executable configuration:** review project `lsp.json` commands and local binaries before running in untrusted repositories; child processes are not sandboxed.
