# zut providers

zut ships with built-in providers and a model catalog. You can select models
with `/model`, list them with `zut --list-models`, and add private models in
`$ZUT_HOME/models.json`.

## HTTP proxy

Set one global proxy for zut-managed HTTP and HTTPS traffic with the `http_proxy` key in `$ZUT_HOME/config.json`:

```json
{
  "http_proxy": "http://127.0.0.1:7890"
}
```

zut applies this setting at startup. Existing `HTTP_PROXY`, `HTTPS_PROXY`, `http_proxy`, and `https_proxy` environment variables take precedence for their corresponding protocol. Standard `NO_PROXY` and `no_proxy` bypass lists remain effective. Restart zut after changing the setting.

`config.json` is not a credential store. If the proxy URL contains a username or password, prefer setting the proxy environment variables in a protected shell or service configuration rather than saving those credentials in `config.json`.

## Login methods

Use `/login` in interactive mode. Type in either provider picker to filter the list by provider ID or display name.

- `api key`: stores an API key in `$ZUT_HOME/auth.json` when the provider uses a normal key.
- `subscription`: stores OAuth credentials for subscription-backed providers.

Use `/logout` to remove stored credentials.

Some providers need more than a single pasted key. For those providers,
`/login` shows setup instructions instead of opening a localhost browser form.
This avoids broken browser flows in SSH, containers, and `kubectl exec`
sessions.

### Command-backed API keys

A provider can obtain its API key from a password manager or another local program. Configure this directly in `$ZUT_HOME/auth.json`:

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

Custom provider credentials use the same object under `additional_api_key_creds`:

```json
{
  "additional_api_key_creds": {
    "my-company": {
      "api_key_command": {
        "program": "secret-tool",
        "args": ["read", "my-company-api-key"]
      }
    }
  }
}
```

The program is started directly rather than through a shell. The timeout defaults to 120 seconds. It must write one non-empty line to stdout, with no more than 64 KiB of output. Trailing CR/LF characters are removed. Successful results stay only in process memory and are reused until zut exits.

Command-backed credentials count as logged in without being executed. zut materializes one only when selecting that provider; background model discovery skips it. `/login` with a normal key replaces the command, while `/logout` clears it. Because `auth.json` can cause program execution, keep it user-writable only and do not use files from untrusted sources.

Setup-instruction providers:

- Amazon Bedrock
- Google Vertex AI
- Cloudflare Workers AI
- Cloudflare AI Gateway
- Azure OpenAI Responses

## Subscription providers

These providers support subscription login:

| Provider | Notes |
| --- | --- |
| Anthropic | Claude Pro/Max OAuth credentials. |
| OpenAI Codex | ChatGPT Plus/Pro Codex subscription route. Separate from the OpenAI API-key provider. |
| Kimi | Kimi subscription login. |
| xAI | SuperGrok or X Premium device-code login. The browser URL is prefilled with the device code. |
| GitHub Copilot | GitHub Copilot token flow. |
| Mistral | Mistral OIDC subscription login (`auth.mistral.ai` loopback callback on `127.0.0.1:8766`). |

OAuth tokens are stored in `$ZUT_HOME/auth.json` and refreshed when refresh is
available.

Anthropic offers browser callback and copy-code login as separate choices.
With Anthropic OAuth, MCP resource helpers use Claude Code wire names while
zut retains `mcp_list_resources` and `mcp_read_resource` in tools and sessions.
API-key requests retain the zut names. OAuth acceptance and billing remain
controlled by Anthropic; a successful request does not guarantee subscription
coverage.

With Anthropic OAuth, the main session requests a 1-hour prompt cache, like
the Claude Code CLI, so a pause of more than five minutes does not rewrite the
cached conversation. Subagents, the advisor, and API-key requests keep the
default 5-minute cache, because 1-hour cache writes cost more.

Compaction tries to reuse the prompt cache with any provider that reports at
least half of the last turn's prompt as cached. The summary request then
continues the live conversation with one more message, so the provider can read
most of it from its cache. A cache hit is likely, not guaranteed. zut sends the
conversation as text in a separate request instead when:

