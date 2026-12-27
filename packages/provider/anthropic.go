package provider

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

const anthropicDefaultBaseURL = "https://api.anthropic.com"
const anthropicAPIVersion = "2023-06-01"

// anthropicMessagesURL builds the Messages endpoint for an API root. A base
// URL that already ends in a numeric version (for example /v1) gets
// /messages appended directly; a bare or provider-specific root gets the
// conventional /v1/messages suffix.
func anthropicMessagesURL(baseURL string) string {
	baseURL = strings.TrimRight(baseURL, "/")
	if versionSegmentSuffix.MatchString(baseURL) {
		return baseURL + "/messages"
	}
	return baseURL + "/v1/messages"
}

// Stealth identity used when talking to Anthropic via subscription OAuth.
// These values mimic the official Claude Code CLI so Anthropic's edge
// accepts the request; diverging from them causes 429 rate_limit_error
// or 403 on the very first request.
const (
	claudeCodeVersion  = "2.1.318"
	claudeCodeIdentity = "You are Claude Code, Anthropic's official CLI for Claude."
)

// Claude Code's canonical tool names. OAuth requests use these wire aliases;
// local registry and session names remain unchanged. In particular, sending
// the resource helpers as mcp_list_resources or mcp_read_resource triggers
// Anthropic's third-party extra-usage rejection even with valid OAuth.
var claudeCodeToolNames = map[string]string{
	"read":               "Read",
	"write":              "Write",
	"edit":               "Edit",
	"bash":               "Bash",
	"grep":               "Grep",
	"glob":               "Glob",
	"mcp_list_resources": "ListMcpResourcesTool",
	"mcp_read_resource":  "ReadMcpResourceTool",
}

func toClaudeCodeToolName(name string) string {
	if cc, ok := claudeCodeToolNames[strings.ToLower(name)]; ok {
		return cc
	}
	return name
}

func fromClaudeCodeToolName(name string, tools []Tool) string {
	lower := strings.ToLower(name)
	for _, t := range tools {
		if strings.ToLower(toClaudeCodeToolName(t.Name)) == lower {
			return t.Name
		}
	}
	return name
}

// anthropicClient implements Client against the Anthropic Messages API.
type anthropicClient struct {
	apiKey   string
	baseURL  string
	oauthTok string // when non-empty, send Bearer auth instead of x-api-key
	http     *http.Client

	// name overrides the default "anthropic" identity. Anthropic-Messages-
	// compatible third-party endpoints (kimi-coding, fireworks, minimax,
	// vercel-ai-gateway, etc.) set this so cost lookup / logging / image-
	// stripping logic can route on a stable provider id.
	name string

	// headers carries extra request headers (e.g. Kimi Code's X-Msh-*).
	headers map[string]string

	modelOverridesMu sync.RWMutex
	modelOverrides   map[string]Model
}

// NewAnthropic creates an Anthropic client using an API key. baseURL may be empty.
func NewAnthropic(apiKey, baseURL string) Client {
	if baseURL == "" {
		baseURL = anthropicDefaultBaseURL
	}
	return &anthropicClient{
		apiKey:  apiKey,
		baseURL: strings.TrimRight(baseURL, "/"),
		http:    newDefaultHTTPClient(),
	}
}

// NewAnthropicOAuth creates an Anthropic client using a subscription OAuth access token.
func NewAnthropicOAuth(accessToken, baseURL string) Client {
	if baseURL == "" {
		baseURL = anthropicDefaultBaseURL
	}
	return &anthropicClient{
		oauthTok: accessToken,
		baseURL:  strings.TrimRight(baseURL, "/"),
		http:     newDefaultHTTPClient(),
	}
}

func (c *anthropicClient) Name() string {
	if c.name != "" {
		return c.name
	}
	return "anthropic"
}

func (c *anthropicClient) SetModelMetadata(model Model) {
	model = cloneModel(model)
	c.modelOverridesMu.Lock()
	if c.modelOverrides == nil {
		c.modelOverrides = make(map[string]Model)
	}
	c.modelOverrides[model.ID] = model
	c.modelOverridesMu.Unlock()
}

func (c *anthropicClient) modelForRequest(id string) (Model, error) {
	id = strings.TrimSpace(id)
	c.modelOverridesMu.RLock()
	model, ok := c.modelOverrides[id]
	if ok {
		model = cloneModel(model)
	}
	c.modelOverridesMu.RUnlock()
	if ok {
		return model, nil
	}
	model, err := FindModel(c.Name(), id)
	if err != nil {
		model, err = FindModel("", id)
	}
	return model, err
}

// ---- wire types ----

type anthTextBlock struct {
	Type         string         `json:"type"` // "text"
	Text         string         `json:"text"`
	CacheControl *anthCacheCtrl `json:"cache_control,omitempty"`
}

