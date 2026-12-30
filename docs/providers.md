# zut providers

Built-in providers and catalog models can be inspected with `zut --list-models` and switched via `/model` or `--provider` / `--model`. Private providers and model overrides live in `$ZUT_HOME/models.json`.

zut never replaces the model or provider you chose, and never rewrites that choice in `config.json`. A provider's default model is used only when you chose none for it: with `--provider` alone, a model saved for another provider applies only if the requested provider lists it too. Ollama, llama.cpp, and custom providers without a known model then need `--model`.

- **`/model`** refuses a model that zut does not list for the provider and keeps the current one. For GitHub Copilot, it checks your account's model list: an administrator may need to enable the model. If that list cannot be read, GitHub decides on the first request.
- **At launch or resume**, a model that zut does not list is sent as is, with a warning in the TUI (on stderr in print, stream, JSON and RPC modes), and the provider accepts or rejects it. zut assumes a 128k context and no reasoning for it; declare the model in `models.json` to set its real limits.
- **Any model id is accepted**, without a warning, by Ollama, llama.cpp, custom providers, built-in providers with their own `baseUrl` in `models.json`, and OpenCode Go until its model list has been fetched. OpenRouter and Cloudflare AI Gateway also accept any `vendor/model` id.

## Credential resolution

Resolved per request in order:

1. `--api-key`
2. Provider environment variable (including derived `<PROVIDER_ID>_API_KEY` for custom providers)
3. `$ZUT_HOME/auth.json` (mode `0600`), managed via `/login` and `/logout`

`models.json` never stores credentials.

When `/logout` removes the only credential of a session's provider, the session where it runs keeps its transcript and model and refuses further requests until `/login`. Its sub-agents and other open sessions keep the credential they already loaded.

A missing credential is an error, except on your own endpoint:

- `ollama` and `llama.cpp`.
- Custom providers.
- A built-in provider whose request URL is a `baseUrl` from `models.json`. A provider-level `baseUrl` does not move a catalog model that has its own URL unless `models.json` also lists that model; overriding other fields of a model does not waive the key.
- A `--base-url` override of a built-in provider whose selected model has a base URL in zut's catalog or `models.json`.

A URL on a built-in hosted provider's official host does not waive the key, whether it comes from `models.json` or `--base-url`.

### Command-backed API keys

Fetch keys from a password manager via `api_key_command` in `$ZUT_HOME/auth.json` (under `additional_api_key_creds` for custom/extra providers):

```json
{
  "openai": {
    "api_key_command": {
      "program": "op",
      "args": ["read", "op://Work/OpenAI/credential"],
      "timeout_ms": 120000
    }
  }
}
```

- Runs directly without a shell; must print one non-empty line to stdout (≤64 KiB).
- Cached in process memory only; executed when the provider is selected (skipped by background discovery).
- Treat `auth.json` as executable configuration.

## Images on Anthropic and Bedrock

These APIs reject a whole request when one image breaks their limits, so zut adapts images on every request. The transcript keeps the originals.

- An image over 2000 px on a side is downscaled.
- An image over 5 MB of base64 is re-encoded: a JPEG stays a JPEG, other formats become an 8-bit PNG, or a JPEG (transparency becomes white) when the PNG is still too heavy.
- A GIF that needs reducing keeps only its first frame.
- An image is replaced by a text note, which tells the model it was omitted, when its header is unreadable or when it needs reducing but cannot be decoded (such as an animated WebP) or exceeds 50 megapixels or 65,535 px on a side.

Other images are sent as they are, without checking their pixel data.

## HTTP proxy

Set `http_proxy` in `$ZUT_HOME/config.json` (applied at startup; restart after changes). Standard `HTTP_PROXY`, `HTTPS_PROXY`, `http_proxy`, `https_proxy`, and `NO_PROXY` env vars take precedence. Keep proxy credentials in env vars, not `config.json`.

## Subscription providers (`/login`)

| Provider | Flow | Notes |
|---|---|---|
| `anthropic` | Claude Code OAuth (browser or copy-code) | 1h prompt cache on main session; reports weekly allowance |
| `openai-codex` | ChatGPT Codex OAuth (loopback `localhost:1455`) | Separate from OpenAI API key; reports weekly allowance |
| `kimi` | Kimi Code device-code OAuth | Uses `api.kimi.com/coding/v1` |
| `xai` | SuperGrok / X Premium device-code OAuth | Prefilled verification URL |
| `github-copilot` | GitHub device-code OAuth | Account discovery filters `/model` and adds missing models; routes to Messages, Responses, or Chat Completions per model |
| `mistral` | Mistral OIDC OAuth (`127.0.0.1:8766`) | Auto-discovers org/workspace; override with `MISTRAL_ORGANIZATION_ID` / `MISTRAL_WORKSPACE_ID` |

OAuth tokens refresh automatically before expiry. Subscription login reuses published CLI OAuth client IDs and may be revoked by providers; API keys are the stable default.

## API-key providers

