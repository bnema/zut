package provider

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

const openaiDefaultBaseURL = "https://api.openai.com"

// versionSegmentSuffix matches a trailing API version segment such as
// "/v1" or Z.AI's "/v4".
var versionSegmentSuffix = regexp.MustCompile(`/v\d+$`)

// chatCompletionsURL builds the chat-completions endpoint for an
// OpenAI-compatible base URL. A base that already carries an API
// version segment gets "/chat/completions" appended directly; a bare
// host (e.g. api.openai.com) gets the conventional "/v1/chat/completions".
//
// Matching any "/vN" segment (not just "/v1") keeps Z.AI's coding-plan
// base, which ends in "/paas/v4", from getting a spurious "/v1" that
// yields ".../paas/v4/v1/chat/completions" and a 404.
func chatCompletionsURL(baseURL string) string {
	if versionSegmentSuffix.MatchString(baseURL) {
		return baseURL + "/chat/completions"
	}
	return baseURL + "/v1/chat/completions"
}

type openaiClient struct {
	apiKey              string
	baseURL             string
	chatCompletionsPath string
	name                string
	oauth               bool // when true, apiKey actually holds an OAuth access token
	headers             map[string]string
	http                *http.Client
	modelOverridesMu    sync.RWMutex
	modelOverrides      map[string]Model
}

// NewOpenAI creates an OpenAI client using an API key. baseURL may be empty.
func NewOpenAI(apiKey, baseURL string) Client {
	if baseURL == "" {
		baseURL = openaiDefaultBaseURL
	}
	return &openaiClient{
		apiKey:  apiKey,
		baseURL: strings.TrimRight(baseURL, "/"),
		name:    "openai",
		http:    newDefaultHTTPClient(),
	}
}

// NewOpenAIOAuth creates an OpenAI client using a subscription OAuth access token.
// The token is sent as an HTTP Bearer credential on the standard chat/completions endpoint.
func NewOpenAIOAuth(accessToken, baseURL string) Client {
	if baseURL == "" {
		baseURL = openaiDefaultBaseURL
	}
	return &openaiClient{
		apiKey:  accessToken,
		baseURL: strings.TrimRight(baseURL, "/"),
		name:    "openai",
		oauth:   true,
		http:    newDefaultHTTPClient(),
	}
}

// NewKimi creates a Kimi/Moonshot client. Kimi's chat API is OpenAI-compatible.
func NewKimi(apiKey, baseURL string) Client {
	return NewKimiWithHeaders(apiKey, baseURL, nil)
}

// NewDeepSeek creates a DeepSeek client. DeepSeek's chat API is
// OpenAI-compatible at https://api.deepseek.com/v1.
func NewDeepSeek(apiKey, baseURL string) Client {
	if baseURL == "" {
		baseURL = "https://api.deepseek.com/v1"
	}
	return &openaiClient{
		apiKey:  apiKey,
		baseURL: strings.TrimRight(baseURL, "/"),
		name:    "deepseek",
		http:    newDefaultHTTPClient(),
	}
}

// NewKimiWithHeaders creates a Kimi/Moonshot client with extra headers.
// Subscription tokens from Kimi Code need the official CLI's X-Msh-* headers.
func NewKimiWithHeaders(apiKey, baseURL string, headers map[string]string) Client {
	if baseURL == "" {
		baseURL = "https://api.kimi.com/coding/v1"
	}
	return &openaiClient{
		apiKey:  apiKey,
		baseURL: strings.TrimRight(baseURL, "/"),
		name:    "kimi",
		headers: headers,
		http:    newDefaultHTTPClient(),
	}
}

func (c *openaiClient) Name() string {
	if c.name != "" {
		return c.name
	}
	return "openai"
}

func (c *openaiClient) SetModelMetadata(model Model) {
	model = cloneModel(model)
	c.modelOverridesMu.Lock()
	if c.modelOverrides == nil {
		c.modelOverrides = make(map[string]Model)
	}
	c.modelOverrides[model.ID] = model
	c.modelOverridesMu.Unlock()
}

// ---- wire types ----

type oaiContentText struct {
	Type string `json:"type"` // "text"
	Text string `json:"text"`
}

type oaiContentImage struct {
	Type     string `json:"type"` // "image_url"
	ImageURL struct {
		URL string `json:"url"`
	} `json:"image_url"`
}

