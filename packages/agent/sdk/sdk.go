// Package sdk is the public Go SDK for embedding the zut agent
// runtime in third-party programs. It is the only stable, importable
// surface the project exposes; everything under internal/ is subject
// to change without notice.
//
// Lifecycle:
//
//	rt, err := sdk.New(sdk.Config{Provider: "anthropic", Model: "claude-sonnet-4-5"})
//	if err != nil { ... }
//	defer rt.Close()
//
//	events, err := rt.Prompt(ctx, "fix the failing test", nil)
//	if err != nil { ... }
//	for ev := range events {
//	    fmt.Printf("%s: %+v\n", ev.Type(), ev)
//	}
//
// Concurrency model: one prompt at a time per Runtime. Spawn one
// Runtime per project / cwd. The Cancel call interrupts the active
// prompt; subsequent prompts work normally.
//
// For a non-Go consumer, run `zut rpc` and speak the same JSON
// schema over stdin/stdout. See docs/rpc.md.
package sdk

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/bnema/zut/packages/agent"
	"github.com/bnema/zut/packages/agent/subagents"
	agenttools "github.com/bnema/zut/packages/agent/tools"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
)

// Config configures a Runtime. All fields are optional; sensible
// defaults are read from $ZUT_HOME/config.json, env vars, and the
// resolver chain (the same one the cli uses).
type Config struct {
	// Provider is a configured provider id such as "anthropic", "openai",
	// or "opencode-go". Empty = use the user's default from config.json or env.
	Provider string

	// Model is the model id. Empty = use the provider's default.
	Model string

	// CWD is the working directory the agent operates in. Tools are
	// confined to this directory when Lock is true. Empty = current
	// process cwd.
	CWD string

	// SystemPrompt overrides the built-in system prompt.
	SystemPrompt string

	// AppendSystemPrompt is appended to the built-in (or overridden)
	// system prompt. Useful for project-specific instructions.
	AppendSystemPrompt []string

	// Reasoning sets the reasoning effort for models that support it
	// ("minimum", "low", "medium", "high", "xhigh", "max"). Empty disables it.
	Reasoning string

	// Temperature sets the sampling temperature. Nil = provider default.
	Temperature *float32

	// MaxSteps caps the agent loop iterations per Prompt call.
	// 0 leaves the loop unlimited.
	MaxSteps int

	// DisableRepetitionGuard opts out of repeated-content detection for
	// intentional polling workflows.
	DisableRepetitionGuard bool

	// APIKey overrides the credential lookup chain.
	APIKey string

	// BaseURL overrides the provider base url (for tests / proxies).
	BaseURL string

	// Tools is the list of tools to enable. Nil/empty enables the ordinary
	// built-ins: read, write, edit, bash, python, worktree, grep, glob, ast, lsp,
	// update_goal, and plan. The public-web capability is excluded unless this list
	// explicitly contains "web_search"; that selector enables web_search,
	// web_open, web_find, and web_click. Pass NoTools=true to disable everything.
	Tools []string

	// NoTools disables every tool. Useful for chat-only embeddings.
	NoTools bool

	// Lock confines tools to CWD. Same effect as the /jail command.
	Lock bool
}

// Runtime is one zut agent session. Safe for use from one goroutine
// at a time per Runtime; create separate Runtimes for parallel work.
type Runtime struct {
	mu       sync.Mutex
	agent    *core.Agent
	provider string
	model    string
	cwd      string
	// modelCatalog is a private metadata snapshot for dynamic providers.
	modelCatalog              []provider.Model
	modelCatalogAuthoritative bool

	// activeCancel is set while a Prompt or Compact is running.
	activeCancel context.CancelFunc
	activeDone   chan struct{}

	// closed signals that Close has been called.
	closed bool
}

// New constructs a Runtime from cfg. Returns an error if no
// credential is available for the requested provider.
func New(cfg Config) (*Runtime, error) {
	return NewContext(context.Background(), cfg)
}