| Provider ID | Environment variable |
|---|---|
| `anthropic` | `ANTHROPIC_API_KEY` (or `ANTHROPIC_OAUTH_TOKEN`) |
| `openai`, `openai-responses` | `OPENAI_API_KEY` |
| `google` | `GEMINI_API_KEY` or `GOOGLE_API_KEY` |
| `deepseek` | `DEEPSEEK_API_KEY` |
| `kimi` | `KIMI_API_KEY` or `MOONSHOT_API_KEY` |
| `moonshotai`, `moonshotai-cn` | `MOONSHOT_API_KEY` |
| `mistral` | `MISTRAL_API_KEY` |
| `xai` | `XAI_API_KEY` |
| `groq` | `GROQ_API_KEY` |
| `cerebras` | `CEREBRAS_API_KEY` |
| `together` | `TOGETHER_API_KEY` |
| `huggingface` | `HF_TOKEN` |
| `openrouter` | `OPENROUTER_API_KEY` |
| `zai` | `ZAI_API_KEY` |
| `xiaomi` | `XIAOMI_API_KEY` |
| `xiaomi-token-plan-ams\|cn\|sgp` | `XIAOMI_TOKEN_PLAN_AMS\|CN\|SGP_API_KEY` |
| `minimax`, `minimax-cn` | `MINIMAX_API_KEY` / `MINIMAX_CN_API_KEY` |
| `fireworks` | `FIREWORKS_API_KEY` |
| `vercel-ai-gateway` | `AI_GATEWAY_API_KEY` |
| `opencode`, `opencode-go` | `OPENCODE_API_KEY` |
| `ollama` | `OLLAMA_API_KEY` (Cloud) or none (local `http://localhost:11434`) |
| `github-copilot` | `COPILOT_GITHUB_TOKEN` or `GITHUB_COPILOT_TOKEN` |

`opencode-go` syncs its model list from `opencode.ai/zen/go/v1/models` enriched with `models.dev` metadata (24h cache in `$ZUT_HOME/models-cache.json`).

## Cloud providers

Configure via environment variables (`/login` prints setup instructions rather than opening a browser):

- **Amazon Bedrock** (`amazon-bedrock`): standard AWS credential chain (`AWS_PROFILE`, `AWS_ACCESS_KEY_ID`/`AWS_SECRET_ACCESS_KEY`, or `AWS_BEARER_TOKEN_BEDROCK`) + `AWS_REGION`.
- **Google Vertex AI** (`google-vertex`): `GOOGLE_CLOUD_API_KEY` or standard Google ADC env vars.
- **Cloudflare Workers AI** (`cloudflare-workers-ai`): `CLOUDFLARE_API_KEY` + `CLOUDFLARE_ACCOUNT_ID`.
- **Cloudflare AI Gateway** (`cloudflare-ai-gateway`): `CLOUDFLARE_API_KEY` + `CLOUDFLARE_ACCOUNT_ID` + `CLOUDFLARE_GATEWAY_ID`.
- **Azure OpenAI Responses** (`azure-openai-responses`): `AZURE_OPENAI_API_KEY`, `AZURE_OPENAI_BASE_URL`, optional `AZURE_OPENAI_API_VERSION` (default `v1`), and optional `AZURE_OPENAI_DEPLOYMENT_NAME_MAP='model=deployment,...'`.

## Local models

### Ollama

- Without a key: `http://localhost:11434` (local models).
- With `OLLAMA_API_KEY` / `/login`: `https://ollama.com/v1` (Ollama Cloud).
- `--base-url` or `models.json` `baseUrl` overrides the default.

### llama.cpp router

`llama.cpp` connects to `llama-server` in multi-model router mode (start without `-m` / `--model` / `-hf`):

```bash
llama-server --models-dir ~/llama-models --no-models-autoload --jinja --host 127.0.0.1 --port 8080 -ngl 999 -c 32768
```

Configure via `/login` → `api key` → `llama.cpp` (enter `http://127.0.0.1:8080` without `/v1` and optional key), or set `LLAMA_BASE_URL` / `LLAMA_API_KEY`. Once configured, `/llama` manages loading, unloading, Hugging Face GGUF downloads, and cache removal; loaded models appear in `/model`.

## Custom providers (`$ZUT_HOME/models.json`)

User entries merge on top of the built-in catalog. Any non-built-in provider ID defines a custom provider:

```json
{
  "providers": {
    "local-gateway": {
      "baseUrl": "http://127.0.0.1:48000/v1",
      "api": "openai",
      "auth": "none",
      "discover": true,
      "models": [
        { "id": "local-model", "contextWindow": 65536, "maxTokens": 8192 }
      ]
    }
  }
}
```

- `api`: `openai` (Chat Completions, default), `openai-responses`, or `anthropic`.
- `auth`: omit for key lookup (`<PROVIDER_ID>_API_KEY`, `/login`, `--api-key`), or `"none"` for keyless endpoints (ignored on built-in providers).
- `discover: true`: queries `<baseUrl>/models` (3s timeout, TLS always verified); discovered models default to 32k context / 4k output unless overridden in `models`.

## Transport & runtime notes

- **Fast mode** (`/fast` or `fast_mode` in `config.json`): requests OpenAI's Fast service tier on OpenAI/Codex routes; returns an error on unsupported providers.
- **OpenAI Responses WebSocket**: used automatically on the public `api.openai.com/v1/responses` endpoint for thread continuations (`store: false`); falls back to HTTP/SSE on failure or proxy.
- **Compaction**: continues the live conversation to reuse the prompt cache when the provider reported at least half of the last prompt as cached and the cache is probably still live; otherwise sends the conversation as text. An unusable reply triggers a second, possibly billed, request. Never used with GitHub Copilot.
- **Context overflow**: when a provider rejects a turn because the context window is full, zut compacts the session and continues the turn, at most three times per turn. It gives up with the provider's error if the compacted turn still does not fit, or if the session holds a single message. A conversation too long to summarize loses its middle part, in up to three summary requests.
- **Cross-model switching**: switching models or providers mid-session omits foreign encrypted reasoning/thought signatures from outgoing requests without altering stored history.