type anthImageSource struct {
	Type      string `json:"type"` // "base64"
	MediaType string `json:"media_type"`
	Data      string `json:"data"`
}

type anthImageBlock struct {
	Type         string          `json:"type"` // "image"
	Source       anthImageSource `json:"source"`
	CacheControl *anthCacheCtrl  `json:"cache_control,omitempty"`
}

type anthToolUseBlock struct {
	Type         string          `json:"type"` // "tool_use"
	ID           string          `json:"id"`
	Name         string          `json:"name"`
	Input        json.RawMessage `json:"input"`
	CacheControl *anthCacheCtrl  `json:"cache_control,omitempty"`
}

type anthToolResultBlock struct {
	Type         string          `json:"type"` // "tool_result"
	ToolUseID    string          `json:"tool_use_id"`
	Content      json.RawMessage `json:"content"` // string or array of blocks
	IsError      bool            `json:"is_error,omitempty"`
	CacheControl *anthCacheCtrl  `json:"cache_control,omitempty"`
}

type anthCacheCtrl struct {
	Type string `json:"type"` // "ephemeral"
	TTL  string `json:"ttl,omitempty"`
}

type anthMessage struct {
	Role    string        `json:"role"`
	Content []interface{} `json:"content"`
}

type anthSystemBlock struct {
	Type         string         `json:"type"` // "text"
	Text         string         `json:"text"`
	CacheControl *anthCacheCtrl `json:"cache_control,omitempty"`
}

type anthTool struct {
	Name         string          `json:"name"`
	Description  string          `json:"description,omitempty"`
	InputSchema  json.RawMessage `json:"input_schema"`
	CacheControl *anthCacheCtrl  `json:"cache_control,omitempty"`
}

type anthThinking struct {
	// Type is "enabled" for budget-based thinking (Opus 4.6 and
	// earlier) or "adaptive" for adaptive-thinking models (Opus 4.7+).
	Type string `json:"type"`
	// BudgetTokens is only sent for Type=="enabled". Adaptive models
	// reject it (400), so it is omitted for them.
	BudgetTokens int `json:"budget_tokens,omitempty"`
}

// anthOutputConfig carries the effort knob used by adaptive-thinking
// models to control reasoning depth ("low"|"medium"|"high"|"xhigh").
type anthOutputConfig struct {
	Effort string `json:"effort,omitempty"`
}

type anthRequest struct {
	Model        string            `json:"model"`
	MaxTokens    int               `json:"max_tokens"`
	System       []anthSystemBlock `json:"system,omitempty"`
	Messages     []anthMessage     `json:"messages"`
	Tools        []any             `json:"tools,omitempty"`
	Temperature  *float32          `json:"temperature,omitempty"`
	Thinking     *anthThinking     `json:"thinking,omitempty"`
	OutputConfig *anthOutputConfig `json:"output_config,omitempty"`
	Stream       bool              `json:"stream"`

	// advisorBeta requests the advisor beta header. Not serialized.
	advisorBeta bool
	// cacheTTLBeta requests the extended cache TTL beta header. Not serialized.
	cacheTTLBeta bool
	// sent is the transcript after server-block filtering, i.e. what the
	// wire request carries. Not serialized.
	sent []Message
}

// anthropicExtendedCacheTTLBeta enables the 1h cache_control ttl, as the
// Claude Code CLI sends whenever it requests one.
const anthropicExtendedCacheTTLBeta = "extended-cache-ttl-2025-04-11"

// claudeSubscription reports whether requests go to Anthropic's own API with
// a Claude subscription (OAuth) token. Subscription-only features, the 1h
// cache TTL and the allowance headers, are limited to it: a custom gateway
// using the anthropic provider id may neither support nor report them.
func (c *anthropicClient) claudeSubscription() bool {
	return c.oauthTok != "" && c.firstPartyAnthropic() && anthropicMessagesURL(c.baseURL) == anthropicMessagesURL(anthropicDefaultBaseURL)
}

// anthCacheCreation splits cache writes by TTL.
type anthCacheCreation struct {
	Ephemeral1hInputTokens int `json:"ephemeral_1h_input_tokens"`
}

// anthCacheWrite1hAdjustment returns the cost difference between 1h and 5m
// cache writes for tokens written with the 1h TTL. ComputeCost prices every
// cache write at the catalog write price, which is the 5m rate; Anthropic
// bills 1h writes at twice the input price of the same pricing tier.
func anthCacheWrite1hAdjustment(m Model, u Usage, tokens int) float64 {
	if tokens <= 0 {
		return 0
	}
	inputPrice, _, _, cacheWritePrice := effectivePrices(m, u.PromptTokens())
	return float64(tokens) * (2*inputPrice - cacheWritePrice) / 1_000_000
}