- the reply is not a complete summary, or the provider rejects that request.
  Known rate-limit, quota, login, and outage errors are reported instead. The
  second request can be billed on top of the first;
- the provider reports no caching, or too little;
- the cache has probably expired (30 seconds before 5 minutes, or before the 1
  hour described above);
- the model, settings, or earlier messages changed, or the session was just
  resumed;
- the provider is GitHub Copilot, where a rejected reply would cost a second
  premium request.

With Anthropic OAuth or OpenAI Codex, the status above the input shows the
remaining weekly allowance (`weekly N%`). zut reads it from the rate-limit data each
provider sends with a model response: Anthropic's
`anthropic-ratelimit-unified-*` headers, and Codex's `x-codex-*` headers or
`codex.rate_limits` WebSocket frame. No extra request is made; the meter
stays hidden until a response reports a weekly window.

Browser login for Anthropic, OpenAI Codex, and Mistral also accepts a pasted
callback URL or code using the same authorization transaction; it does not start
a second login. A supplied state must match the pending transaction. Escape
cancels the pending flow. OpenAI Codex and Mistral require the browser callback
transaction and have no standalone manual-code login.

With Mistral OAuth, zut authenticates API requests with the OIDC ID token and
automatically discovers your organization and workspace from
`/v1/users/me/workspaces` to populate `x-external-organization-id` and
`x-external-workspace-id`. Set `MISTRAL_ORGANIZATION_ID` / `MISTRAL_WORKSPACE_ID`
(or `VIBE_CLI_OIDC_ORGANIZATION_ID` / `VIBE_CLI_OIDC_WORKSPACE_ID`) to override
the discovered tenant.

### GitHub Copilot

Copilot uses the account's short-lived inference token. Claude models use the
Anthropic Messages API with Copilot Bearer authentication, without Claude Code
identity headers. Newer GPT, Grok, and MAI models use Responses; Gemini and Kimi use Chat Completions
without `reasoning_effort`. Requests carry user/agent initiator metadata and an
image request header when appropriate.

Authenticated model discovery filters the runtime catalog by picker visibility,
policy state, and tool-call support. The individual-account endpoint may fall
back to explicitly enabled policies when no eligible picker entries exist;
other endpoints cannot. Zut never enables policies automatically. Availability
is a selection aid, not an authorization guarantee, and remains in memory rather
than the shared model cache. Failed discovery retains the previous snapshot.
Background discovery does not run command-backed credentials. Until discovery
succeeds, the static catalog is visible. Existing sessions and explicit model
selection still resolve catalog metadata for models hidden from the picker.

Discovery also adds available models missing from the static catalog, built
from the advertised name, token limits, endpoints, and reasoning efforts.
The advertised endpoint selects the API: Messages, then Responses, then Chat
Completions. The context window uses the prompt limit when it is smaller.
Models without token limits are not added. Static entries keep their curated
metadata, and added models show no pricing. A saved Copilot model that is not
in the static catalog triggers one discovery at startup, with the resolved
credential, before zut falls back to the default. An explicit `--model` does
not trigger it. If that discovery fails, the fallback applies to the session
only and the saved model is kept, so the fallback warning repeats until a
discovery succeeds or you pick another model. Once that snapshot loads, the
background refresh does not replace it for the rest of the process.

The default Copilot model is `claude-sonnet-5`. User model overrides retain
Copilot protocol defaults unless an explicit API or `reasoningLevelMap` overrides
them. For Copilot rows, the `anthropic` and `openai` API aliases select Messages
and Chat Completions respectively. Claude 4.5/4.6 rows use explicit thinking
budgets. The retired
`mai-code-1-flash-picker` is not in the static catalog; `mai-code-1.1-flash` is.

Copilot also includes `claude-opus-5.5` and `claude-sonnet-5.5`, both with
adaptive thinking that remains enabled at the lowest effort. GPT-6 Astra,
Sol, and Luna use Responses and support native `max` reasoning.

The October 2026 models.dev refresh adds Haiku 5.5, Gemini 4 Argon, GPT-5.4
nano, GPT-6.1 Sol/Terra, and Grok 4.7. New snapshot-only rows use zero token
prices (subscription billing is plan-specific); existing token prices are retained.

