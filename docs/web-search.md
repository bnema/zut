# Public-web search and exploration

Four built-in tools, gated together by the single `web_search` selector:

- `web_search` — DuckDuckGo HTML search returning titles, URLs, snippets, and opaque `ref_id` handles (use plain keywords; operators like `site:` may be blocked).
- `web_open` — fetches one public `http(s)` `url` or stored `ref_id`, returning sanitized numbered lines and a numbered link list.
- `web_find` — literal, case-insensitive search inside an already-opened page (no network).
- `web_click` — opens a numbered link from a previous `web_open`.

## Availability

- Enabled by default in CLI sessions (interactive, print, stream, JSON, RPC); controlled by `web_search_enabled` in `/settings`, disabled by `--no-tools`.
- With `--tools`, include `web_search` to enable all four tools.
- Disabled in bot/Telegram sessions, packaged `zut run` agents, Go SDK runs (unless `sdk.Config.Tools` includes `web_search`), and subagent profiles (unless `tools:` includes `web_search`).
- `/jail` is a filesystem guardrail, not a network sandbox.

## Boundaries & lifetime

- Page references live in process memory only and are not restored across restarts, session switches, forks, or imports.
- `web_search` honors `HTTP_PROXY` / `HTTPS_PROXY` / `NO_PROXY`.
- `web_open` / `web_click` are stricter: direct GET only (no proxy), ports 80/443, public IPs only (DNS-pinned per hop), max 3 redirects (`301`/`302`/`303`/`307`/`308`), no cookies/credentials, no JS, final `200 OK` `text/html` or `text/plain` only.
- Treat all fetched content as untrusted data; tool calls and results are persisted in transcripts, so do not search for secrets.