type oaiToolCallFn struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"` // JSON string
}

type oaiToolCall struct {
	ID       string        `json:"id"`
	Type     string        `json:"type"` // "function"
	Function oaiToolCallFn `json:"function"`
}

type oaiMessage struct {
	Role       string        `json:"role"`
	Content    interface{}   `json:"content,omitempty"` // string or []block
	Name       string        `json:"name,omitempty"`
	ToolCalls  []oaiToolCall `json:"tool_calls,omitempty"`
	ToolCallID string        `json:"tool_call_id,omitempty"`
	Tools      []oaiTool     `json:"tools,omitempty"`
	// ReasoningContent carries the model's chain-of-thought summary
	// alongside an assistant tool-call message. Required by Kimi's
	// chat completions endpoint when thinking is enabled and the
	// assistant message contains a tool call; OpenAI ignores it.
	ReasoningContent string `json:"reasoning_content,omitempty"`
}

type oaiTool struct {
	Type     string `json:"type"` // "function"
	Function struct {
		Name        string          `json:"name"`
		Description string          `json:"description,omitempty"`
		Parameters  json.RawMessage `json:"parameters"`
	} `json:"function"`
}

type oaiStreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type oaiRequest struct {
	Model            string            `json:"model"`
	Messages         []oaiMessage      `json:"messages"`
	Tools            []oaiTool         `json:"tools,omitempty"`
	ToolChoice       string            `json:"tool_choice,omitempty"`
	Stream           bool              `json:"stream"`
	StreamOptions    *oaiStreamOptions `json:"stream_options,omitempty"`
	Temperature      *float32          `json:"temperature,omitempty"`
	MaxTokens        *int              `json:"max_tokens,omitempty"`
	MaxCompletionTok *int              `json:"max_completion_tokens,omitempty"`
	ReasoningEffort  string            `json:"reasoning_effort,omitempty"`
	ServiceTier      string            `json:"service_tier,omitempty"`
}

// ---- request building ----