// cacheControl returns the breakpoint marker for this request. All four
// breakpoints share one TTL: Anthropic requires longer-lived breakpoints to
// precede shorter ones, so mixing lifetimes is never needed here.
func (r *anthRequest) cacheControl() *anthCacheCtrl {
	if r.cacheTTLBeta {
		return &anthCacheCtrl{Type: "ephemeral", TTL: PromptCacheTTL1h}
	}
	return &anthCacheCtrl{Type: "ephemeral"}
}

// usesAdaptiveThinking reports whether a model only supports the
// adaptive thinking mode (Opus 4.7 and later, including Opus 5). These models reject
// explicit thinking budgets and non-default sampling parameters. The
// catalog flag is authoritative; the id-substring fallback catches
// the same family when reached through an Anthropic-Messages-
// compatible proxy whose catalog row predates the flag.
func usesAdaptiveThinking(m Model) bool {
	if m.AdaptiveThinking || m.AdaptiveThinkingCompat {
		return true
	}
	id := strings.ToLower(m.ID)
	for _, marker := range []string{"opus-4-7", "opus-4.7", "opus-4-8", "opus-4.8", "opus-5", "opus.5", "sonnet-5", "fable-5"} {
		if strings.Contains(id, marker) {
			return true
		}
	}
	return false
}

// ---- request building ----