// NewContext constructs a Runtime from cfg and uses ctx for credential
// resolution and initial model catalog discovery. Canceling ctx stops setup
// and any refresh started for this runtime.
func NewContext(ctx context.Context, cfg Config) (*Runtime, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	webSearchPolicy := subagents.WebSearchDeny
	for _, name := range cfg.Tools {
		if name == "web_search" {
			webSearchPolicy = subagents.WebSearchAllow
			break
		}
	}
	cwd, err := sdkCWD(cfg.CWD)
	if err != nil {
		return nil, err
	}
	args := agent.Args{
		Env:                    os.Environ(),
		Mode:                   agent.ModeJSON, // headless
		Provider:               cfg.Provider,
		Model:                  cfg.Model,
		CWD:                    cwd,
		APIKey:                 cfg.APIKey,
		BaseURL:                cfg.BaseURL,
		SystemPrompt:           cfg.SystemPrompt,
		AppendSystemPrompt:     cfg.AppendSystemPrompt,
		Reasoning:              cfg.Reasoning,
		Temperature:            cfg.Temperature,
		MaxSteps:               cfg.MaxSteps,
		DisableRepetitionGuard: cfg.DisableRepetitionGuard,
		Tools:                  cfg.Tools,
		NoTools:                cfg.NoTools,
		WebSearchPolicy:        webSearchPolicy,
		NoSess:                 true, // SDK callers manage persistence themselves
		NoAdvisor:              true, // embedders never inherit the user's advisor config
	}
	r, err := agent.ResolveSDK(ctx, args)
	if err != nil {
		return nil, err
	}
	if cfg.Lock && r.Sandbox != nil {
		r.Sandbox.Lock()
	}
	ag := r.NewAgent()
	return &Runtime{
		agent:                     ag,
		provider:                  r.Provider,
		model:                     r.Model,
		cwd:                       r.CWD,
		modelCatalog:              r.ModelCatalogSnapshot(),
		modelCatalogAuthoritative: r.ModelCatalogIsAuthoritative(),
	}, nil
}

// Provider returns the active provider id.
func (r *Runtime) Provider() string { r.mu.Lock(); defer r.mu.Unlock(); return r.provider }

// Model returns the active model id.
func (r *Runtime) Model() string { r.mu.Lock(); defer r.mu.Unlock(); return r.model }

// CWD returns the working directory the agent operates in.
func (r *Runtime) CWD() string { r.mu.Lock(); defer r.mu.Unlock(); return r.cwd }

// Messages returns a copy of the current transcript.
func (r *Runtime) Messages() []Message {
	if r.agent == nil {
		return nil
	}
	src := r.agent.Messages()
	out := make([]Message, len(src))
	for i, m := range src {
		out[i] = Message{
			Role:    string(m.Role),
			Content: convertContent(m.Content),
			Time:    m.Time.Format("2006-01-02T15:04:05Z"),
		}
	}
	return out
}

// SetMessages replaces the transcript. Use to seed history from a
// session file or to clear with nil.
func (r *Runtime) SetMessages(msgs []Message) {
	if r.agent == nil {
		return
	}
	out := make([]provider.Message, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, provider.Message{
			Role:    provider.Role(m.Role),
			Content: rebuildContent(m.Content),
		})
	}
	r.agent.SetMessages(out)
}

// SetPlan replaces the agent-owned checklist. Use to seed plan state from a
// session file so `show` and indexed updates see the persisted steps instead
// of an empty plan. A plan is session-scoped, so seed it alongside SetMessages.
func (r *Runtime) SetPlan(steps []PlanStep) {
	if r.agent == nil {
		return
	}
	out := make([]core.PlanStep, len(steps))
	for i, step := range steps {
		out[i] = core.PlanStep{Step: step.Step, Status: core.PlanStepStatus(step.Status)}
	}
	r.agent.SetPlan(out)
}

// Plan returns a copy of the agent-owned checklist.
func (r *Runtime) Plan() []PlanStep {
	if r.agent == nil {
		return nil
	}
	src := r.agent.CurrentPlan()
	if len(src) == 0 {
		return nil
	}
	out := make([]PlanStep, len(src))
	for i, step := range src {
		out[i] = PlanStep{Step: step.Step, Status: string(step.Status)}
	}
	return out
}