func (c *openaiClient) modelForRequest(id string) (Model, error) {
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

func (c *openaiClient) buildRequest(req Request) (*oaiRequest, error) {
	req.Model = strings.TrimSpace(req.Model)
	if err := ValidateFastMode(c.Name(), req.FastMode); err != nil {
		return nil, err
	}
	// The OpenAI wire client is shared by many providers, so prefer its own
	// provider namespace before falling back to a provider-agnostic lookup.
	m, err := c.modelForRequest(req.Model)
	if err != nil {
		// Unknown model: use sensible defaults so local/custom
		// models still work without a catalog entry.
		m = Model{
			ID:            req.Model,
			ContextWindow: 32768,
			MaxOutput:     8192,
		}
	}
	reasoning := ClampReasoningForModel(m, req.Reasoning)
	out := &oaiRequest{
		Model:         req.Model,
		Stream:        true,
		StreamOptions: &oaiStreamOptions{IncludeUsage: true},
		Temperature:   req.Temperature,
	}
	if req.FastMode {
		out.ServiceTier = fastModeServiceTier
	}

	maxTok := req.MaxTokens
	if maxTok <= 0 {
		maxTok = m.MaxOutput
	}
	// Clamp max_tokens so output plus a minimum input reservation fits
	// within the context window. Some providers (OpenRouter) enforce
	// input + max_output <= context_length and reject requests where the
	// total exceeds it. Reserving headroom guarantees the system prompt,
	// first message, and tool definitions have room.
	//
	// The cap is derived from the context window, never from MaxOutput:
	// MaxOutput is already the output ceiling, so subtracting from it
	// would shrink every model's budget even when its output comfortably
	// fits the window. We only lower maxTok when ContextWindow - reserve
	// is actually tighter than the requested budget, which is exactly the
	// pathological case (e.g. a model whose MaxOutput equals its window).
	//
	// The reserve is proportional (window/8, capped at 4096) rather than a
	// flat 4096 so small-window models aren't over-penalized: a flat 4096
	// would halve gpt-4's 8192 budget, while window/8 reserves a sensible
	// 1024 there and still tops out at 4096 for large contexts.
	//
	// Some providers (OpenRouter) report inflated model-level context
	// windows (e.g. 1000000) while the serving provider enforces a much
	// tighter limit (e.g. 262144). Discovery already prefers the serving
	// provider's smaller context_length, so m.ContextWindow is the real
	// limit by the time we get here.
	if m.ContextWindow > 0 {
		reserve := m.ContextWindow / 8
		const maxReserve = 4096
		if reserve > maxReserve {
			reserve = maxReserve
		}
		clamped := m.ContextWindow - reserve
		if clamped < 1 {
			clamped = 1
		}
		if maxTok > clamped {
			maxTok = clamped
		}
	}
	if m.Reasoning {
		if maxTok > 0 {
			out.MaxCompletionTok = &maxTok
		}
		effort := OpenAIReasoningEffort(reasoning)
		if c.isMistralRoute() {
			effort = MistralReasoningEffort(reasoning)
		} else if usesAdaptiveThinking(m) {
			// Some gateways expose adaptive-thinking Anthropic models through
			// the OpenAI-compatible chat-completions wire. They accept the
			// same reasoning_effort knob, including the top "xhigh" tier;
			// don't clamp zut's "maximum" to "high" for those models.
			effort = OpenAICompatAnthropicEffort(reasoning)
		}
		// Explicit model mappings describe the endpoint's actual effort
		// values and take precedence over conservative protocol defaults.
		effort = reasoningEffortForModel(m, req.Reasoning, reasoning, effort)
		if effort != "" {
			out.ReasoningEffort = effort
		}
	} else if maxTok > 0 {
		// Omit max_tokens when unknown (some discovered models don't
		// advertise an output cap) so the server applies its own default
		// instead of receiving an invalid max_tokens: 0.
		out.MaxTokens = &maxTok
	}

	if system := req.SystemPrompt(); system != "" {
		out.Messages = append(out.Messages, oaiMessage{Role: "system", Content: system})
	}

	deferredMode := supportsDeferredTools(c.Name()) && isKimiDeferredModel(req.Model)
	toolByName := make(map[string]Tool, len(req.Tools))
	for _, t := range req.Tools {
		toolByName[t.Name] = t
	}
	activatedTools := activatedToolNames(req.Messages)

	// DeepSeek's chat-completions API rejects the multimodal content
	// schema (parts arrays containing image_url). Force every user/tool
	// message to a plain string and silently drop image blocks for
	// this provider so historical sessions with screenshots still replay.
	// The same quirk applies to DeepSeek models routed through opencode-go.
	textOnly := c.isDeepSeekRoute(req.Model)

	req.Messages = RepairOrphanedToolResults(req.Messages)
	// reminded is the number of wire messages after Mistral's latest reminder,
	// so a run of developer messages stays consistent.
	reminded := 0
	for msgIndex := 0; msgIndex < len(req.Messages); msgIndex++ {
		msg := req.Messages[msgIndex]
		addedToolNames := append([]string(nil), msg.AddedToolNames...)
		switch msg.Role {
		case RoleDeveloper:
			// Mistral allows no system message after an assistant or tool
			// message, so developer context there is sent as a marked user
			// message.
			if n := len(out.Messages); c.isMistralRoute() && n > 0 && (out.Messages[n-1].Role == "tool" || out.Messages[n-1].Role == "assistant" || n == reminded) {
				var parts []string
				for _, b := range msg.Content {
					if text, ok := b.(TextBlock); ok && strings.TrimSpace(text.Text) != "" {
						parts = append(parts, text.Text)
					}
				}
				if len(parts) > 0 {
					out.Messages = append(out.Messages, oaiMessage{Role: "user", Content: developerReminder(strings.Join(parts, "\n\n"))})
					reminded = len(out.Messages)
				}
				break
			}
			content := buildOAIUserContent(msg.Content, textOnly)
			role := "developer"
			if c.isDeepSeekRoute(req.Model) || c.isMistralRoute() {
				role = "system"
			}
			out.Messages = append(out.Messages, oaiMessage{Role: role, Content: content})
		case RoleUser:
			content := buildOAIUserContent(msg.Content, textOnly)
			out.Messages = append(out.Messages, oaiMessage{Role: "user", Content: content})
		case RoleAssistant:
			am := oaiMessage{Role: "assistant"}
			var text strings.Builder
			var reasoning strings.Builder
			for _, b := range msg.Content {
				switch v := b.(type) {
				case TextBlock:
					if strings.TrimSpace(v.Text) == "" {
						continue
					}
					if text.Len() > 0 {
						text.WriteString("\n")
					}
					text.WriteString(v.Text)
				case ToolCallBlock:
					args := v.Arguments
					if len(args) == 0 || !json.Valid(args) {
						args = json.RawMessage("{}")
					}
					am.ToolCalls = append(am.ToolCalls, oaiToolCall{
						ID:   v.ID,
						Type: "function",
						Function: oaiToolCallFn{
							Name:      v.Name,
							Arguments: string(args),
						},
					})
				case ReasoningBlock:
					if v.Summary != "" {
						if reasoning.Len() > 0 {
							reasoning.WriteString("\n")
						}
						reasoning.WriteString(v.Summary)
					}
				}
			}
			if text.Len() > 0 {
				am.Content = text.String()
			}
			if reasoning.Len() > 0 && len(am.ToolCalls) > 0 && !c.isMistralRoute() {
				am.ReasoningContent = reasoning.String()
			}
			// Kimi rejects assistant messages with neither visible text nor
			// tool calls ("assistant must not be empty"). This can happen when
			// a previous stream produced only reasoning_content, which zut keeps
			// internally for provider replay but cannot send back as standalone
			// assistant content on OpenAI-compatible chat-completions APIs.
			if am.Content == nil && len(am.ToolCalls) == 0 {
				continue
			}
			out.Messages = append(out.Messages, am)
		case RoleTool:
			// Chat Completions tool messages only carry text. Keep every
			// tool result paired with its call, then deliver any images in
			// one user message after the complete batch of tool results.
			// Strict OpenAI-compatible APIs reject image_url blocks on a
			// role=tool message.
			var images []Content
			groupEnd := msgIndex
			for groupEnd < len(req.Messages) && req.Messages[groupEnd].Role == RoleTool {
				toolMessage := req.Messages[groupEnd]
				if groupEnd > msgIndex {
					addedToolNames = append(addedToolNames, toolMessage.AddedToolNames...)
				}
				for _, b := range toolMessage.Content {
					if tr, ok := b.(ToolResultBlock); ok {
						content := buildOAIToolContent(tr.Content, tr.IsError, textOnly)
						out.Messages = append(out.Messages, oaiMessage{
							Role:       "tool",
							ToolCallID: tr.CallID,
							Content:    content,
						})
						if !textOnly {
							for _, inner := range tr.Content {
								if image, ok := inner.(ImageBlock); ok {
									images = append(images, image)
								}
							}
						}
					}
				}
				groupEnd++
			}
			// The agent loop persists an image mirror as the next user
			// message so Responses-routed models can consume it. Reuse
			// that message instead of sending the image twice.
			hasPersistedMirror := groupEnd < len(req.Messages) && isOpenAIToolImageMirror(req.Messages[groupEnd])
			if len(images) > 0 && !hasPersistedMirror {
				content := append([]Content{TextBlock{Text: "Tool output included the following image content:"}}, images...)
				out.Messages = append(out.Messages, oaiMessage{
					Role:    "user",
					Content: buildOAIContentBlocks(content, false),
				})
			}
			msgIndex = groupEnd - 1
		}
		if deferredMode {
			var loaded []oaiTool
			for _, name := range addedToolNames {
				if t, ok := toolByName[name]; ok && t.Deferred {
					loaded = append(loaded, makeOAITool(t))
				}
			}
			if len(loaded) > 0 {
				out.Messages = append(out.Messages, oaiMessage{Role: "system", Tools: loaded})
			}
		}
	}

	for _, t := range req.Tools {
		if t.Deferred && (deferredMode || !activatedTools[t.Name]) {
			continue
		}
		out.Tools = append(out.Tools, makeOAITool(t))
	}
	if len(out.Tools) > 0 {
		out.ToolChoice = "auto"
	}

	return out, nil
}

func isKimiDeferredModel(model string) bool {
	model = strings.ToLower(model)
	return model == "kimi-k3" || strings.HasSuffix(model, "/kimi-k3")
}

// supportsDeferredTools reports whether a provider speaks Moonshot's
// deferred-tools handshake, where a tool that becomes available
// mid-conversation is delivered on a system message carrying a `tools`
// array. That message is a Moonshot API extension, not OpenAI wire format:
// it has no content, which a strict chat-completions schema rejects
// outright. Other providers take the standard path instead, where an
// activated deferred tool joins the top-level tools array.
func supportsDeferredTools(provider string) bool {
	return provider == "moonshotai" || provider == "moonshotai-cn"
}

func (c *openaiClient) isDeepSeekRoute(model string) bool {
	return c.name == ProviderDeepSeek || (c.name == ProviderOpenCodeGo && isDeepSeekModel(model))
}

func (c *openaiClient) isMistralRoute() bool {
	return c.name == ProviderMistral
}

func isDeepSeekModel(model string) bool {
	model = strings.ToLower(strings.TrimSpace(model))
	return strings.HasPrefix(model, "deepseek-") || strings.Contains(model, "/deepseek-")
}

func makeOAITool(t Tool) oaiTool {
	var tool oaiTool
	tool.Type = "function"
	tool.Function.Name = t.Name
	tool.Function.Description = t.Description
	tool.Function.Parameters = t.Schema
	return tool
}

func buildOAIUserContent(blocks []Content, textOnly bool) interface{} {
	hasImage := false
	for _, b := range blocks {
		if _, ok := b.(ImageBlock); ok {
			hasImage = true
			break
		}
	}
	if textOnly || !hasImage {
		// Keep multiple text blocks structured. The core provider projection
		// adds message-time annotations as a separate block; collapsing that
		// block with the user text changes the wire representation of the
		// original prompt and can make consumers misclassify the request.
		if !textOnly && len(blocks) > 1 {
			return buildOAIContentBlocks(blocks, false)
		}
		var sb strings.Builder
		for _, b := range blocks {
			if tb, ok := b.(TextBlock); ok {
				if sb.Len() > 0 {
					sb.WriteString("\n")
				}
				sb.WriteString(tb.Text)
			}
		}
		return sb.String()
	}
	return buildOAIContentBlocks(blocks, false)
}

func buildOAIToolContent(blocks []Content, isError, textOnly bool) string {
	var sb strings.Builder
	hasImage := false
	for _, b := range blocks {
		switch v := b.(type) {
		case TextBlock:
			if sb.Len() > 0 {
				sb.WriteString("\n")
			}
			sb.WriteString(v.Text)
		case ImageBlock:
			hasImage = true
		}
	}
	if sb.Len() == 0 && hasImage && !textOnly {
		sb.WriteString("(see attached image)")
	}
	if isError && sb.Len() > 0 {
		sb.WriteString(" [error]")
	}
	return sb.String()
}

// isOpenAIToolImageMirror reports whether msg is the synthetic user message
// the agent loop persists after a tool result carrying images (see
// mirrorToolImagesAsUser). The image bytes are already available once
// through that message, so buildRequest must not emit a second copy.
func isOpenAIToolImageMirror(msg Message) bool {
	if msg.Role != RoleUser || len(msg.Content) < 2 {
		return false
	}
	text, ok := msg.Content[0].(TextBlock)
	if !ok || text.Text != "Tool output included the following image content:" {
		return false
	}
	for _, content := range msg.Content[1:] {
		if _, ok := content.(ImageBlock); ok {
			return true
		}
	}
	return false
}

func buildOAIContentBlocks(blocks []Content, isError bool) []interface{} {
	var arr []interface{}
	for _, b := range blocks {
		switch v := b.(type) {
		case TextBlock:
			arr = append(arr, oaiContentText{Type: "text", Text: v.Text})
		case ImageBlock:
			var img oaiContentImage
			img.Type = "image_url"
			img.ImageURL.URL = "data:" + v.MimeType + ";base64," + base64.StdEncoding.EncodeToString(v.Data)
			arr = append(arr, img)
		}
	}
	if isError {
		arr = append(arr, oaiContentText{Type: "text", Text: "[error]"})
	}
	return arr
}

// ---- streaming ----

func (c *openaiClient) chatCompletionsURL() string {
	if c.chatCompletionsPath != "" {
		return strings.TrimRight(c.baseURL, "/") + "/" + strings.TrimLeft(c.chatCompletionsPath, "/")
	}
	return chatCompletionsURL(c.baseURL)
}

func (c *openaiClient) Stream(ctx context.Context, req Request) (<-chan Event, error) {
	req.Model = strings.TrimSpace(req.Model)
	endpoint := c.chatCompletionsURL()
	wire, err := c.buildRequest(req)
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(wire)
	if err != nil {
		return nil, err
	}
	newReq := func() (*http.Request, error) {
		httpReq, err := http.NewRequestWithContext(ctx, "POST", endpoint, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		httpReq.Header.Set("content-type", "application/json")
		httpReq.Header.Set("accept", "text/event-stream")
		if c.apiKey != "" {
			// Keyless custom endpoints send no Authorization header at all.
			httpReq.Header.Set("authorization", "Bearer "+c.apiKey)
		}
		for k, v := range c.headers {
			httpReq.Header.Set(k, v)
		}
		setOpenCodeGoHeaders(httpReq.Header, c.Name(), req.Context)
		return httpReq, nil
	}

	resp, err := doStreamWithRetry(ctx, c.http, newReq, req.Lifecycle)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", c.Name(), err)
	}
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return nil, fmt.Errorf("%s: http %d: %s", c.Name(), resp.StatusCode, strings.TrimSpace(string(b)))
	}

	out := make(chan Event, 16)
	go c.runStream(ctx, resp, req, out)
	return out, nil
}