func (c *anthropicClient) buildRequest(req Request) (*anthRequest, error) {
	req.Model = strings.TrimSpace(req.Model)
	m, err := c.modelForRequest(req.Model)
	if err != nil {
		return nil, err
	}
	maxTok := req.MaxTokens
	if maxTok <= 0 {
		maxTok = m.MaxOutput
	}

	reasoning := ClampReasoningForModel(m, req.Reasoning)
	adaptive := usesAdaptiveThinking(m)
	adaptiveEffort := adaptive && !m.AdaptiveThinkingCompat

	out := &anthRequest{
		Model:     req.Model,
		MaxTokens: maxTok,
		Stream:    true,
	}
	// Anthropic's adaptive-thinking models reject non-default sampling
	// params. Compatible implementations may use the adaptive thinking type
	// while continuing to support temperature.
	if !adaptiveEffort {
		out.Temperature = req.Temperature
	}

	stableSystem, dynamicSystem, messages := systemWithDeveloperContext(req)

	// System prompt assembly differs between api-key and OAuth modes.
	// OAuth requests MUST begin with the Claude Code identity line or
	// Anthropic rejects them (429 rate_limit_error with zero tokens used).
	//
	// Cache budget: anthropic caps cache_control to 4 breakpoints per
	// request. We spend them on:
	//   1. claude-code identity (OAuth only; stable forever)
	//   2. user system prompt   (changes per-session at most)
	//   3. last tool definition (tools change rarely)
	//   4. last message block   (advances every turn)
	//
	// The identity line gets its OWN cache_control so the prefix
	// [identity] is cacheable independently of the user system
	// prompt. Without that, the cache prefix starts after block 2
	// and any drift in the user prompt (e.g. the Current date
	// line flipping at midnight) invalidates everything, including
	// the 17 identity tokens we have to re-send every request
	// forever.
	//
	// The 1h TTL is only used for first-party subscription (OAuth) requests
	// that opt in, mirroring the Claude Code CLI: 1h writes cost more than
	// 5m writes, which pays off only for long-lived interactive sessions.
	out.cacheTTLBeta = c.extendedCacheTTL(req.CacheTTL)
	if c.oauthTok != "" {
		out.System = []anthSystemBlock{{
			Type:         "text",
			Text:         claudeCodeIdentity,
			CacheControl: out.cacheControl(),
		}}
		if stableSystem != "" {
			out.System = append(out.System, anthSystemBlock{
				Type:         "text",
				Text:         stableSystem,
				CacheControl: out.cacheControl(),
			})
		}
	} else if stableSystem != "" {
		out.System = []anthSystemBlock{{
			Type:         "text",
			Text:         stableSystem,
			CacheControl: out.cacheControl(),
		}}
	}
	if dynamicSystem != "" {
		out.System = append(out.System, anthSystemBlock{Type: "text", Text: dynamicSystem})
	}

	if reasoning != "" && m.Reasoning {
		if adaptive {
			// Adaptive-thinking models decide when and how much to think and
			// reject explicit budgets. Anthropic models also accept the
			// output_config.effort extension; compatible implementations may not.
			out.Thinking = &anthThinking{Type: "adaptive"}
			if adaptiveEffort {
				if effort := AnthropicAdaptiveEffort(reasoning); effort != "" {
					out.OutputConfig = &anthOutputConfig{Effort: effort}
				}
			}
		} else {
			budget := anthropicReasoningBudget(reasoning)
			if budget > 0 {
				// Reasoning requires max_tokens > budget. Keep at least a small
				// answer budget while respecting the model's advertised output cap.
				const minAnswerTokens = 1024
				if m.MaxOutput > minAnswerTokens && budget >= m.MaxOutput {
					budget = m.MaxOutput - minAnswerTokens
				}
				out.Thinking = &anthThinking{Type: "enabled", BudgetTokens: budget}
				if out.MaxTokens <= budget {
					out.MaxTokens = budget + minAnswerTokens
					if m.MaxOutput > 0 && out.MaxTokens > m.MaxOutput {
						out.MaxTokens = m.MaxOutput
					}
				}
			}
		}
	}

	firstParty := c.firstPartyAnthropic()
	advisor := firstParty && req.Advisor != nil && strings.TrimSpace(req.Advisor.Model) != ""
	if advisor {
		// The advisor server tool goes first so the cache breakpoint stays
		// on the last client tool. Its name is never Claude-Code-mapped.
		out.Tools = append(out.Tools, anthAdvisorTool{
			Type:      anthropicAdvisorToolType,
			Name:      AdvisorToolName,
			Model:     strings.TrimSpace(req.Advisor.Model),
			MaxTokens: anthAdvisorMaxTokens(req.Advisor.MaxTokens),
		})
		out.advisorBeta = true
	}
	var clientTools []anthTool
	for _, t := range activeToolDefinitions(req.Tools, messages) {
		name := t.Name
		if c.oauthTok != "" {
			name = toClaudeCodeToolName(name)
		}
		clientTools = append(clientTools, anthTool{
			Name:        name,
			Description: t.Description,
			InputSchema: t.Schema,
		})
	}
	// Cache the last tool definition (applies cache breakpoint to the whole tools array).
	if n := len(clientTools); n > 0 {
		clientTools[n-1].CacheControl = out.cacheControl()
	}
	for _, t := range clientTools {
		out.Tools = append(out.Tools, t)
	}

	// Convert messages. Anthropic's wire format has only "user" and
	// "assistant" roles; tool_result blocks live inside user messages.
	// Some image-capable providers (for example Gemini image generation)
	// can emit assistant image blocks. Anthropic only accepts image blocks
	// in user messages, so strip assistant-side images when switching
	// providers mid-session. The saved-path TextBlock emitted beside the
	// image keeps the artifact reachable in chat.
	//
	// CRITICAL: tool_result blocks go into their OWN new user
	// message, they are NOT merged into the preceding user message.
	// Merging would mutate the prior user message's content array
	// between turn N and turn N+1: turn N caches the prefix ending at
	// [user: "read sample.ts"], turn N+1 sends
	// [user: "read sample.ts" + tool_result=...] which is a
	// different block sequence, busting the cache prefix match.
	// Anthropic's API happily accepts consecutive user messages, and
	// emitting them separately keeps each message bit-stable across
	// turns, so the cache prefix matches for the entire history up
	// to the newest block.
	messages = RepairOrphanedToolResults(messages)
	var hasServer bool
	// Without a server advisor, a client tool named "advisor" makes the API
	// reject replayed server blocks that reference that name.
	replay := firstParty && (advisor || !hasToolNamed(req.Tools, AdvisorToolName))
	messages, hasServer = prepareAnthServerBlocks(messages, replay, advisor)
	out.sent = messages
	if hasServer {
		out.advisorBeta = true
	}
	for _, msg := range messages {
		renameTools := c.oauthTok != ""
		switch msg.Role {
		case RoleUser:
			out.Messages = append(out.Messages, anthMessage{
				Role:    "user",
				Content: convertAnthContent(msg.Content, renameTools),
			})
		case RoleTool:
			out.Messages = append(out.Messages, anthMessage{
				Role:    "user",
				Content: convertAnthContent(msg.Content, renameTools),
			})
		case RoleAssistant:
			out.Messages = append(out.Messages, anthMessage{
				Role:    "assistant",
				Content: convertAnthContent(filterAnthAssistantContent(msg.Content), renameTools),
			})
		}
	}

	// Tag the LAST user message with cache_control. Spends the 4th
	// breakpoint. For prefixes under ~1024 tokens (Anthropic's
	// minimum cacheable block size for Opus), no cache is written.
	tagLastUserCache(out.Messages, out.cacheControl())

	return out, nil
}

// tagLastUserCache marks the last block of the most recent user
// message. One marker; combined with identity + systemPrompt +
// last-tool, spends Anthropic's 4-breakpoint budget.
func tagLastUserCache(msgs []anthMessage, cc *anthCacheCtrl) {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "user" {
			markLastBlockEphemeral(msgs[i].Content, cc)
			return
		}
	}
}

// markLastBlockEphemeral sets CacheControl on the last entry in blocks
// regardless of whether it's a text, image, tool_use, or tool_result.
// Each block type carries its own CacheControl pointer so we type-
// switch + reassign the slice element.
func markLastBlockEphemeral(blocks []interface{}, cc *anthCacheCtrl) {
	if len(blocks) == 0 {
		return
	}
	i := len(blocks) - 1
	switch v := blocks[i].(type) {
	case anthTextBlock:
		v.CacheControl = cc
		blocks[i] = v
	case anthImageBlock:
		v.CacheControl = cc
		blocks[i] = v
	case anthToolUseBlock:
		v.CacheControl = cc
		blocks[i] = v
	case anthToolResultBlock:
		v.CacheControl = cc
		blocks[i] = v
	}
}