// Cost returns the cumulative usage and dollar cost for this Runtime.
func (r *Runtime) Cost() Usage {
	if r.agent == nil {
		return Usage{}
	}
	u := r.agent.Cost()
	return Usage{
		Input:               u.InputTokens,
		Output:              u.OutputTokens,
		Reasoning:           sdkReasoningTokens(u),
		CacheRead:           u.CacheReadTokens,
		CacheWrite:          u.CacheWriteTokens,
		CacheMeasuredPrompt: u.CacheMeasuredPromptTokens,
		CacheMeasuredRead:   u.CacheMeasuredReadTokens,
		CostUSD:             u.CostUSD,
	}
}

// Prompt sends a user message and runs the agent loop. Returns a
// channel that emits one Event per agent action, closed when the
// turn finishes (cleanly or with error). Only one Prompt may be
// active at a time per Runtime; concurrent calls return ErrBusy.
func (r *Runtime) Prompt(ctx context.Context, text string, images []Image) (<-chan Event, error) {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil, ErrClosed
	}
	if r.activeCancel != nil {
		r.mu.Unlock()
		return nil, ErrBusy
	}
	if r.agent == nil {
		r.mu.Unlock()
		return nil, fmt.Errorf("sdk: no agent (login first via /login or set credentials)")
	}
	subCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	r.activeCancel = cancel
	r.activeDone = done
	r.mu.Unlock()

	imgBlocks := make([]provider.ImageBlock, 0, len(images))
	for _, img := range images {
		imgBlocks = append(imgBlocks, provider.ImageBlock{MimeType: img.MimeType, Data: img.Data})
	}

	out := make(chan Event, 16)
	go func() {
		defer close(out)
		defer func() {
			r.mu.Lock()
			r.activeCancel = nil
			r.activeDone = nil
			close(done)
			r.mu.Unlock()
		}()
		err := r.agent.Prompt(subCtx, text, imgBlocks, func(ev core.AgentEvent) {
			out <- toEvent(ev)
		})
		if err != nil && !errors.Is(err, context.Canceled) {
			out <- Event{Type: "error", Error: err.Error()}
		}
	}()
	return out, nil
}

// Cancel interrupts the active Prompt, if any. Safe to call when no
// prompt is in flight (no-op).
func (r *Runtime) Cancel() {
	r.mu.Lock()
	cancel := r.activeCancel
	r.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// Compact summarises the current transcript into a single synthetic
// user message, freeing up context. Blocks until done.
func (r *Runtime) Compact(ctx context.Context, customInstructions string) (CompactResult, error) {
	if r.agent == nil {
		return CompactResult{}, fmt.Errorf("sdk: no agent")
	}
	r.mu.Lock()
	if r.activeCancel != nil {
		r.mu.Unlock()
		return CompactResult{}, ErrBusy
	}
	subCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	r.activeCancel = cancel
	r.activeDone = done
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		r.activeCancel = nil
		r.activeDone = nil
		close(done)
		r.mu.Unlock()
	}()

	summary, err := r.agent.Compact(subCtx, core.CompactTail(r.agent.MessageCount()), nil)
	if err != nil {
		return CompactResult{}, err
	}
	return CompactResult{Summary: summary, Messages: r.Messages()}, nil
}