func (c *openaiClient) runStream(ctx context.Context, resp *http.Response, req Request, out chan<- Event) {
	defer close(out)
	defer resp.Body.Close()

	model, _ := c.modelForRequest(req.Model)
	out <- EventStart{Model: req.Model, Provider: c.Name()}

	raw := make(chan sseEvent, 16)
	go readSSE(resp.Body, raw)

	// Interleaved block tracking: text and tool_calls preserve their
	// emission order so the assistant message renders in the same order
	// the model produced it. The builder fires one kind of block at a
	// time — incoming text deltas after a tool_call split into a fresh
	// text block; subsequent tool_calls each get their own slot.
	type blockEntry struct {
		kind      string // "text" | "tool_use"
		textBuf   strings.Builder
		toolID    string
		toolName  string
		toolArgs  strings.Builder
		announced bool
	}
	var (
		blocks       []*blockEntry
		currentText  *blockEntry             // most-recent text block, nil if none
		toolByIdx    = map[int]*blockEntry{} // openai tool_call index -> block
		reasoningBuf strings.Builder
		usage        Usage
		stop         = StopEnd
		finalErr     error
	)

	appendText := func(delta string) {
		if currentText == nil {
			currentText = &blockEntry{kind: "text"}
			blocks = append(blocks, currentText)
		}
		currentText.textBuf.WriteString(delta)
	}

	getOrCreateTool := func(idx int) *blockEntry {
		if t, ok := toolByIdx[idx]; ok {
			return t
		}
		t := &blockEntry{kind: "tool_use"}
		toolByIdx[idx] = t
		blocks = append(blocks, t)
		// A new tool block breaks the current text block. Subsequent text
		// deltas will start a fresh text block after this tool.
		currentText = nil
		return t
	}

	assembleMsg := func() Message {
		content := []Content{}
		for _, b := range blocks {
			switch b.kind {
			case "text":
				if b.textBuf.Len() > 0 {
					content = append(content, TextBlock{Text: b.textBuf.String()})
				}
			case "tool_use":
				content = append(content, ToolCallBlock{
					ID: b.toolID, Name: b.toolName, Arguments: normalizeToolArgs(b.toolArgs.String()),
				})
			}
		}
		if reasoningBuf.Len() > 0 {
			content = append(content, ReasoningBlock{Summary: reasoningBuf.String()})
		}
		return Message{Role: RoleAssistant, Content: content, Time: time.Now()}
	}

	sendDone := func() {
		usage.CostUSD = ComputeCost(model, usage)
		out <- EventUsage{Usage: usage}
		out <- EventDone{Stop: stop, Err: finalErr, Message: assembleMsg()}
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
			if ev.Data == "[DONE]" {
				sendDone()
				return
			}
			var chunk struct {
				Choices []struct {
					Index int `json:"index"`
					Delta struct {
						Content          json.RawMessage `json:"content"`
						ReasoningContent string          `json:"reasoning_content"`
						ToolCalls        []struct {
							Index    int    `json:"index"`
							ID       string `json:"id"`
							Type     string `json:"type"`
							Function struct {
								Name      string `json:"name"`
								Arguments string `json:"arguments"`
							} `json:"function"`
						} `json:"tool_calls"`
					} `json:"delta"`
					FinishReason string `json:"finish_reason"`
				} `json:"choices"`
				Usage *struct {
					PromptTokens            int                       `json:"prompt_tokens"`
					PromptCacheHitTokens    *int                      `json:"prompt_cache_hit_tokens"`
					PromptCacheMissTokens   *int                      `json:"prompt_cache_miss_tokens"`
					CompletionTokens        int                       `json:"completion_tokens"`
					PromptTokensDetails     *openAIInputTokensDetails `json:"prompt_tokens_details"`
					CompletionTokensDetails *struct {
						ReasoningTokens int `json:"reasoning_tokens"`
					} `json:"completion_tokens_details"`
				} `json:"usage"`
				Error *struct {
					Message string `json:"message"`
					Type    string `json:"type"`
				} `json:"error"`
			}
			if err := json.Unmarshal([]byte(ev.Data), &chunk); err != nil {
				continue
			}
			if chunk.Error != nil {
				stop = StopError
				finalErr = fmt.Errorf("openai: %s", chunk.Error.Message)
				sendDone()
				return
			}
			if chunk.Usage != nil {
				if c.isDeepSeekRoute(req.Model) && (chunk.Usage.PromptCacheHitTokens != nil || chunk.Usage.PromptCacheMissTokens != nil) {
					usage = normalizeDeepSeekUsage(chunk.Usage.PromptTokens, chunk.Usage.CompletionTokens, chunk.Usage.PromptCacheHitTokens, chunk.Usage.PromptCacheMissTokens)
				} else {
					usage = normalizeOpenAIUsage(chunk.Usage.PromptTokens, chunk.Usage.CompletionTokens, chunk.Usage.PromptTokensDetails)
				}
				if details := chunk.Usage.CompletionTokensDetails; details != nil {
					usage.ReasoningTokens = details.ReasoningTokens
					usage.ReasoningTokensKnown = true
				}
			}
			for _, ch := range chunk.Choices {
				deltaText, deltaThinking := decodeOAIDeltaContent(ch.Delta.Content)
				if ch.Delta.ReasoningContent != "" {
					reasoningBuf.WriteString(ch.Delta.ReasoningContent)
				}
				if deltaThinking != "" {
					reasoningBuf.WriteString(deltaThinking)
				}
				if deltaText != "" {
					appendText(deltaText)
					out <- EventTextDelta{Delta: deltaText}
				}
				for _, tc := range ch.Delta.ToolCalls {
					t := getOrCreateTool(tc.Index)
					if tc.ID != "" {
						t.toolID = tc.ID
					}
					if tc.Function.Name != "" {
						t.toolName = tc.Function.Name
					}
					if !t.announced && t.toolID != "" && t.toolName != "" {
						t.announced = true
						out <- EventToolStart{ID: t.toolID, Name: t.toolName}
					}
					if tc.Function.Arguments != "" {
						t.toolArgs.WriteString(tc.Function.Arguments)
						if t.announced {
							out <- EventToolArgs{ID: t.toolID, Delta: tc.Function.Arguments}
						}
					}
				}
				switch ch.FinishReason {
				case "stop":
					stop = StopEnd
				case "length":
					stop = StopLength
				case "tool_calls", "function_call":
					stop = StopToolUse
					for _, b := range blocks {
						if b.kind == "tool_use" && b.announced {
							out <- EventToolEnd{ID: b.toolID}
						}
					}
				}
			}
		}
	}
}

// decodeOAIDeltaContent extracts visible text and thinking text from an
// OpenAI-compatible SSE delta.content field. Standard OpenAI endpoints send
// a plain JSON string; Mistral reasoning models send an array of structured
// parts containing {"type":"thinking","thinking":[{"type":"text","text":"..."}]}
// and {"type":"text","text":"..."} entries.
func decodeOAIDeltaContent(raw json.RawMessage) (text, reasoning string) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", ""
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err == nil {
			return s, ""
		}
		return "", ""
	}
	if trimmed[0] != '[' {
		return "", ""
	}
	var parts []struct {
		Type     string `json:"type"`
		Text     string `json:"text"`
		Thinking []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"thinking"`
	}
	if err := json.Unmarshal(trimmed, &parts); err != nil {
		return "", ""
	}
	var textBuf, reasonBuf strings.Builder
	for _, p := range parts {
		switch p.Type {
		case "text":
			textBuf.WriteString(p.Text)
		case "thinking":
			if p.Text != "" {
				reasonBuf.WriteString(p.Text)
			}
			for _, t := range p.Thinking {
				reasonBuf.WriteString(t.Text)
			}
		}
	}
	return textBuf.String(), reasonBuf.String()
}