func anthropicReasoningBudget(level string) int {
	return ReasoningBudget(level)
}

func filterAnthAssistantContent(blocks []Content) []Content {
	filtered := make([]Content, 0, len(blocks))
	for _, b := range blocks {
		if _, ok := b.(ImageBlock); ok {
			continue
		}
		filtered = append(filtered, b)
	}
	return filtered
}

func convertAnthContent(blocks []Content, renameTools bool) []interface{} {
	out := make([]interface{}, 0, len(blocks))
	for _, b := range blocks {
		switch v := b.(type) {
		case TextBlock:
			if v.Text == "" {
				continue
			}
			out = append(out, anthTextBlock{Type: "text", Text: v.Text})
		case ImageBlock:
			out = append(out, anthImageContent(v))
		case ToolCallBlock:
			args := v.Arguments
			if len(args) == 0 || !json.Valid(args) {
				args = json.RawMessage("{}")
			}
			name := v.Name
			if renameTools {
				name = toClaudeCodeToolName(name)
			}
			out = append(out, anthToolUseBlock{
				Type: "tool_use", ID: v.ID, Name: name, Input: args,
			})
		case ToolResultBlock:
			// Flatten content to a string if all text; else array of blocks.
			content, _ := anthBuildToolResultContent(v.Content)
			out = append(out, anthToolResultBlock{
				Type:      "tool_result",
				ToolUseID: v.CallID,
				Content:   content,
				IsError:   v.IsError,
			})
		case ServerToolBlock:
			// prepareAnthServerBlocks already removed blocks this client
			// must not replay; the survivors go out verbatim.
			out = append(out, v.Raw)
		}
	}
	return out
}

// anthImageContent returns the image block for img, or a text note when the
// image cannot be sent.
func anthImageContent(img ImageBlock) interface{} {
	data, mime, ok := anthFitImage(img.Data, img.MimeType)
	if !ok {
		return anthTextBlock{Type: "text", Text: anthOmittedImageText(data, mime)}
	}
	return anthImageBlock{
		Type: "image",
		Source: anthImageSource{
			Type:      "base64",
			MediaType: mime,
			Data:      base64.StdEncoding.EncodeToString(data),
		},
	}
}

func anthBuildToolResultContent(blocks []Content) (json.RawMessage, error) {
	onlyText := true
	var sb strings.Builder
	for _, b := range blocks {
		if tb, ok := b.(TextBlock); ok {
			if sb.Len() > 0 {
				sb.WriteString("\n")
			}
			sb.WriteString(tb.Text)
		} else {
			onlyText = false
			break
		}
	}
	if onlyText {
		if sb.Len() == 0 {
			return json.Marshal("")
		}
		return json.Marshal(sb.String())
	}
	// Array form: text + image blocks.
	arr := make([]interface{}, 0, len(blocks))
	for _, b := range blocks {
		switch v := b.(type) {
		case TextBlock:
			arr = append(arr, anthTextBlock{Type: "text", Text: v.Text})
		case ImageBlock:
			arr = append(arr, anthImageContent(v))
		}
	}
	return json.Marshal(arr)
}

// ---- streaming ----