// SetModel switches the active model. Same provider only; for cross-
// provider switches, create a new Runtime.
func (r *Runtime) SetModel(model string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.agent == nil {
		return fmt.Errorf("sdk: no agent")
	}
	if r.activeCancel != nil {
		return ErrBusy
	}
	model = strings.TrimSpace(model)
	if model == "" {
		return fmt.Errorf("sdk: model must not be empty")
	}

	var metadata provider.Model
	found := false
	if r.provider == provider.ProviderOpenCodeGo {
		for _, candidate := range r.modelCatalog {
			if candidate.ID == model {
				metadata = candidate
				found = true
				break
			}
		}
		if !found && r.modelCatalogAuthoritative {
			return fmt.Errorf("unknown model %q (provider=%q)", model, r.provider)
		}
		if !found {
			metadata = provider.DynamicOpenCodeGoModel(r.provider, model, "")
		}
	} else {
		var err error
		metadata, err = provider.FindModel(r.provider, model)
		if err != nil {
			return err
		}
		found = true
	}
	if found || r.provider == provider.ProviderOpenCodeGo {
		if setter, ok := r.agent.Client.(provider.ModelMetadataSetter); ok {
			setter.SetModelMetadata(metadata)
		}
		if metadata.ContextWindow > 0 {
			r.agent.ContextWindow = metadata.ContextWindow
		}
		if metadata.MaxOutput > 0 {
			r.agent.MaxTokens = metadata.MaxOutput
		}
	}
	r.agent.Model = model
	r.model = model
	return nil
}

// SetReasoning changes the reasoning level used by subsequent prompts.
func (r *Runtime) SetReasoning(level string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.agent == nil {
		return fmt.Errorf("sdk: no agent")
	}
	reasoning := provider.NormalizeReasoning(level)
	switch reasoning {
	case "", "minimum", "low", "medium", "high", "xhigh", "max":
		r.agent.Reasoning = reasoning
		return nil
	default:
		return fmt.Errorf("sdk: reasoning must be off|minimum|low|medium|high|xhigh|max")
	}
}

// State returns a snapshot of the runtime's current state. Useful for
// driving UIs.
func (r *Runtime) State() State {
	r.mu.Lock()
	defer r.mu.Unlock()
	return State{
		Provider:     r.provider,
		Model:        r.model,
		Reasoning:    r.agent.Reasoning,
		CWD:          r.cwd,
		Busy:         r.activeCancel != nil,
		MessageCount: len(r.Messages()),
	}
}

// Close releases resources held by the Runtime. Cancels any active
// prompt. Subsequent calls return ErrClosed.
func (r *Runtime) Close() error {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	r.closed = true
	cancel := r.activeCancel
	done := r.activeDone
	r.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
	r.mu.Lock()
	ag := r.agent
	r.mu.Unlock()
	if ag != nil {
		return agenttools.CloseLSPManagers(ag.ToolsSnapshot())
	}
	return nil
}

// ListModels returns every model known to the runtime for the
// current provider (catalog + live discovery if cached).
func (r *Runtime) ListModels() []ModelInfo {
	r.mu.Lock()
	providerName := r.provider
	models := append([]provider.Model(nil), r.modelCatalog...)
	r.mu.Unlock()
	if providerName != provider.ProviderOpenCodeGo {
		models = provider.ModelsForProvider(providerName)
	}
	out := make([]ModelInfo, 0, len(models))
	for _, m := range models {
		out = append(out, ModelInfo{
			ID:            m.ID,
			Provider:      m.Provider,
			ContextWindow: m.ContextWindow,
			MaxOutput:     m.MaxOutput,
			Reasoning:     m.Reasoning,
		})
	}
	return out
}

// ---- public errors ----

// ErrBusy is returned when a Prompt or Compact is started while
// another is in flight on the same Runtime.
var ErrBusy = errors.New("sdk: runtime is busy")

// ErrClosed is returned by methods on a Runtime after Close.
var ErrClosed = errors.New("sdk: runtime is closed")

// sdkCWD anchors the SDK session cwd at this client process: empty means the
// process cwd and relative paths are made absolute before tools see them.
func sdkCWD(cwd string) (string, error) {
	if cwd == "" {
		wd, err := os.Getwd()
		if err != nil {
			return "", fmt.Errorf("sdk: resolve cwd: %w", err)
		}
		cwd = wd
	}
	if !filepath.IsAbs(cwd) {
		abs, err := filepath.Abs(cwd)
		if err != nil {
			return "", fmt.Errorf("sdk: resolve cwd %q: %w", cwd, err)
		}
		cwd = abs
	}
	return cwd, nil
}