Models absent from both models.dev and the upstream catalog are removed:
`claude-opus-4.5`, `claude-opus-4.6`, `claude-sonnet-4.5`, `gemini-2.5-pro`, `gemini-3-flash-preview`, `gemini-3.1-pro-preview`, `gpt-4.1`, `gpt-4o`, `gpt-5.2`, `gpt-5.2-codex`, `grok-code-fast-1`.

Source disagreements remain **uncertain** and are retained: Sonnet 4.6 is
models.dev-only; Opus 4.8 Fast is upstream-only. models.dev marks Opus 4.7,
Gemini 3.5/3.6/3.7 Flash, GPT-5 mini, GPT-5.4/5.4 mini/5.5, and Kimi K2.7
Code deprecated, but upstream still lists them. The already-retired MAI-Code-1
picker remains excluded (upstream still lists it; models.dev does not).
Account discovery remains the final picker filter; user overrides can supply
metadata for retired models needed by existing sessions.

## API-key providers

These providers can use environment variables. Simple API-key providers can
also be configured through `/login`. Providers that require extra cloud setup
show instructions and should be configured with environment variables.

| Provider | Environment variable | Stored key |
| --- | --- | --- |
| Anthropic | `ANTHROPIC_API_KEY` | `anthropic` |
| OpenAI | `OPENAI_API_KEY` | `openai` |
| OpenAI Responses | `OPENAI_API_KEY` | `openai-responses` |
| Kimi | `KIMI_API_KEY` or `MOONSHOT_API_KEY` | `kimi` |
| Google Gemini | `GEMINI_API_KEY` or `GOOGLE_API_KEY` | `google` |
| DeepSeek | `DEEPSEEK_API_KEY` | `deepseek` |
| Ollama Cloud | `OLLAMA_API_KEY` | `ollama` |
| Moonshot AI | `MOONSHOT_API_KEY` | `moonshotai` |
| Moonshot AI China | `MOONSHOT_API_KEY` | `moonshotai-cn` |
| Groq | `GROQ_API_KEY` | `groq` |
| xAI | `XAI_API_KEY` | `xai` |
| Cerebras | `CEREBRAS_API_KEY` | `cerebras` |
| Together AI | `TOGETHER_API_KEY` | `together` |
| Hugging Face | `HF_TOKEN` | `huggingface` |
| OpenRouter | `OPENROUTER_API_KEY` | `openrouter` |
| Mistral | `MISTRAL_API_KEY` | `mistral` |
| ZAI | `ZAI_API_KEY` | `zai` |
| Xiaomi MiMo | `XIAOMI_API_KEY` | `xiaomi` |
| Xiaomi Token Plan Amsterdam | `XIAOMI_TOKEN_PLAN_AMS_API_KEY` | `xiaomi-token-plan-ams` |
| Xiaomi Token Plan China | `XIAOMI_TOKEN_PLAN_CN_API_KEY` | `xiaomi-token-plan-cn` |
| Xiaomi Token Plan Singapore | `XIAOMI_TOKEN_PLAN_SGP_API_KEY` | `xiaomi-token-plan-sgp` |
| MiniMax | `MINIMAX_API_KEY` | `minimax` |
| MiniMax China | `MINIMAX_CN_API_KEY` or `MINIMAX_API_KEY` | `minimax-cn` |
| Fireworks | `FIREWORKS_API_KEY` | `fireworks` |
| Vercel AI Gateway | `AI_GATEWAY_API_KEY` | `vercel-ai-gateway` |
| OpenCode Zen | `OPENCODE_API_KEY` | `opencode` |
| OpenCode Go | `OPENCODE_API_KEY` | `opencode-go` |
| GitHub Copilot token | `COPILOT_GITHUB_TOKEN` or `GITHUB_COPILOT_TOKEN` | `github-copilot` |
| Cloudflare Workers AI | `CLOUDFLARE_API_KEY` | `cloudflare-workers-ai` |
| Cloudflare AI Gateway | `CLOUDFLARE_API_KEY` | `cloudflare-ai-gateway` |
| Azure OpenAI Responses | `AZURE_OPENAI_API_KEY` | `azure-openai-responses` |