func (c *anthropicClient) Stream(ctx context.Context, req Request) (<-chan Event, error) {
	if err := ValidateFastMode(c.Name(), req.FastMode); err != nil {
		return nil, err
	}
	wire, err := c.buildRequest(req)
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(wire)
	if err != nil {
		return nil, err
	}

	// Optional debug dump: when $ZUT_DEBUG_ANTHROPIC is a file path
	// we append every outgoing request body to it, one JSON object
	// per line. Useful for diffing turn N vs turn N+1 to understand
	// why the cache prefix isn't matching.
	if dump := os.Getenv("ZUT_DEBUG_ANTHROPIC"); dump != "" {
		if f, derr := os.OpenFile(dump, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); derr == nil {
			_, _ = f.Write(body)
			_, _ = f.Write([]byte{'\n'})
			_ = f.Close()
		}
	}

	endpoint := anthropicMessagesURL(c.baseURL)
	newReq := func() (*http.Request, error) {
		httpReq, err := http.NewRequestWithContext(ctx, "POST", endpoint, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		httpReq.Header.Set("content-type", "application/json")
		httpReq.Header.Set("anthropic-version", anthropicAPIVersion)
		if c.oauthTok != "" {
			// Claude-Code-shaped request: identical headers and values as the
			// official CLI. Any drift triggers Anthropic's anti-abuse check and
			// rate-limits (or outright blocks) the request.
			httpReq.Header.Set("accept", "application/json")
			httpReq.Header.Set("authorization", "Bearer "+c.oauthTok)
			beta := "claude-code-20250219,oauth-2025-04-20,fine-grained-tool-streaming-2025-05-14"
			if wire.advisorBeta {
				beta += "," + anthropicAdvisorBeta
			}
			if wire.cacheTTLBeta {
				beta += "," + anthropicExtendedCacheTTLBeta
			}
			httpReq.Header.Set("anthropic-beta", beta)
			httpReq.Header.Set("anthropic-dangerous-direct-browser-access", "true")
			httpReq.Header.Set("user-agent", "claude-cli/"+claudeCodeVersion)
			httpReq.Header.Set("x-app", "cli")
			// Remove x-api-key entirely by NOT setting it.
		} else {
			httpReq.Header.Set("accept", "text/event-stream")
			if c.apiKey != "" {
				httpReq.Header.Set("x-api-key", c.apiKey)
			}
			if wire.advisorBeta {
				httpReq.Header.Set("anthropic-beta", anthropicAdvisorBeta)
			}
		}
		// Extra headers (set by anthropic-messages-compatible third parties
		// — kimi-coding's X-Msh-*, copilot's Editor-Plugin-Version, etc.).
		// Applied last so callers can override defaults if they really need to.
		for k, v := range c.headers {
			httpReq.Header.Set(k, v)
		}
		setOpenCodeGoHeaders(httpReq.Header, c.Name(), req.Context)
		return httpReq, nil
	}

	resp, err := doStreamWithRetry(ctx, c.http, newReq, req.Lifecycle)
	if err != nil {
		return nil, fmt.Errorf("anthropic: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return nil, fmt.Errorf("anthropic: http %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}

	out := make(chan Event, 16)
	// Track pending server calls against what was actually sent: filtering
	// may have dropped a call that can no longer be resumed.
	streamReq := req
	streamReq.Messages = wire.sent
	go c.runStream(ctx, resp, streamReq, out)
	return out, nil
}

func (c *anthropicClient) runStream(ctx context.Context, resp *http.Response, req Request, out chan<- Event) {
	defer close(out)
	defer resp.Body.Close()

	// Use the same runtime-owned metadata as buildRequest so cost and
	// capability handling stay isolated from other SDK runtimes.
	model, _ := c.modelForRequest(req.Model)
	requestID := resp.Header.Get("request-id")
	// Subscription allowance headers only describe a Claude subscription.
	var limits *SubscriptionLimits
	if c.claudeSubscription() {
		limits = parseAnthropicUnifiedLimits(c.Name(), resp.Header)
	}
	out <- EventStart{Model: req.Model, Provider: c.Name()}

	raw := make(chan sseEvent, 16)
	go readSSE(resp.Body, raw)

	// State for assembling the assistant message. Blocks are indexed
	// by their `index` field from Anthropic so we can preserve the
	// interleaved order the model emitted them in (text may come
	// before OR after tool_use; mixing both happens frequently).
	type blockEntry struct {
		kind     string // "text" | "tool_use" | "server"
		server   ServerToolBlock
		textBuf  strings.Builder
		toolCall ToolCallBlock
		toolArgs strings.Builder
	}
	var (
		blocks     = map[int]*blockEntry{}
		blockOrder []int // insertion order of indexes
		activeIdx  = -1
		usage      Usage
		// cacheReported is set once the stream carries explicit cache
		// usage fields, so the cache hit ratio is only reported when the
		// endpoint measured it (some Anthropic-compatible APIs omit them).
		cacheReported bool
		stop          = StopEnd
		finalErr      error
		refusal       *RefusalError
		// emptyStop is a stop reason that makes an empty reply an error.
		emptyStop string
		// iterations is the latest usage.iterations array; advisor
		// entries add cost but never tokens (top-level usage is
		// executor-only).
		iterations []anthUsageIteration
		// cacheWrite1h is the part of the cache writes stored with the 1h
		// TTL, which Anthropic bills at twice the input price.
		cacheWrite1h int
		// pendingServer holds server_tool_use IDs still awaiting a result,
		// seeded with calls the request resumes (mixed-turn case).
		pendingServer = map[string]bool{}
	)
	if req.Advisor != nil && c.firstPartyAnthropic() {
		// Only resumable calls are replayed when the advisor tool is sent.
		pendingServer = pendingAnthServerUses(req.Messages)
	}
	_ = activeIdx // read-only indicator used for legacy parity

	registerBlock := func(idx int, kind string) *blockEntry {
		if be, ok := blocks[idx]; ok {
			return be
		}
		be := &blockEntry{kind: kind}
		blocks[idx] = be
		blockOrder = append(blockOrder, idx)
		return be
	}

	assembleMsg := func() Message {
		content := []Content{}
		for _, idx := range blockOrder {
			be := blocks[idx]
			switch be.kind {
			case "text":
				if be.textBuf.Len() > 0 {
					content = append(content, TextBlock{Text: be.textBuf.String()})
				}
			case "tool_use":
				tc := be.toolCall
				tc.Arguments = normalizeToolArgs(be.toolArgs.String())
				content = append(content, tc)
			case "server":
				content = append(content, be.server)
			}
		}
		return Message{Role: RoleAssistant, Content: content, Time: time.Now()}
	}

	sendDone := func() {
		// Top-level usage sums every executor iteration: price it as is,
		// then report the context size of the last executor iteration so
		// context gauges and auto-compaction are not inflated.
		usage.CostUSD = ComputeCost(model, usage) + anthAdvisorIterationsCost(iterations) + anthCacheWrite1hAdjustment(model, usage, cacheWrite1h)
		if last, ok := lastAnthExecutorIteration(iterations); ok {
			usage.InputTokens = last.InputTokens
			usage.CacheReadTokens = last.CacheReadInputTokens
			usage.CacheWriteTokens = last.CacheCreationInputTokens
		}
		if cacheReported {
			usage.CacheMeasuredPromptTokens = usage.PromptTokens()
			usage.CacheMeasuredReadTokens = usage.CacheReadTokens
		}
		out <- EventUsage{Usage: usage, Limits: limits}
		msg := assembleMsg()
		switch {
		case refusal != nil:
			// A refused reply is discarded whole, tool calls included, even
			// if the stream then failed or was cancelled.
			stop, finalErr, msg.Content = StopError, refusal, nil
		case emptyStop != "" && finalErr == nil && len(msg.Content) == 0:
			stop, finalErr = StopError, &StopReasonError{Provider: c.Name(), StopReason: emptyStop, RequestID: requestID}
		}
		out <- EventDone{Stop: stop, Err: finalErr, Message: msg}
	}

	for {
		select {
		case <-ctx.Done():
			stop = StopAborted
			finalErr = ctx.Err()
			sendDone()
			return
		case ev, ok := <-raw:
			if !ok {
				sendDone()
				return
			}
			if ev.Err != nil {
				stop = StopError
				finalErr = fmt.Errorf("read SSE: %w", ev.Err)
				sendDone()
				return
			}
			// Parse event payload based on event: type.
			var payload map[string]json.RawMessage
			if err := json.Unmarshal([]byte(ev.Data), &payload); err != nil {
				continue
			}
			switch ev.Event {
			case "content_block_start":
				var idx int
				if b, ok := payload["index"]; ok {
					_ = json.Unmarshal(b, &idx)
				}
				var block struct {
					Type  string          `json:"type"`
					ID    string          `json:"id"`
					Name  string          `json:"name"`
					Text  string          `json:"text"`
					Input json.RawMessage `json:"input"`
				}
				if b, ok := payload["content_block"]; ok {
					_ = json.Unmarshal(b, &block)
				}
				activeIdx = idx
				switch block.Type {
				case "tool_use":
					name := block.Name
					if c.oauthTok != "" {
						name = fromClaudeCodeToolName(name, req.Tools)
					}
					be := registerBlock(idx, "tool_use")
					be.toolCall = ToolCallBlock{ID: block.ID, Name: name}
					out <- EventToolStart{ID: block.ID, Name: name}
				case "text":
					registerBlock(idx, "text")
				case ServerToolKindUse, ServerToolKindAdvisorResult:
					if sb, sev, ok := anthServerBlockStart(payload["content_block"]); ok {
						be := registerBlock(idx, "server")
						be.server = sb
						if sb.Kind == ServerToolKindUse {
							pendingServer[sb.ID] = true
						} else {
							delete(pendingServer, sb.ID)
						}
						out <- sev
					}
				case "thinking":
					// not surfaced
				}
			case "content_block_delta":
				var idx int
				if b, ok := payload["index"]; ok {
					_ = json.Unmarshal(b, &idx)
				}
				var d struct {
					Type        string `json:"type"`
					Text        string `json:"text"`
					PartialJSON string `json:"partial_json"`
					Thinking    string `json:"thinking"`
				}
				if b, ok := payload["delta"]; ok {
					_ = json.Unmarshal(b, &d)
				}
				switch d.Type {
				case "text_delta":
					if be, ok := blocks[idx]; ok && be.kind == "text" {
						be.textBuf.WriteString(d.Text)
					}
					out <- EventTextDelta{Delta: d.Text}
				case "input_json_delta":
					if be, ok := blocks[idx]; ok && be.kind == "tool_use" {
						be.toolArgs.WriteString(d.PartialJSON)
						out <- EventToolArgs{ID: be.toolCall.ID, Delta: d.PartialJSON}
					}
				case "thinking_delta":
					// Not surfaced in v1.
				}
			case "content_block_stop":
				var idx int
				if b, ok := payload["index"]; ok {
					_ = json.Unmarshal(b, &idx)
				}
				if be, ok := blocks[idx]; ok && be.kind == "tool_use" {
					out <- EventToolEnd{ID: be.toolCall.ID}
				}
				activeIdx = -1
			case "message_start":
				var m struct {
					Message struct {
						Usage struct {
							InputTokens              int                `json:"input_tokens"`
							OutputTokens             int                `json:"output_tokens"`
							CacheReadInputTokens     *int               `json:"cache_read_input_tokens"`
							CacheCreationInputTokens *int               `json:"cache_creation_input_tokens"`
							CacheCreation            *anthCacheCreation `json:"cache_creation"`
						} `json:"usage"`
					} `json:"message"`
				}
				_ = json.Unmarshal([]byte(ev.Data), &m)
				// Anthropic sends cumulative values on message_start and
				// again on message_delta (refreshed), so assign, don't
				// accumulate. Accumulating doubles cache_creation_input
				// which can be 50-70% of cost.
				usage.InputTokens = m.Message.Usage.InputTokens
				usage.OutputTokens = m.Message.Usage.OutputTokens
				usage.CacheReadTokens = 0
				usage.CacheWriteTokens = 0
				if r := m.Message.Usage.CacheReadInputTokens; r != nil {
					usage.CacheReadTokens = *r
					cacheReported = true
				}
				if w := m.Message.Usage.CacheCreationInputTokens; w != nil {
					usage.CacheWriteTokens = *w
					cacheReported = true
				}
				cacheWrite1h = 0
				if cc := m.Message.Usage.CacheCreation; cc != nil {
					cacheWrite1h = cc.Ephemeral1hInputTokens
				}
			case "message_delta":
				var m struct {
					Delta struct {
						StopReason string `json:"stop_reason"`
						// Null, or null fields, decode to empty strings.
						StopDetails struct {
							Category    string `json:"category"`
							Explanation string `json:"explanation"`
						} `json:"stop_details"`
					} `json:"delta"`
					Usage struct {
						InputTokens              int                  `json:"input_tokens"`
						OutputTokens             int                  `json:"output_tokens"`
						CacheReadInputTokens     *int                 `json:"cache_read_input_tokens"`
						CacheCreationInputTokens *int                 `json:"cache_creation_input_tokens"`
						CacheCreation            *anthCacheCreation   `json:"cache_creation"`
						Iterations               []anthUsageIteration `json:"iterations"`
					} `json:"usage"`
				}
				_ = json.Unmarshal([]byte(ev.Data), &m)
				if m.Usage.Iterations != nil {
					iterations = m.Usage.Iterations
				}
				// Refresh usage from the latest cumulative totals
				// Anthropic provides. Only apply non-zero fields in case
				// a given delta only carries output tokens.
				if m.Usage.InputTokens > 0 {
					usage.InputTokens = m.Usage.InputTokens
				}
				if m.Usage.OutputTokens > 0 {
					usage.OutputTokens = m.Usage.OutputTokens
				}
				if r := m.Usage.CacheReadInputTokens; r != nil {
					usage.CacheReadTokens = *r
					cacheReported = true
				}
				if w := m.Usage.CacheCreationInputTokens; w != nil {
					usage.CacheWriteTokens = *w
					cacheReported = true
				}
				if cc := m.Usage.CacheCreation; cc != nil {
					cacheWrite1h = cc.Ephemeral1hInputTokens
				}
				switch m.Delta.StopReason {
				case "end_turn", "stop_sequence":
					stop = StopEnd
				case "max_tokens":
					stop = StopLength
				case "model_context_window_exceeded":
					stop, emptyStop = StopLength, m.Delta.StopReason
				case "tool_use":
					stop = StopToolUse
				case "pause_turn":
					// A server tool (advisor) is pending; re-send the
					// assistant message unchanged to resume.
					stop = StopContinue
				case "refusal":
					refusal = &RefusalError{
						Provider:    c.Name(),
						StopReason:  m.Delta.StopReason,
						Category:    m.Delta.StopDetails.Category,
						Explanation: m.Delta.StopDetails.Explanation,
						RequestID:   requestID,
					}
				case "":
				default:
					emptyStop = m.Delta.StopReason
				}
			case "ping":
				// A server tool (the advisor) can run for a long time with
				// only pings on the wire; surface them as activity while
				// one is pending, never otherwise.
				if len(pendingServer) > 0 {
					out <- EventKeepalive{}
				}
			case "message_stop":
				sendDone()
				return
			case "error":
				var e struct {
					Error struct {
						Type    string `json:"type"`
						Message string `json:"message"`
					} `json:"error"`
				}
				_ = json.Unmarshal([]byte(ev.Data), &e)
				stop = StopError
				finalErr = fmt.Errorf("anthropic %s: %s", e.Error.Type, e.Error.Message)
				sendDone()
				return
			}
			_ = activeIdx
		}
	}
}