Example:

```bash
export OPENROUTER_API_KEY=...
zut --provider openrouter
```

### Ollama local vs Cloud

The `ollama` provider serves both local and Cloud models over the OpenAI-compatible `/v1` API. Secrets are sent only as `Authorization: Bearer` headers, never in URLs or logs.

- No key: `http://localhost:11434`, no auth (local models).
- Real key (`--api-key`, `OLLAMA_API_KEY`, or `/login` → Ollama) with no explicit endpoint: `https://ollama.com/v1` (Cloud models).
- `--base-url` always wins; a `baseUrl` in `models.json` (model- or provider-level) wins over the automatic default.

### OpenCode Go model catalog

OpenCode Go is synchronized instead of using a hand-maintained model list. When
`OPENCODE_API_KEY` or a configured OpenCode Go credential is available, zut
reads the model IDs published by
[`https://opencode.ai/zen/go/v1/models`](https://opencode.ai/zen/go/v1/models)
and enriches them with names, limits, prices, reasoning options, and adapter
metadata from the [Models.dev JSON API](https://models.dev/api.json), which
powers the [OpenCode Go provider page](https://models.dev/providers/opencode-go/).
The published list is authoritative for the catalog and picker, but it is not
an entitlement check: consent, regional eligibility, quota, and account policy
can still reject an inference request.

Models.dev adapter metadata selects the wire protocol for each model:
`@ai-sdk/openai` uses OpenAI Responses, `@ai-sdk/openai-compatible` uses Chat
Completions, and `@ai-sdk/anthropic` uses Anthropic Messages. If that metadata
is unavailable, zut keeps the published model ID and uses only its narrow
bootstrap fallback; protocol compatibility cannot be guaranteed until the
metadata is available. An explicit unsupported adapter fails with an
unsupported-protocol error instead of silently choosing Chat Completions.
Explicit and discovered base URLs remain the credential-scoped gateway
endpoint; public metadata does not redirect requests to another host.

The merged catalog is cached in `$ZUT_HOME/models-cache.json` for 24 hours;
OpenCode Go entries are scoped to both the credential fingerprint and endpoint.
`--list-models` waits for a refresh when the cache is stale, while SDK runtimes
load matching cached metadata before resolving. Synchronous refreshes resolve
configured `api_key_command` credentials; unsolicited startup refreshes leave
those commands untouched.

## Fast mode

Use `/fast` or `/settings` to enable **fast mode** for subsequent model calls.
The setting is off by default and is stored as `fast_mode` in
`$ZUT_HOME/config.json`.

Fast mode currently requests OpenAI's Fast service tier for OpenAI Chat,
OpenAI Responses, and OpenAI Codex requests. Enabling it while using another
provider currently returns an error instead of silently changing that provider's
request. Subagent children inherit the setting from their parent unless their
profile sets `fastMode` explicitly.

## GPT-6 Astra

`gpt-6-astra` is available through `openai` (Responses API with an API key)
and `openai-codex` (ChatGPT subscription). Both catalog entries deliberately
use a **500,000-token working context budget**, rather than the larger advertised
maximum, and retain a 128,000-token maximum output. Native reasoning efforts
`low`, `medium`, `high`, `xhigh`, and `max` are supported. Selecting reasoning off
omits the effort parameter; it does not disable Astra's reasoning.

Standard API rates per million tokens are $10 input, $50 output, $1 cache reads,
and $12.50 cache writes. Above **272,000 total input tokens**, including cache
reads and writes, rates for the entire request become $20 input, $75 output,
$2 cache reads, and $25 cache writes. The 500k working budget does not avoid
this pricing tier. Codex catalog dollar estimates use these API-equivalent
rates, not subscription billing or quota measurements.

Sources: [Astra model specifications](https://developers.openai.com/api/docs/models/gpt-6-astra)
and [prompt caching](https://developers.openai.com/api/docs/guides/prompt-caching).

## GPT-6.1 Sol

`gpt-6.1-sol` is available through `openai` (Responses API) and `openai-codex`
with the same 500,000-token working budget, 128,000-token maximum output, and
native reasoning efforts `low` through `max` as Astra.

Standard API rates per million tokens are $2 input, $10 output, $0.10 cache
reads, and $2.50 cache writes. Above 272,000 total input tokens, the whole
request is billed at $4 input, $15 output, $0.20 cache reads, and $5 cache
writes.

Source: [GPT-6.1 Sol model specifications](https://developers.openai.com/api/docs/models/gpt-6.1-sol).

## GPT-6.2 Astra and Sol

`gpt-6.2-astra` and `gpt-6.2-sol` are available through `openai` (Responses
API) and `openai-codex` with the same 500,000-token working budget,
128,000-token maximum output, and native reasoning efforts `low` through `max`
as GPT-6 Astra.

Standard API rates per million tokens:

| Model | Input | Output | Cache read | Cache write | Above 272k input |
|---|---|---|---|---|---|
| `gpt-6.2-astra` | $8 | $40 | $0.40 | $10 | $16 / $60 / $0.80 / $20 |
| `gpt-6.2-sol` | $2 | $10 | $0.10 | $2.50 | $4 / $15 / $0.20 / $5 |

Above 272,000 total input tokens, the whole request is billed at the higher
rates.

Sources: [GPT-6.2 Astra](https://developers.openai.com/api/docs/models/gpt-6.2-astra),
[GPT-6.2 Sol](https://developers.openai.com/api/docs/models/gpt-6.2-sol), and
[pricing](https://developers.openai.com/api/docs/pricing).

## GPT-6.3 Astra

`gpt-6.3-astra` is available through `openai` (Responses API) and
`openai-codex` with the same working budget, maximum output, reasoning efforts,
and rates as `gpt-6.2-astra`. zut sends a fixed reasoning effort; it does not
use OpenAI's persistent reasoning mode.

Source: [GPT-6.3 Astra](https://developers.openai.com/api/docs/models/gpt-6.3-astra).

## Session identity and caching

zut supplies every provider request with a root cache identity, a
conversation-thread identity, and a per-prompt turn ID. They are opaque local
correlations; adapters translate them only when their exact provider, model,
and endpoint declaration supports it. Resident children share the root cache
identity but retain distinct thread identities. The OpenAI/Codex Responses
route uses the root identity as `prompt_cache_key`; declared Codex routes also
receive their documented session and thread routing headers. OpenCode Go
requests identify zut with `x-opencode-client` and `User-Agent`, use the stable
thread (or root cache) ID as `x-opencode-session`, and use the turn ID as
`x-opencode-request`. A generic OpenAI-compatible endpoint never receives
these extensions merely because it accepts an OpenAI-shaped request. JSON
event mode also reports sanitized cache diagnostics (`eligible`, `mode`,
`transport`, and `continuation`). `eligible`
is a conservative local prompt-length estimate; OpenAI performs the authoritative
tokenization and cache decision. These records never include prompts, durable
IDs, request bodies, or credentials.

When a provider reports cache detail, zut displays cache-read hit rate as
`cache reads / cache-reporting prompt input`. A shown `0%` is a confirmed
cache miss; no percentage means the provider or historical session did not
report cache detail. Cache writes remain separate from that hit rate. Provider
retention and eviction, request routing, and OpenAI's 1,024-token eligibility
minimum can still produce a miss even when the stable prefix is unchanged.

On the official public OpenAI Responses endpoint, GPT-5.6 and GPT-6.x
requests include an explicit cache breakpoint after the stable instruction/tool
prefix while retaining implicit caching for conversation history. The Codex
subscription route and custom Responses endpoints do not receive these explicit
cache controls. Changing request-level reasoning effort can still disrupt prefix
reuse: zut does not yet send cache-preserving `configuration_update` items.

### OpenAI Responses WebSocket mode

For the exact public endpoint `https://api.openai.com/v1/responses`, zut uses
the Responses API WebSocket mode for the OpenAI Responses route. It keeps one
connection per conversation thread, sends one `response.create` at a time,
and continues the most recent completed response with `previous_response_id`
only when the complete response-context configuration and prior input prefix
match exactly, including the completed assistant output that precedes a new
suffix. Compatible continuations send only new tool or user input.
The request uses `store:false`; its only provider-specific handshake header is
`Authorization: Bearer ...`, never the
ChatGPT/Codex account, routing, or session headers.

The capability is deliberately not inherited by `--base-url`, compatible
providers, Azure, or the ChatGPT Codex subscription endpoint. Those clients
continue to use their declared HTTP/SSE contracts. A request without a logical
session ID, a failed WebSocket setup,
an injected nonstandard RoundTripper, or a configured proxy falls back to
HTTP/SSE with the same logical session/cache identity. Cancellation closes
only the active session socket; a normally completed turn keeps it warm for
the next continuation.

### Responses explicit continuation

When a Responses completion carries an explicit `end_turn:false`, zut treats the finished inference as a continuation (`turn_end` with `stop:"continue"`) and issues another model call in the same turn, reusing its request context, guards, usage accounting, and queued-input boundary. Tool calls still take precedence over the signal, and errors or cancellation never become continuations. A missing, null, or true `end_turn` keeps the existing behavior and ends the turn.

### Responses reasoning replay

You can switch models or providers within the same session. Assistant text and tool exchanges remain available; encrypted reasoning and thought signatures from a different provider or model are omitted from outgoing requests without editing session history. Switching back allows the matching model to replay its own metadata.

Responses requests run with `store:false`, so only reasoning blocks with an encrypted payload and a valid Responses item ID (when present) are replayed. Session loading recovers message provenance from the provider/model metadata recorded alongside turns. Older compacted messages without provenance retain best-effort replay; malformed reasoning IDs are omitted.

## Local llama.cpp router

The `llama.cpp` provider connects to a multi-model router and is separate from the `ollama` provider. Ollama normally uses `http://localhost:11434`; entering that URL for llama.cpp management produces a 404 because Ollama does not implement the router endpoints.

Install a current llama.cpp build. On macOS:

```bash
brew install llama.cpp
# use `brew upgrade llama.cpp` for an existing installation
```

Start `llama-server` without `--model`, `-m`, or `-hf`. Those flags select one model and disable the router behavior zut expects.

```bash
mkdir -p ~/llama-models

llama-server \
  --models-dir ~/llama-models \
  --no-models-autoload \
  --jinja \
  --host 127.0.0.1 \
  --port 8080 \
  -ngl 999 \
  -c 32768
```

This configuration discovers GGUF files below `~/llama-models`, leaves model loading under explicit user control, enables chat templates, requests GPU offload, and sets a 32K context. Tune the GPU layers and context size for the available memory.

Check the management API before opening zut:

```bash
curl http://127.0.0.1:8080/health
curl http://127.0.0.1:8080/models
```

`/models` must return JSON with a `data` array. A 404 indicates the wrong URL, an older server build, or single-model mode.

To save the connection, run `/login`, choose `api key`, and select `llama.cpp`. Enter `http://127.0.0.1:8080`, without `/v1`, followed by an optional bearer key. zut validates the URL and stores both values in `$ZUT_HOME/auth.json`. Environment variables override the saved connection:

```bash
export LLAMA_BASE_URL=http://127.0.0.1:8080
export LLAMA_API_KEY=optional-secret
```

If a key is configured, start the router with the same `--api-key` value. A server bound only to `127.0.0.1` normally does not need authentication.

After login, `/llama` becomes visible. It shows model state, searches Hugging Face for GGUF repositories, offers available quantizations, reports download and load progress, and explicitly loads or unloads models. Press `d` on a router-downloaded cache model to ask the router to remove it after confirmation. Models discovered through `--models-dir` or a preset are not removable through the router API and must be deleted from their configured source. Some llama.cpp versions retain shared Hugging Face repository artifacts such as `mmproj` files after removing the selected GGUF; remove that repository's cache directory manually if those artifacts are no longer needed. `HF_TOKEN` raises Hugging Face API limits and may be required for repository metadata. For gated files, approve access first and provide the authorized token to the `llama-server` process because the router performs the download.

Opening `/model` refreshes the router and displays its loaded models under provider `llama.cpp`. Unloaded models cannot handle inference and therefore remain exclusive to `/llama` until loaded. Inference is sent to the router's derived `/v1` endpoint.

Ollama downloads are stored in Ollama's internal layout and do not automatically become llama.cpp models. Obtain a GGUF copy through `/llama` or place GGUF files under `~/llama-models`, then restart the router after adding files manually.

## Cloud providers

### Amazon Bedrock

Bedrock is configured with AWS credentials, not a generic zut API-key entry.
Use one of these credential sources:

```bash
# AWS profile
export AWS_PROFILE=your-profile

# IAM access keys
export AWS_ACCESS_KEY_ID=AKIA...
export AWS_SECRET_ACCESS_KEY=...
export AWS_SESSION_TOKEN=... # only for temporary credentials

# Bedrock API key bearer token
export AWS_BEARER_TOKEN_BEDROCK=bedrock-api-key-...

# Region
export AWS_REGION=us-east-1
```

ECS task roles, IRSA, and other AWS SDK credential-chain sources are also
supported.

Example:

```bash
AWS_BEARER_TOKEN_BEDROCK=bedrock-api-key-... AWS_REGION=us-east-1 \
  zut --provider amazon-bedrock --model anthropic.claude-sonnet-4-5-20250929-v1:0
```

Some Bedrock models require regional inference-profile IDs for on-demand
throughput, such as `us.` or `eu.` prefixed model IDs. zut rewrites known
families automatically where possible. Claude Opus 5 uses
`global.anthropic.claude-opus-5`; zut maps the bare foundation-model ID to that
global profile and supports its adaptive reasoning levels. Explicit profile IDs
and ARNs are left unchanged.

### Google Vertex AI

Vertex can use a Google API key when available:

```bash
export GOOGLE_CLOUD_API_KEY=...
zut --provider google-vertex
```

For service-account or application-default credentials, set the standard
Google environment variables used by your deployment.

### Cloudflare AI Gateway

Cloudflare AI Gateway needs a Cloudflare token plus account and gateway IDs:

```bash
export CLOUDFLARE_API_KEY=...
export CLOUDFLARE_ACCOUNT_ID=...
export CLOUDFLARE_GATEWAY_ID=...
zut --provider cloudflare-ai-gateway
```

### Cloudflare Workers AI

Workers AI needs a Cloudflare token and account ID:

```bash
export CLOUDFLARE_API_KEY=...
export CLOUDFLARE_ACCOUNT_ID=...
zut --provider cloudflare-workers-ai
```

### Azure OpenAI Responses

```bash
export AZURE_OPENAI_API_KEY=...
export AZURE_OPENAI_BASE_URL=https://your-resource.openai.azure.com
export AZURE_OPENAI_API_VERSION=v1 # optional, v1 is the default
zut --provider azure-openai-responses
```

The provider uses Azure's Responses API. If deployment names differ from zut
model IDs, map them without changing the catalog:

```bash
export AZURE_OPENAI_DEPLOYMENT_NAME_MAP='gpt-5.6-luna=luna-preview,gpt-5.6-sol=sol-preview'
```

## Auth file

Credentials are stored in `$ZUT_HOME/auth.json` with user-only permissions
when zut creates the file.

Example:

```json
{
  "anthropic": { "api_key": "sk-ant-..." },
  "openai": { "api_key": "sk-..." },
  "google": { "api_key": "..." },
  "additional_api_key_creds": {
    "openrouter": { "api_key": "..." },
    "mistral": { "api_key": "..." }
  }
}
```

The top-level keys are used for providers with dedicated credential fields.
Other API-key providers are stored under `additional_api_key_creds`. Prefer
`/login` so zut writes the correct schema.

## Custom providers and models

Use `$ZUT_HOME/models.json` for private models, deployment aliases, local
servers, or OpenAI-compatible gateways that are not in the built-in catalog.
User entries override built-in entries with the same provider and model ID, and
adding a `models.json` no longer hides the built-in catalog: your entries are
merged on top of the baked-in and live-discovered models.

A top-level provider key that is not a built-in id defines a custom provider.
Give it a provider-level `baseUrl` and an `api` wire format (`openai` for
OpenAI-compatible Chat Completions, the default, `openai-responses` for the
OpenAI Responses API, or `anthropic` for the Anthropic Messages API). A
model-level `baseUrl` overrides the provider-level one for that model, and an
unknown `api` value falls back to `openai` with a warning.

```json
{
  "providers": {
    "my-company": {
      "baseUrl": "https://llm.mycompany.com/v1",
      "api": "openai",
      "models": [
        { "id": "company-llm-v2", "name": "Company LLM v2" }
      ]
    }
  }
}
```

Custom providers are first-class: they appear in `--list-models`, `/model`, and
`/login`. `models.json` never stores secrets. For authenticated endpoints, supply
the key through `/login`, `--api-key`, or a derived environment variable in upper
snake case, so `my-company` reads `MY_COMPANY_API_KEY`. Custom endpoints with a
configured base URL can also run without a key. Set `"auth": "none"` on a custom
provider to ignore inherited, CLI, environment, and stored credentials, including
command-backed keys, for inference and discovery. Use this only with trusted
keyless endpoints. Built-in providers retain their own authentication rules;
setting `auth: "none"` on a built-in provider is ignored with a warning.

Custom provider keys are accepted and stored without a verification probe,
because many self-hosted gateways do not expose a model-list endpoint; an invalid
key surfaces on the first model call.

To retrieve this custom provider's key from a password manager, add a matching
entry to `$ZUT_HOME/auth.json`:

```json
{
  "additional_api_key_creds": {
    "my-company": {
      "api_key_command": {
        "program": "op",
        "args": ["read", "op://Work/OpenAI/credential"],
        "timeout_ms": 120000
      }
    }
  }
}
```

The provider IDs in `models.json` and `auth.json` must match. Then select the
custom model directly:

```sh
zut --provider my-company --model company-llm-v2
```

### Custom model discovery

Set `"discover": true` at the custom provider level to list models from its
OpenAI-style `/models` endpoint. Discovery is off by default and requires a
provider-level `baseUrl`; static model entries override discovered metadata.
For a local keyless server:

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

Zut requests `<baseUrl>/models`, or `<baseUrl>/v1/models` when the base has no
version suffix, with a three-second timeout and an eight-MiB response limit.
The response must contain `{"data": [{"id": "model-id"}]}`. Discovery trusts IDs
only: default metadata is 32,768 context tokens, 4,096 output tokens, zero pricing,
and no reasoning controls. IDs containing `embed` are skipped. Configure explicit
model metadata to raise limits or enable reasoning. Discovery always verifies
TLS certificates; `--insecure` and the saved insecure setting apply to inference,
not discovery. For self-signed servers, install a trusted certificate chain.

Discovery runs in the background at startup and when `/model` opens. Launching
with an unknown model from a discovery-enabled provider probes only that
selected provider, without touching other providers' endpoints or key commands.
`/model` refreshes configured llama.cpp and custom catalogs with independent three-second
timeouts and still opens the picker if a refresh fails, showing the error.
Lists stay in memory, separate from the cloud model cache. Failed refreshes
retain the previous provider snapshot. Background discovery never executes an
`api_key_command` and skips a provider whose only key is command-backed; an
explicit refresh may execute that command. The refresh budget also bounds the
key command; a slow or interactive password-manager prompt can time out.
Environment or stored keys are used when available unless `auth` is `none`; no
key is required for a keyless server. If an explicitly selected custom model is
unknown and discovery fails, inference can still attempt it with the existing
128,000-context / 16,384-output fallback. Configure static model limits to avoid
relying on either fallback.

## Credential resolution

For each request, zut checks credentials in this order:

1. Explicit CLI key, such as `--api-key`.
2. Provider-specific environment variables (including derived custom-provider
   variables such as `MY_COMPANY_API_KEY`).
3. `$ZUT_HOME/auth.json`, including custom provider keys saved by `/login`.

`models.json` itself never stores credentials; it only describes models and
their endpoints.

Bedrock then uses the AWS SDK credential chain for the actual request.
