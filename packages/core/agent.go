package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/bnema/zut/packages/provider"
	"github.com/google/uuid"
)

var (
	ErrStreamIdleTimeout = errors.New("provider stream idle timeout")
	ErrMaxSteps          = errors.New("agent model step limit exceeded")
)

const (
	DefaultStreamIdleTimeout = 5 * time.Minute
	DefaultStreamMaxRetries  = 5
)

// QueuedMessage waits for the next model-call boundary. Ordinary user input
// skips unstarted calls in the current tool batch after its first call finishes.
type QueuedMessage struct {
	// SubmissionSequence is an optional host-assigned order for draft recall.
	SubmissionSequence uint64 `json:"-"`
	Text               string
	Images             []provider.ImageBlock
	// HostEvent distinguishes host evidence from ordinary input so hosts can
	// retain it after a failed turn. Explicit cancellation may still discard it.
	HostEvent bool
	// Origin is an optional host label for the source of a waiting message.
	// It is not copied to the transcript.
	Origin string `json:"-"`
	// Accepted is when the message was first accepted. Zero means now. Draining
	// fills it, so a message queued again keeps its time.
	Accepted time.Time `json:"-"`
	// Meta is copied to the appended transcript message, so hosts can tag
	// host messages (for example advisor notes) for rendering and replay.
	Meta map[string]string
}

type queuedMessage struct {
	message  QueuedMessage
	accepted time.Time
}

// requestOpenError marks a failure returned before a provider stream exists.
// Provider clients own retries for this phase; the agent retry budget is only
// for reconnecting a stream that opened and then failed.
type requestOpenError struct{ err error }

func (e *requestOpenError) Error() string { return e.err.Error() }
func (e *requestOpenError) Unwrap() error { return e.err }

// Agent is a stateful conversation bound to a provider client, a model,
// and a set of tools.
type Agent struct {
	Client provider.Client
	Model  string
	// System is mutex-protected; use SetSystemPrompt to write it and
	// PromptConfig to read it.
	System string
	// Tools is mutex-protected; use SetTools to write it and PromptConfig
	// or ToolsSnapshot to read it.
	Tools    Registry
	MaxSteps int
	// DisableRepetitionGuard opts out of repeated-content detection for
	// intentional polling workflows.
	DisableRepetitionGuard bool
	Reasoning              string
	Temperature            *float32
	// FastMode requests the OpenAI fast service tier. The provider boundary
	// rejects it for providers that do not support that contract.
	FastMode bool
	// CacheTTL requests a longer provider prompt-cache lifetime for turn
	// requests. Only long-lived interactive root sessions should set it:
	// longer-lived cache writes cost more, which short-lived children never
	// recover.
	CacheTTL string

	// deferredTurnContext holds extension turn context withheld while a
	// native server tool call awaits its continuation. Guarded by mu.
	deferredTurnContext string

	// serverAdvisor is passed through as Request.Advisor on executor turns and
	// on side requests that share their cached prefix (not on titles or
	// serialized compaction). Guarded by mu.
	serverAdvisor *provider.NativeAdvisor
	// serverAdvisorFunc, when set, replaces serverAdvisor and is evaluated
	// on every executor request so hosts can drop a stale native advisor.
	// Guarded by mu; called without it.
	serverAdvisorFunc func() *provider.NativeAdvisor
	// watcher observes the loop; see Watcher. Guarded by mu.
	watcher Watcher

	// ContextWindow is the effective input context capacity retained from
	// model resolution. Hosts use it for proactive compaction even when the
	// model was synthesized for an open-catalog provider.
	ContextWindow int

	// MaxTokens caps the model's output tokens per turn. Zero leaves
	// the field unset on the provider request, letting each provider
	// apply its own default (which can be conservative, e.g. Bedrock
	// defaults to 4096, truncating long writes/edits). Hosts populate
	// this from the resolved model's MaxOutput so large single-turn
	// responses aren't silently cut off with stopReason=length.
	MaxTokens int

	// BeforeToolExecute, if set, is called immediately before each
	// tool runs. Returning (allowed=false, reason) short-circuits
	// the call with an error result containing reason. Optionally,
	// returning a non-nil modifiedArgs replaces the JSON args the
	// tool will see, which lets guards redact / augment / patch the
	// model's request without rewriting the transcript. Empty or
	// malformed modifiedArgs is ignored.
	BeforeToolExecute func(call provider.ToolCallBlock) (allowed bool, reason string, modifiedArgs json.RawMessage)

	// BeforeToolExecuteContext is BeforeToolExecute with the context of the
	// call, which may end before the turn does (a nested call ends with its
	// parent tool). A hook that blocks must stop waiting and refuse the call
	// when ctx ends. When both are set both run, this one second on the first
	// one's rewritten arguments, and either can refuse.
	BeforeToolExecuteContext func(ctx context.Context, call provider.ToolCallBlock) (allowed bool, reason string, modifiedArgs json.RawMessage)

	// BeforeTurn, if set, is called before each turn's model call.
	// Returning (allowed=false, reason) aborts the turn; reason is
	// surfaced as an assistant-like status line. Used for rate-
	// limiting, business-hour gates, and deny-by-default setups.
	BeforeTurn func(step int) (allowed bool, reason string)

	// BeforeTurnContext is the richer turn-start hook. It receives the
	// current turn context so blocking interception can honor cancellation.
	// It may return a bounded, non-transcript context string that is appended
	// to the provider request's system prompt for this turn only. When set, it
	// replaces BeforeTurn so a host can combine approval and context
	// collection into one lifecycle round trip.
	BeforeTurnContext func(ctx context.Context, step int) (allowed bool, reason, context string)

	// HostContext returns bounded host-owned context for the current turn. It is
	// composed with extension context instead of replacing extension hooks.
	HostContext func(ctx context.Context) string

	// MachineState returns what the model should now know about the machine,
	// or an empty text for nothing new. It is asked before each model request
	// with the cursor of its last block and whether a user message arrived
	// since. It runs on the turn goroutine and must be quick.
	MachineState func(ctx context.Context, cursor string, newMessage bool) (text, next string)

	// SharedContext returns what runs beside this agent, as a block for the
	// model and a key. The block is added to the transcript only when the key
	// differs from the one of the latest block, so a change the key leaves out
	// costs nothing. An empty text means there is nothing to show.
	SharedContext func(ctx context.Context) (text, key string)

	// SharedNotes returns the notes that this agent has not been given yet, as
	// a block for the model, and the cursor that stands for having read them.
	// cursor is the one saved with the latest notes block of the transcript,
	// empty when there is none; it is opaque to core. An empty text adds
	// nothing.
	SharedNotes func(ctx context.Context, cursor string) (text, next string)

	// CommitToolResult, if set, commits extension/tool metadata immediately
	// after each tool call completes. Returning an error converts the result to
	// an error before it is appended to the transcript or sent to the provider.
	CommitToolResult func(id string, result ToolResult) error
	// OnToolResult observes the final result after CommitToolResult succeeds or
	// converts it to an error.
	OnToolResult func(id string, result ToolResult)

	// BeforeAssistantMessage, if set, is called after the model's
	// final assistant message is assembled but before it's appended
	// to the transcript. Returning (allowed=false) suppresses both
	// the transcript append and the UI event. A non-empty
	// replacement rewrites the visible text for the user while
	// leaving the model's original text in the transcript (so the
	// model can still see what it said in subsequent turns).
	BeforeAssistantMessage func(text string) (allowed bool, reason, replacement string)

	// MaxRetries controls reconnection attempts for transient failures after the
	// provider stream opens. Zero disables this retry layer.
	MaxRetries int
	// MaxIdleRetries bounds idle-timeout retries independently of MaxRetries.
	// Zero disables idle retries; NewAgent defaults to one, without backoff.
	MaxIdleRetries int
	// RetryBaseDelay is doubled for each transient retry; zero uses 2s.
	RetryBaseDelay time.Duration
	// StreamIdleTimeout cancels an individual provider stream when it emits no
	// events for this duration. Zero leaves the stream unbounded.
	StreamIdleTimeout time.Duration
	streamIdleTimer   func(time.Duration) (<-chan time.Time, func(), func())

	// OnEvent, if set, mirrors every AgentEvent the loop emits to
	// this callback in addition to the per-Prompt sink. Used by the
	// extension manager to fan events out to subscribed extensions
	// without each caller having to compose sinks manually.
	OnEvent func(AgentEvent)

	// OnMessageAppended, if set, fires every time a message is
	// appended to the in-memory transcript by the agent loop — the
	// initial user prompt, each finalised assistant message, and
	// each tool-results message (plus the synthetic OpenAI image
	// mirror, if any). Hosts wire this to the on-disk session so
	// that turns are durable as soon as they happen, instead of
	// only being flushed on a clean exit.
	OnMessageAppended func(provider.Message)

	// OnUsage, if set, fires after every turn's usage row arrives,
	// carrying the cumulative usage for the session. Hosts wire
	// this to the on-disk session so the persisted total stays
	// current and a crash recovers the right cost figure.
	OnUsage func(cumulative provider.Usage)

	// OnRetryLifecycle receives sanitized retry audit records. It never
	// receives provider error text or response bodies.
	OnRetryLifecycle func(RetryLifecycleRecord)

	// OnTranscriptCompacted, if set, fires after Compact replaces the
	// in-memory transcript with the synthetic summary plus kept tail.
	// Hosts wire this to append an explicit compaction checkpoint to
	// the session log; per-message append hooks do not fire for this
	// wholesale transcript replacement.
	OnTranscriptCompacted func(messages []provider.Message)

	// OnSkillsRetained, if set, fires with the full retained-skill list after
	// a skill tool result or a tagged user message changed it (see
	// InvokedSkillsMetaKey). Hosts persist it in session metadata. Calls are
	// serialized in change order; the callback may read agent state but must
	// not call RetainSkill, which would deadlock.
	OnSkillsRetained func(skills []RetainedSkill)

	// SkillSheets, if set, builds the guidance compaction shows for each
	// retained skill. Without it the block lists names and paths only.
	SkillSheets SkillSheetResolver

	mu       sync.Mutex
	messages []provider.Message
	// plan is the agent-owned task checklist. It is mutex-protected; use
	// SetPlan to seed it and CurrentPlan to read it.
	plan []PlanStep
	// rules is the durable user-instruction registry; see SetRules.
	rules []Rule
	// skills are the skills used in this session, rendered after compaction;
	// see RetainSkill.
	skills []RetainedSkill
	// skillsPersistMu orders RetainSkill updates with their OnSkillsRetained
	// callbacks. It is taken before mu and never while holding it.
	skillsPersistMu sync.Mutex
	// rev increments whenever the transcript slice is replaced or a
	// message is appended. The TUI uses it as a cheap redraw cache key
	// so editor-only typing doesn't copy/rebuild a long transcript on
	// every keypress.
	rev  uint64
	cost CostTracker
	// promptCache describes the last turn request the provider cached, or nil.
	// Guarded by mu.
	promptCache *promptCacheState

	// queued holds user messages submitted while the agent is busy.
	// The loop appends them as normal user messages at safe
	// boundaries: before the next model call after a tool batch, or
	// after a text-only assistant turn finishes. It never interrupts
	// a running tool or cancels an in-flight provider request.
	queued []queuedMessage
	// deniedToolCall tracks whether any tool invocation was refused at the
	// execution boundary (guard or confirmation denial) during the current
	// top-level runLoop invocation. A denied invocation must not gain a
	// recovery prompt urging more actions.
	deniedToolCall bool
	// repetition state is agent-owned rather than transcript-derived so it
	// survives compaction and automated Prompt/Continue boundaries.
	repetition            repetitionGuardState
	timeContext           agentTimeContext
	hasSessionTimeContext bool
	// sessionID identifies this conversation thread. cacheSessionID identifies
	// the root prompt-cache affinity and may be shared by resident child
	// threads. Hosts bind both before the first provider request; unbound
	// agents allocate one shared ephemeral value for the process lifetime.
	sessionID              string
	cacheSessionID         string
	providerRequestStarted bool
}

// NewAgent returns an Agent with sensible defaults.
func NewAgent(client provider.Client, model, system string, tools Registry) *Agent {
	return &Agent{
		Client:            client,
		Model:             model,
		System:            system,
		Tools:             tools,
		MaxSteps:          0, // 0 = unlimited
		MaxRetries:        DefaultStreamMaxRetries,
		MaxIdleRetries:    1,
		RetryBaseDelay:    2 * time.Second,
		StreamIdleTimeout: DefaultStreamIdleTimeout,
		timeContext:       newAgentTimeContext(time.Now()),
	}
}

// BindSessionID binds a root conversation's durable session as both its
// thread identity and prompt-cache affinity. Resident children use
// BindRequestIdentity to retain their own thread while sharing their root's
// cache affinity.
func (a *Agent) BindSessionID(id string) error {
	return a.BindRequestIdentity(id, id)
}

// BindRequestIdentity assigns the stable root cache and thread identities
// before the first provider request.
func (a *Agent) BindRequestIdentity(cacheSessionID, threadID string) error {
	cacheSessionID = strings.TrimSpace(cacheSessionID)
	threadID = strings.TrimSpace(threadID)
	if cacheSessionID == "" || threadID == "" {
		return errors.New("cache session ID and thread ID are required")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.providerRequestStarted {
		return errors.New("cannot change request identity after the first provider request")
	}
	a.cacheSessionID = cacheSessionID
	a.sessionID = threadID
	return nil
}

// SessionID returns the stable conversation-thread identity, allocating an
// ephemeral identity when persistence is disabled and the host did not bind
// one during runtime assembly.
func (a *Agent) SessionID() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.ensureRequestIdentityLocked()
	return a.sessionID
}

// CacheSessionID returns the stable root cache-affinity identity.
func (a *Agent) CacheSessionID() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.ensureRequestIdentityLocked()
	return a.cacheSessionID
}

func (a *Agent) ensureRequestIdentityLocked() {
	if a.sessionID == "" {
		a.sessionID = uuid.NewString()
	}
	if a.cacheSessionID == "" {
		a.cacheSessionID = a.sessionID
	}
}

func (a *Agent) beginTurn() provider.RequestContext {
	a.mu.Lock()
	a.ensureRequestIdentityLocked()
	context := provider.RequestContext{CacheSessionID: a.cacheSessionID, ThreadID: a.sessionID, TurnID: uuid.NewString()}
	a.mu.Unlock()
	return context
}

func (a *Agent) beginProviderRequest() {
	a.mu.Lock()
	a.providerRequestStarted = true
	a.mu.Unlock()
}

// SetFastMode changes the service-tier preference for the next model call.
// It is safe to use while a turn is in flight; the active turn keeps the
// value it already captured.
func (a *Agent) SetFastMode(enabled bool) {
	a.mu.Lock()
	a.FastMode = enabled
	a.mu.Unlock()
}

// SetServerAdvisor sets or clears (nil) the provider-native advisor sent with
// every executor request.
func (a *Agent) SetServerAdvisor(adv *provider.NativeAdvisor) {
	if adv != nil {
		c := *adv
		adv = &c
	}
	a.mu.Lock()
	a.serverAdvisor = adv
	a.mu.Unlock()
}

// SetServerAdvisorFunc installs (or clears with nil) a per-request source for
// the provider-native advisor. When set it takes precedence over
// SetServerAdvisor for executor requests; compaction and titles never use it.
func (a *Agent) SetServerAdvisorFunc(f func() *provider.NativeAdvisor) {
	a.mu.Lock()
	a.serverAdvisorFunc = f
	a.mu.Unlock()
}

// requestServerAdvisor returns the native advisor for one executor request.
func (a *Agent) requestServerAdvisor() *provider.NativeAdvisor {
	a.mu.Lock()
	f := a.serverAdvisorFunc
	a.mu.Unlock()
	if f == nil {
		return a.ServerAdvisor()
	}
	adv := f()
	if adv == nil {
		return nil
	}
	c := *adv
	return &c
}

// ServerAdvisor returns a copy of the provider-native advisor, or nil.
func (a *Agent) ServerAdvisor() *provider.NativeAdvisor {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.serverAdvisor == nil {
		return nil
	}
	c := *a.serverAdvisor
	return &c
}

// FastModeEnabled returns the service-tier preference for a model call.
func (a *Agent) FastModeEnabled() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.FastMode
}

// QueueMessage queues a text and image prompt to be injected as a user message
// at the next safe boundary of the active agent loop. It is non-blocking in the
// sense that it never waits for model/tool work; it only takes the transcript
// mutex briefly. Prompts without text or images are ignored.
func (a *Agent) QueueMessage(text string, images []provider.ImageBlock) bool {
	return a.QueuePrompt(QueuedMessage{Text: text, Images: images})
}

// QueuePrompt queues a prompt with its host provenance at the next safe boundary.
func (a *Agent) QueuePrompt(prompt QueuedMessage) bool {
	prompt.Text = strings.TrimSpace(prompt.Text)
	if prompt.Text == "" && len(prompt.Images) == 0 {
		return false
	}
	message := cloneQueuedMessage(prompt)
	a.mu.Lock()
	accepted := message.Accepted
	if accepted.IsZero() {
		accepted = time.Now()
	}
	a.queued = append(a.queued, queuedMessage{message: message, accepted: accepted})
	a.mu.Unlock()
	return true
}

// PendingQueuedMessages returns a snapshot of user messages waiting
// to be injected. Used by hosts to render the visible "sliding in"
// chips without consuming them.
func (a *Agent) PendingQueuedMessages() []QueuedMessage {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]QueuedMessage, len(a.queued))
	for i, queued := range a.queued {
		out[i] = cloneQueuedMessage(queued.message)
	}
	return out
}

// QueuedMessageCount returns the number of messages waiting to be
// injected at the next safe boundary.
func (a *Agent) QueuedMessageCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.queued)
}

// PopQueuedMessage removes and returns the most recently queued message,
// including host events.
func (a *Agent) PopQueuedMessage() (QueuedMessage, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := len(a.queued)
	if n == 0 {
		return QueuedMessage{}, false
	}
	message := cloneQueuedMessage(a.queued[n-1].message)
	a.queued = a.queued[:n-1]
	return message, true
}

// PopQueuedUserMessage removes the most recently queued ordinary input,
// leaving host evidence in place and preserving the remaining queue order.
func (a *Agent) PopQueuedUserMessage() (QueuedMessage, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for index := len(a.queued) - 1; index >= 0; index-- {
		if a.queued[index].message.HostEvent {
			continue
		}
		message := cloneQueuedMessage(a.queued[index].message)
		copy(a.queued[index:], a.queued[index+1:])
		a.queued[len(a.queued)-1] = queuedMessage{}
		a.queued = a.queued[:len(a.queued)-1]
		return message, true
	}
	return QueuedMessage{}, false
}

// DrainQueuedMessages discards and returns every queued message.
// Hosts use this on explicit cancel/clear so stale follow-ups do
// not run after the user aborted the turn.
func (a *Agent) DrainQueuedMessages() []QueuedMessage {
	queued := a.drainQueuedMessages()
	out := make([]QueuedMessage, len(queued))
	for i, message := range queued {
		out[i] = cloneQueuedMessage(message.message)
		out[i].Accepted = message.accepted
	}
	return out
}

func cloneQueuedMessage(message QueuedMessage) QueuedMessage {
	clone := QueuedMessage{Text: message.Text, HostEvent: message.HostEvent, Origin: message.Origin, SubmissionSequence: message.SubmissionSequence, Accepted: message.Accepted}
	if len(message.Meta) > 0 {
		clone.Meta = make(map[string]string, len(message.Meta))
		for k, v := range message.Meta {
			clone.Meta[k] = v
		}
	}
	if len(message.Images) == 0 {
		return clone
	}
	clone.Images = make([]provider.ImageBlock, len(message.Images))
	for i, image := range message.Images {
		clone.Images[i] = image
		clone.Images[i].Data = append([]byte(nil), image.Data...)
	}
	return clone
}

func (a *Agent) drainQueuedMessages() []queuedMessage {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := append([]queuedMessage(nil), a.queued...)
	a.queued = nil
	return out
}

// deliverQueuedAtBoundary appends queued follow-ups before the next model
// call. While a native server tool call awaits its pause_turn continuation,
// follow-ups stay queued: a user message between the call and its
// continuation would abandon it. It reports whether a message was delivered.
func (a *Agent) deliverQueuedAtBoundary(sink func(AgentEvent)) bool {
	if a.QueuedMessageCount() == 0 {
		return false
	}
	a.mu.Lock()
	pending := awaitingServerToolResume(a.messages)
	a.mu.Unlock()
	if pending && a.requestServerAdvisor() != nil {
		return false
	}
	queued := a.drainQueuedMessages()
	if len(queued) == 0 {
		return false
	}
	a.appendQueuedAsUser(queued, sink)
	return true
}

func (a *Agent) appendQueuedAsUser(messages []queuedMessage, sink func(AgentEvent)) {
	for _, queued := range messages {
		accepted := queued.accepted
		if accepted.IsZero() {
			accepted = time.Now()
		}
		content := make([]provider.Content, 0, 1+len(queued.message.Images))
		if queued.message.Text != "" {
			content = append(content, provider.TextBlock{Text: queued.message.Text})
		}
		for _, image := range queued.message.Images {
			content = append(content, image)
		}
		msg := provider.Message{
			Role:    provider.RoleUser,
			Content: content,
			Time:    accepted,
			Meta:    queued.message.Meta,
		}
		a.mu.Lock()
		if !queued.message.HostEvent {
			a.repetition = repetitionGuardState{}
		}
		a.messages = append(a.messages, msg)
		a.rev++
		a.mu.Unlock()
		a.fireMessageAppended(msg)
		a.retainInvokedSkills(msg)
		if sink != nil {
			sink(EvUserMessage{Message: msg})
		}
	}
}

// Messages returns a copy of the current transcript.
func (a *Agent) Messages() []provider.Message {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]provider.Message, len(a.messages))
	copy(out, a.messages)
	return out
}

// MessageCount returns the current transcript length without copying it.
func (a *Agent) MessageCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.messages)
}

// MessagesFrom returns a copy of the transcript suffix beginning at from and
// the total transcript length observed under the same lock.
func (a *Agent) MessagesFrom(from int) ([]provider.Message, int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if from < 0 {
		from = 0
	}
	if from > len(a.messages) {
		from = len(a.messages)
	}
	out := make([]provider.Message, len(a.messages)-from)
	copy(out, a.messages[from:])
	return out, len(a.messages)
}

// Revision returns a monotonically increasing transcript version.
// It is cheap to query and changes whenever Messages() would return
// different transcript content because of append/set operations.
func (a *Agent) Revision() uint64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.rev
}

// SetTools swaps the tool registry. Used by /reload-ext to hand
// the agent a fresh registry after extension subprocesses have been
// respawned (and their freshly-registered tools merged in).
func (a *Agent) SetTools(reg Registry) {
	a.mu.Lock()
	a.Tools = reg
	a.mu.Unlock()
}

// SetClient swaps the provider client. Call it only while no turn or
// compaction runs. A prediction, or a cancelled turn still opening its stream,
// keeps the client it started with.
func (a *Agent) SetClient(client provider.Client) {
	a.mu.Lock()
	a.Client = client
	a.mu.Unlock()
}

// SetSystemPrompt replaces the system prompt used for subsequent turns.
func (a *Agent) SetSystemPrompt(system string) {
	a.mu.Lock()
	a.System = system
	a.mu.Unlock()
}

// SetPromptConfig atomically replaces the system prompt and tool registry.
// It returns the previous registry so the caller can close resources that are
// no longer owned by the agent.
func (a *Agent) SetPromptConfig(system string, tools Registry) Registry {
	a.mu.Lock()
	defer a.mu.Unlock()
	oldTools := a.Tools
	a.System = system
	a.Tools = tools
	return oldTools
}

// PromptConfig returns a consistent snapshot of the system prompt and tools
// used to construct a provider request.
func (a *Agent) PromptConfig() (string, Registry) {
	a.mu.Lock()
	defer a.mu.Unlock()
	tools := make(Registry, len(a.Tools))
	for name, tool := range a.Tools {
		tools[name] = tool
	}
	return a.System, tools
}

// ToolsSnapshot returns a copy of the current tool registry.
func (a *Agent) ToolsSnapshot() Registry {
	a.mu.Lock()
	defer a.mu.Unlock()
	tools := make(Registry, len(a.Tools))
	for name, tool := range a.Tools {
		tools[name] = tool
	}
	return tools
}

// HasTool reports whether the current registry contains name, without
// copying the registry.
func (a *Agent) HasTool(name string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	_, ok := a.Tools[name]
	return ok
}

// SetMessages replaces the transcript without changing repetition history.
// Call ResetRepetitionGuard when replacing it for a new conversation.
func (a *Agent) SetMessages(msgs []provider.Message) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.promptCache = nil
	a.messages = append(a.messages[:0], msgs...)
	a.rev++
}

// RestoreMessages replaces a transcript without resetting loop detection.
// Use it when rolling back a failed compaction/transcript replacement.
func (a *Agent) RestoreMessages(msgs []provider.Message) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.promptCache = nil
	a.messages = append(a.messages[:0], msgs...)
	a.rev++
}

// ResetRepetitionGuard clears repeated-content history for an explicit
// user action without replacing the transcript.
func (a *Agent) ResetRepetitionGuard() {
	a.mu.Lock()
	a.repetition = repetitionGuardState{}
	a.mu.Unlock()
}

// AppendUserContext adds a user-role message to the transcript without
// starting a model turn. Hosts use it for context gathered outside the agent
// loop, such as the output of an explicitly invoked shell command.
func (a *Agent) AppendUserContext(text string, meta map[string]string) {
	msg := provider.Message{
		Role:    provider.RoleUser,
		Content: []provider.Content{provider.TextBlock{Text: text}},
		Time:    time.Now(),
		Meta:    meta,
	}
	a.mu.Lock()
	a.messages = append(a.messages, msg)
	a.rev++
	a.mu.Unlock()
	a.fireMessageAppended(msg)
}

// Cost returns the cumulative usage.
func (a *Agent) Cost() provider.Usage {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.cost.Total
}

func (a *Agent) addUsage(usage provider.Usage) provider.Usage {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.cost.Add(usage)
}

// foldToolUsage moves usage reported by a tool result into the cumulative
// cost without touching the context gauge, notifies OnUsage, emits an
// external EvUsage when sink is set, and clears res.Usage so it is counted
// exactly once.
func (a *Agent) foldToolUsage(res *ToolResult, sink func(AgentEvent)) {
	if res.Usage == nil {
		return
	}
	u := *res.Usage
	res.Usage = nil
	a.mu.Lock()
	cum := a.cost.AddExternal(u)
	a.mu.Unlock()
	if sink != nil {
		sink(EvUsage{Usage: u, Cumulative: cum, External: true})
	}
	if a.OnUsage != nil {
		a.OnUsage(cum)
	}
}

// SeedCost sets the cumulative usage as a baseline before the first
// turn runs. Used when transferring state from another agent (model
// or provider switch) so the running cost meter doesn't reset to 0.
func (a *Agent) SeedCost(u provider.Usage) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.cost.Seed(u)
}

// LastTurnUsage returns the per-turn usage of the most recent
// completed turn. Drives the "context used" gauge in the status bar
// without waiting for the next turn to land.
func (a *Agent) LastTurnUsage() provider.Usage {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.cost.LastTurn
}

// SeedLastTurnUsage primes the per-turn snapshot. Used on resume so
// the gauge reflects the prompt size of the last turn in the session
// file instead of starting at zero.
func (a *Agent) SeedLastTurnUsage(u provider.Usage) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.cost.LastTurn = u
}

// fireMessageAppended invokes OnMessageAppended without holding the
// agent mutex, so the host's persistence callback can take its own
// locks without deadlocking the agent loop. Tolerates a nil hook so
// non-persisting callers (tests, RPC mode) don't have to set it.
func (a *Agent) fireMessageAppended(m provider.Message) {
	if a.OnMessageAppended != nil {
		a.OnMessageAppended(m)
	}
}

// Prompt sends a new user message and runs the agent loop until the model
// stops or an error occurs. It resets repeated-content tracking for the new
// request. Events are delivered via sink in order. sink must not block the
// caller for long; buffer as needed.
func (a *Agent) Prompt(ctx context.Context, text string, images []provider.ImageBlock, sink func(AgentEvent)) error {
	return a.PromptWithMeta(ctx, text, images, nil, sink)
}

// PromptWithMeta starts a turn and persists meta on its user message.
func (a *Agent) PromptWithMeta(ctx context.Context, text string, images []provider.ImageBlock, meta map[string]string, sink func(AgentEvent)) error {
	if text == "" && len(images) == 0 {
		return errors.New("prompt is empty")
	}
	if sink == nil {
		sink = func(AgentEvent) {}
	}
	sink = a.wrapSink(sink)
	content := []provider.Content{}
	if text != "" {
		content = append(content, provider.TextBlock{Text: text})
	}
	for _, img := range images {
		content = append(content, img)
	}
	user := provider.Message{Role: provider.RoleUser, Content: content, Time: time.Now(), Meta: meta}

	a.mu.Lock()
	a.messages = append(a.messages, user)
	a.rev++
	a.repetition = repetitionGuardState{}
	a.mu.Unlock()
	a.fireMessageAppended(user)
	a.retainInvokedSkills(user)
	sink(EvUserMessage{Message: user})

	return a.runLoop(ctx, sink, a.beginTurn(), true)
}

// Continue runs the agent loop against the existing transcript. Used
// after appending tool results manually or to retry.
func (a *Agent) Continue(ctx context.Context, sink func(AgentEvent)) error {
	if sink == nil {
		sink = func(AgentEvent) {}
	}
	sink = a.wrapSink(sink)
	return a.runLoop(ctx, sink, a.beginTurn(), false)
}

// wrapSink composes the per-call sink with a.OnEvent (if set) so the
// extension manager (or any other observer) sees every AgentEvent
// without having to thread itself through every Prompt callsite.
func (a *Agent) wrapSink(sink func(AgentEvent)) func(AgentEvent) {
	if a.OnEvent == nil {
		return sink
	}
	obs := a.OnEvent
	return func(ev AgentEvent) {
		obs(ev)
		sink(ev)
	}
}

// runLoop runs one turn. prompted says that it starts with a new message.
func (a *Agent) runLoop(ctx context.Context, sink func(AgentEvent), requestContext provider.RequestContext, prompted bool) error {
	if w := a.Watcher(); w != nil {
		w.RunStarted(ctx)
		defer a.endWatcherRun(w)
	}
	return a.runSteps(ctx, sink, requestContext, prompted)
}

func (a *Agent) runSteps(ctx context.Context, sink func(AgentEvent), requestContext provider.RequestContext, prompted bool) error {
	a.resetDeniedToolCalls()
	recoveryUsed := false
	for step := 1; a.MaxSteps <= 0 || step <= a.MaxSteps; step++ {
		// Messages queued while the agent was busy are delivered
		// before the next model call. This is the safe boundary:
		// any previous tool batch has completed (or skipped unstarted calls) and its
		// results have been appended, but no new provider request has
		// started yet.
		arrived := a.deliverQueuedAtBoundary(sink)
		if w := a.Watcher(); w != nil {
			a.foldWatcherUsage(w, sink)
		}
		if a.repetitionStopped() {
			sink(EvDone{})
			return a.repetitiveLoopError()
		}

		sink(EvTurnStart{Step: step, TurnID: requestContext.TurnID})
		turnContext := ""
		if a.BeforeTurnContext != nil {
			var allowed bool
			var reason string
			allowed, reason, turnContext = a.BeforeTurnContext(ctx, step)
			if !allowed {
				if reason == "" {
					reason = "turn blocked by extension guard"
				}
				sink(EvTurnEnd{Stop: provider.StopError, Err: fmt.Errorf("%s", reason)})
				sink(EvDone{})
				return nil
			}
		} else if a.BeforeTurn != nil {
			if allowed, reason := a.BeforeTurn(step); !allowed {
				if reason == "" {
					reason = "turn blocked by extension guard"
				}
				sink(EvTurnEnd{Stop: provider.StopError, Err: fmt.Errorf("%s", reason)})
				sink(EvDone{})
				return nil
			}
		}

		hostContext := ""
		if a.HostContext != nil {
			hostContext = a.HostContext(ctx)
		}
		a.appendDynamicContext(hostContext, turnContext)
		// New messages are the prompt and those queued while the turn runs.
		// Rows zut writes itself, like image mirrors, are neither.
		a.appendMachineState(ctx, step == 1 && prompted || arrived)
		a.appendSharedContext(ctx)
		a.appendSharedNotes(ctx)

		var (
			stop         provider.StopReason
			assistantMsg provider.Message
			err          error
		)
		// Idle retries extend the visible attempt budget only when used.
		maxAttempts := max(a.MaxRetries+1, 1)
		idleRetries, transientRetries := 0, 0
		for attempt := 0; ; attempt++ {
			before := a.MessageCount()
			stop, assistantMsg, err = a.oneTurn(ctx, sink, turnContext, requestContext, attempt, maxAttempts)
			sink(EvTurnEnd{Stop: stop, Err: err})
			if err == nil {
				break
			}
			if provider.IsContextOverflowError(err) {
				// A compaction must not extend the rejected conversation.
				a.mu.Lock()
				a.promptCache = nil
				a.mu.Unlock()
			}
			idleTimeout := errors.Is(err, ErrStreamIdleTimeout)
			retryCount := transientRetries
			if idleTimeout {
				retryCount = idleRetries
			}
			retryable := a.canRetryError(err, retryCount)
			var retryCtxErr error
			if retryable {
				retryCtxErr = ctx.Err()
				if retryCtxErr != nil {
					retryable = false
				}
			}
			reason := classifyRetryReason(err)
			if !errors.Is(err, context.Canceled) {
				a.fireRetryLifecycle(RetryLifecycleRecord{
					Event:       RetryLifecycleRequestFailed,
					Scope:       RetryScopeAgent,
					Attempt:     attempt + 1,
					MaxAttempts: maxAttempts,
					Reason:      reason,
					Terminal:    !retryable,
				})
			}
			if retryCtxErr != nil {
				return retryCtxErr
			}
			if !retryable {
				break
			}
			a.dropAssistantMessageAfter(before)
			var delay time.Duration
			retryReason := ""
			if idleTimeout {
				idleRetries++
				maxAttempts++
				retryReason = fmt.Sprintf("idle timeout (%d/%d)", idleRetries, a.MaxIdleRetries)
			} else {
				delay = a.retryDelay(transientRetries)
				transientRetries++
			}
			if retryErr := ctx.Err(); retryErr != nil {
				return retryErr
			}
			a.fireRetryLifecycle(RetryLifecycleRecord{
				Event:       RetryLifecycleRetryScheduled,
				Scope:       RetryScopeAgent,
				Attempt:     attempt + 2,
				MaxAttempts: maxAttempts,
				Reason:      reason,
				DelayMS:     delay.Milliseconds(),
			})
			sink(EvRetryScheduled{
				Scope:       RetryScopeAgent,
				Attempt:     attempt + 2,
				MaxAttempts: maxAttempts,
				Delay:       delay,
				Reason:      retryReason,
			})
			if sleepErr := sleepRetry(ctx, delay); sleepErr != nil {
				return sleepErr
			}
			// A retry is also a safe boundary for follow-ups queued during
			// the failed stream; do not leave them for turn completion.
			if a.deliverQueuedAtBoundary(sink) {
				a.appendMachineState(ctx, true)
			}
		}
		if err != nil {
			return err
		}

		if stop == provider.StopContinue {
			if err := ctx.Err(); err != nil {
				sink(EvDone{})
				return err
			}
			if a.QueuedMessageCount() == 0 {
				if decision := a.observeRepetition(assistantMessageFingerprint(assistantMsg), RepetitionKindAssistantMessage, ""); decision.stage != "" {
					if a.handleRepetitionDecision(decision, sink) {
						return a.repetitiveLoopError()
					}
				}
			}
			continue
		}
		if stop == provider.StopToolUse {
			// Execute each tool call, append a single tool-results message, continue.
			toolMsg, hadError, observations := a.executeToolsWithObservations(ctx, assistantMsg, sink)
			a.mu.Lock()
			a.messages = append(a.messages, toolMsg)
			a.rev++
			// OpenAI's chat-completions tool message shape is text-centric.
			// Vision models reliably consume images when they arrive as user
			// content, so when a tool result contains images we mirror them
			// into a synthetic user message immediately after the tool result.
			// This keeps the transcript self-contained for providers that can
			// see image blocks in tool messages while making OpenAI vision
			// models actually receive the image bytes.
			//
			// The OpenAI Responses route ("openai-codex") has the same
			// text-centric tool-output shape: a function_call_output only
			// carries a string, so images in a tool result never reach the
			// model. Both providers serialize images correctly when they
			// arrive as user content, so the mirror covers them both.
			var imageMirror provider.Message
			if a.Client != nil && (a.Client.Name() == "openai" || a.Client.Name() == "openai-codex") {
				if mirror := mirrorToolImagesAsUser(toolMsg); len(mirror.Content) > 0 {
					a.messages = append(a.messages, mirror)
					a.rev++
					imageMirror = mirror
				}
			}
			a.mu.Unlock()
			a.fireMessageAppended(toolMsg)
			if len(imageMirror.Content) > 0 {
				a.fireMessageAppended(imageMirror)
			}
			// If context was cancelled during tool execution, bail out.
			if err := ctx.Err(); err != nil {
				sink(EvDone{})
				return err
			}
			_ = hadError
			if w := a.Watcher(); w != nil {
				w.StepCompleted()
			}
			for _, observation := range observations {
				decision := a.observeRepetition(observation.fingerprint, observation.kind, observation.toolName)
				if decision.stage != "" && a.handleRepetitionDecision(decision, sink) {
					return a.repetitiveLoopError()
				}
			}
			continue
		}

		// If the assistant stopped without tool calls but a message was
		// queued while it was speaking, loop once more so that message
		// is appended and answered instead of waiting until a later
		// top-level prompt.
		if ctx.Err() == nil && a.QueuedMessageCount() > 0 {
			continue
		}
		if stop == provider.StopEnd && !a.sawDeniedToolCall() {
			if decision := a.observeRepetition(assistantMessageFingerprint(assistantMsg), RepetitionKindAssistantMessage, ""); decision.stage != "" {
				if a.handleRepetitionDecision(decision, sink) {
					return a.repetitiveLoopError()
				}
				continue
			}
		}

		// Bounded normal-turn recovery: a successful normal stop whose
		// current terminal assistant message carries no final answer gets
		// one continuation per top-level invocation. Never on errors
		// (err != nil returns above), cancellation, output/context
		// limits, or a permission/confirmation refusal.
		if stop == provider.StopEnd && !a.sawDeniedToolCall() {
			if reason, incomplete := classifyTerminalAssistant(assistantMsg); incomplete {
				if !recoveryUsed {
					if err := ctx.Err(); err != nil {
						sink(EvDone{})
						return err
					}
					recoveryUsed = true
					a.AppendUserContext(turnRecoveryPrompt, map[string]string{turnRecoveryMetaKey: "true"})
					sink(EvTurnRecovery{Reason: reason, Attempt: 1})
					continue
				}
				sink(EvDone{})
				return ErrIncompleteTurn
			}
		}

		// Terminal stop (end, length, error, aborted).
		sink(EvDone{})
		return nil
	}
	if a.MaxSteps > 0 {
		sink(EvDone{})
		return fmt.Errorf("%w: %d", ErrMaxSteps, a.MaxSteps)
	}
	return nil
}

func (a *Agent) canRetryError(err error, attempt int) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	// Checked before any text matching: these carry provider prose.
	if provider.IsStopError(err) {
		return false
	}
	var openErr *requestOpenError
	if errors.As(err, &openErr) {
		return false
	}
	// The same request cannot fit, and its token counts can look like a
	// retryable status.
	if provider.IsContextOverflowError(err) {
		return false
	}
	if errors.Is(err, ErrStreamIdleTimeout) {
		return attempt < a.MaxIdleRetries
	}
	if a.MaxRetries <= 0 || attempt >= a.MaxRetries {
		return false
	}
	msg := strings.ToLower(err.Error())
	if msg == "" || isNonRetryableProviderLimit(msg) {
		return false
	}
	if isStreamNetworkError(err, msg) {
		return true
	}
	needles := []string{
		"overloaded", "provider returned error", "rate limit", "ratelimit", "too many requests",
		"429", "http 429", "500", "http 500", "502", "http 502", "503", "http 503", "504", "http 504",
		"service unavailable", "server error", "internal error", "ended without", "stream ended before",
		"did not get a response", "timed out", "timeout", "terminated",
		// OpenAI's ChatGPT/Codex backend returns this generic message (with a
		// request ID) for transient server failures and explicitly says
		// "You can retry your request".
		"an error occurred while processing your request",
		// Explicit retry guidance emitted by provider backends (OpenAI
		// Responses, AWS Bedrock stream exceptions) with varying prefixes.
		"you can retry your request", "try your request again", "please retry your request",
		// Capacity messages from the ChatGPT/Codex backend, e.g.
		// "Our servers are currently overloaded. Please try again later."
		// The trailing advice also shows up on its own for transient
		// capacity failures; usage/quota limits are filtered out above by
		// isNonRetryableProviderLimit before this list is consulted.
		"servers are currently overloaded", "servers are busy", "try again later",
	}
	for _, needle := range needles {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

// isStreamNetworkError detects transport errors from an opened provider stream.
// Keep typed EOF checks because WebSocket readers return io.EOF on a peer close,
// while provider-specific transports may only preserve a textual error.
func isStreamNetworkError(err error, msg string) bool {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	for _, needle := range []string{
		"connection", "network", "unexpected eof", "broken pipe", "socket hang up",
		"transport failure", "upstream connect",
	} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

func isNonRetryableProviderLimit(msg string) bool {
	needles := []string{
		"usage limit", "monthly usage limit", "freeusagelimit", "gousagelimit",
		"available balance", "insufficient_quota", "out of budget", "quota exceeded", "billing",
	}
	for _, needle := range needles {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

func isRefusal(err error) bool {
	var refusal *provider.RefusalError
	return errors.As(err, &refusal)
}

func classifyRetryReason(err error) RetryReason {
	if err == nil {
		return RetryReasonUnknown
	}
	// Before the status codes: token counts can look like one.
	if provider.IsContextOverflowError(err) {
		return RetryReasonContextWindow
	}
	if provider.IsStopError(err) {
		return RetryReasonClient
	}
	msg := strings.ToLower(err.Error())
	if isNonRetryableProviderLimit(msg) {
		return RetryReasonQuota
	}
	if strings.Contains(msg, "overload") || strings.Contains(msg, "servers are busy") {
		return RetryReasonOverload
	}
	if strings.Contains(msg, "rate limit") || strings.Contains(msg, "ratelimit") || strings.Contains(msg, "too many requests") || strings.Contains(msg, "429") {
		return RetryReasonRateLimit
	}
	if errors.Is(err, context.DeadlineExceeded) || strings.Contains(msg, "timeout") || strings.Contains(msg, "timed out") {
		return RetryReasonTimeout
	}
	if isStreamNetworkError(err, msg) {
		return RetryReasonNetwork
	}
	for _, needle := range []string{"context window", "context length", "maximum context", "too many tokens"} {
		if strings.Contains(msg, needle) {
			return RetryReasonContextWindow
		}
	}
	for _, needle := range []string{"unauthorized", "authentication", "invalid api key", "invalid_api_key", "http 401", "http 403"} {
		if strings.Contains(msg, needle) {
			return RetryReasonAuth
		}
	}
	for _, needle := range []string{"server error", "internal error", "service unavailable", "http 500", "http 502", "http 503", "http 504", "provider returned error"} {
		if strings.Contains(msg, needle) {
			return RetryReasonServer
		}
	}
	for _, needle := range []string{"bad request", "unsupported", "invalid parameter", "http 400", "http 404", "http 422"} {
		if strings.Contains(msg, needle) {
			return RetryReasonClient
		}
	}
	return RetryReasonUnknown
}

func (a *Agent) fireRetryLifecycle(record RetryLifecycleRecord) {
	if a.OnRetryLifecycle != nil {
		a.OnRetryLifecycle(record)
	}
}

func (a *Agent) retryDelay(attempt int) time.Duration {
	base := a.RetryBaseDelay
	if base <= 0 {
		base = 2 * time.Second
	}
	return base * time.Duration(1<<attempt)
}

func sleepRetry(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// dropAssistantMessageAfter removes the assistant message a failed attempt
// appended beyond before; earlier committed replies are left untouched.
func (a *Agent) dropAssistantMessageAfter(before int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if n := len(a.messages); n > before && a.messages[n-1].Role == provider.RoleAssistant {
		a.messages = a.messages[:n-1]
		a.rev++
	}
}

// requestLifecycleSink adapts provider-owned pre-stream retries into core
// events without letting provider concerns leak into mode renderers.
type requestLifecycleSink struct {
	mu         sync.Mutex
	closed     bool
	sink       func(AgentEvent)
	observe    func(RetryLifecycleRecord)
	provider   string
	model      string
	lastReason RetryReason
}

// close waits for in-flight callbacks before the attempt emits terminal events.
// Callbacks are synchronous and must not re-enter this same lifecycle sink.
func (s *requestLifecycleSink) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
}

func (s *requestLifecycleSink) CacheDiagnostics(diagnostics provider.CacheDiagnostics) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.sink(EvCacheDiagnostics{
		Eligible:     diagnostics.Eligible,
		Mode:         diagnostics.Mode,
		Transport:    diagnostics.Transport,
		Continuation: diagnostics.Continuation,
	})
}

func (s *requestLifecycleSink) RequestAttempt(attempt, maxAttempts int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.sink(EvRequestStarted{
		Provider:    s.provider,
		Model:       s.model,
		Scope:       RetryScopeProvider,
		Attempt:     attempt,
		MaxAttempts: maxAttempts,
	})
}

func (s *requestLifecycleSink) RequestFailed(attempt, maxAttempts int, reason provider.RequestFailureReason, terminal bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.lastReason = retryReasonFromProvider(reason)
	if s.observe != nil {
		s.observe(RetryLifecycleRecord{
			Event:       RetryLifecycleRequestFailed,
			Scope:       RetryScopeProvider,
			Attempt:     attempt,
			MaxAttempts: maxAttempts,
			Reason:      s.lastReason,
			Terminal:    terminal,
		})
	}
}

func (s *requestLifecycleSink) RetryScheduled(attempt, maxAttempts int, delay time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.sink(EvRetryScheduled{
		Scope:       RetryScopeProvider,
		Attempt:     attempt,
		MaxAttempts: maxAttempts,
		Delay:       delay,
	})
	if s.observe != nil {
		reason := s.lastReason
		if reason == "" {
			reason = RetryReasonUnknown
		}
		s.observe(RetryLifecycleRecord{
			Event:       RetryLifecycleRetryScheduled,
			Scope:       RetryScopeProvider,
			Attempt:     attempt,
			MaxAttempts: maxAttempts,
			Reason:      reason,
			DelayMS:     delay.Milliseconds(),
		})
	}
	s.lastReason = ""
}

func retryReasonFromProvider(reason provider.RequestFailureReason) RetryReason {
	switch reason {
	case provider.RequestFailureOverload:
		return RetryReasonOverload
	case provider.RequestFailureRateLimit:
		return RetryReasonRateLimit
	case provider.RequestFailureQuota:
		return RetryReasonQuota
	case provider.RequestFailureServer:
		return RetryReasonServer
	case provider.RequestFailureNetwork:
		return RetryReasonNetwork
	case provider.RequestFailureTimeout:
		return RetryReasonTimeout
	case provider.RequestFailureClient:
		return RetryReasonClient
	default:
		return RetryReasonUnknown
	}
}

// oneTurn calls the LLM once, forwards events, returns the stop reason
// and the assembled assistant message (already appended to the transcript).
func newStreamIdleTimer(timeout time.Duration) (<-chan time.Time, func(), func()) {
	timer := time.NewTimer(timeout)
	stop := func() { timer.Stop() }
	reset := func() {
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(timeout)
	}
	return timer.C, stop, reset
}

// buildTurnRequest assembles the cache-relevant part of an agent request from
// the live transcript and configuration. oneTurn and PredictNextPrompt share it
// so side requests keep a byte-identical prompt prefix. Lifecycle and Context
// are left to the caller.
func (a *Agent) buildTurnRequest(fastMode bool) provider.Request {
	system, tools := a.PromptConfig()
	// Repair pairs before projecting the copied provider-input view. The
	// repair can add stub results for aborted calls; those results must also
	// remain in the request so every tool call still has a matching result.
	messages := repairToolUseResultPairs(a.Messages())
	return provider.Request{
		Model:  a.Model,
		System: system,
		// Repair any dangling tool_use blocks before sending. A turn
		// aborted mid-flight (cancel, connection drop, ECONNREFUSED to a
		// dev server, etc.) can leave an assistant tool_use with no
		// matching tool_result in the live transcript. The load-time
		// repair in OpenSession only runs on restart, so without this the
		// next in-process request is rejected by providers like Anthropic
		// with "tool_use ids were found without tool_result blocks". The
		// repair is pure and a no-op on already-valid transcripts.
		Messages:    projectProviderMessages(messages),
		Tools:       tools.Specs(),
		Reasoning:   a.Reasoning,
		FastMode:    fastMode,
		MaxTokens:   a.MaxTokens,
		Temperature: a.Temperature,
		// The server advisor stays on side requests too because it is part
		// of the cached prefix. If the model invokes it there, that call is
		// billed for nothing (accepted risk): a prediction ignores its output,
		// and a cached compaction rejects the whole reply.
		Advisor:  a.requestServerAdvisor(),
		CacheTTL: a.CacheTTL,
	}
}

func (a *Agent) oneTurn(ctx context.Context, sink func(AgentEvent), turnContext string, requestContext provider.RequestContext, attempt, maxAttempts int) (provider.StopReason, provider.Message, error) {
	// The goroutine opening the stream can outlive the turn: one client for the
	// whole request.
	a.mu.Lock()
	client := a.Client
	a.mu.Unlock()
	fastMode := a.FastModeEnabled()
	if err := provider.ValidateFastMode(client.Name(), fastMode); err != nil {
		return provider.StopError, provider.Message{}, err
	}
	req := a.buildTurnRequest(fastMode)
	// Only a completed request proves that its prefix is cached.
	a.mu.Lock()
	a.promptCache = nil
	a.mu.Unlock()
	sentAt := time.Now()
	requestLifecycle := &requestLifecycleSink{
		sink:     sink,
		observe:  a.fireRetryLifecycle,
		provider: client.Name(),
		model:    a.Model,
	}
	defer requestLifecycle.close()
	req.Lifecycle = requestLifecycle
	req.Context = requestContext
	sink(EvRequestStarted{
		Provider:    client.Name(),
		Model:       a.Model,
		Scope:       RetryScopeAgent,
		Attempt:     attempt + 1,
		MaxAttempts: maxAttempts,
	})
	streamCtx, cancelStream := context.WithCancel(ctx)
	defer cancelStream()
	var idle <-chan time.Time
	var resetIdle func()
	if a.StreamIdleTimeout > 0 {
		newTimer := a.streamIdleTimer
		if newTimer == nil {
			newTimer = newStreamIdleTimer
		}
		var stopIdle func()
		idle, stopIdle, resetIdle = newTimer(a.StreamIdleTimeout)
		defer stopIdle()
	}
	a.beginProviderRequest()
	var stream <-chan provider.Event
	var err error
	if a.StreamIdleTimeout <= 0 || ctx.Err() != nil {
		stream, err = client.Stream(streamCtx, req)
	} else {
		type openResult struct {
			stream <-chan provider.Event
			err    error
		}
		opened := make(chan openResult)
		// Stream can block waiting for response headers; keep cancellation and
		// the idle deadline observable while the provider opens the request.
		go func() {
			stream, err := client.Stream(streamCtx, req)
			select {
			case opened <- openResult{stream, err}:
			case <-streamCtx.Done():
				if stream != nil {
					drainProviderStream(stream)
				}
			}
		}()
		select {
		case result := <-opened:
			stream, err = result.stream, result.err
		case <-ctx.Done():
			return provider.StopError, provider.Message{}, ctx.Err()
		case <-idle:
			if err := ctx.Err(); err != nil {
				return provider.StopError, provider.Message{}, err
			}
			return provider.StopError, provider.Message{}, ErrStreamIdleTimeout
		}
	}
	if err != nil {
		return provider.StopError, provider.Message{}, &requestOpenError{err: err}
	}
	// A provider may already have queued events when cancellation wins. Keep a
	// consumer attached after this turn returns so bounded producer channels
	// cannot strand the provider goroutine and its response body.
	defer func() { go drainProviderStream(stream) }()
	if resetIdle != nil {
		resetIdle()
	}

	sink(EvAssistantStart{})

	var (
		stop     provider.StopReason
		finalErr error
		finalMsg provider.Message
		usage    provider.Usage
	)

	handleStreamEvent := func(ev provider.Event) (done bool) {
		if resetIdle != nil {
			resetIdle()
		}
		switch e := ev.(type) {
		case provider.EventStart:
			// nothing
		case provider.EventTextDelta:
			sink(EvTextDelta{Delta: e.Delta})
		case provider.EventToolStart:
			sink(EvToolUseStart{ID: e.ID, Name: e.Name})
		case provider.EventToolArgs:
			sink(EvToolUseArgs{ID: e.ID, Delta: e.Delta})
		case provider.EventToolEnd:
			sink(EvToolUseEnd{ID: e.ID})
		case provider.EventKeepalive:
			// Activity only: the idle timer was reset above.
		case provider.EventServerTool:
			sink(EvServerTool{ID: e.ID, Name: e.Name, Phase: e.Phase, Text: e.Text, ErrorCode: e.ErrorCode, Redacted: e.Redacted})
		case provider.EventUsage:
			usage = e.Usage
			cum := a.addUsage(e.Usage)
			sink(EvUsage{Usage: e.Usage, Cumulative: cum, Limits: e.Limits})
			if a.OnUsage != nil {
				a.OnUsage(cum)
			}
		case provider.EventDone:
			stop = e.Stop
			finalErr = e.Err
			finalMsg = provider.WithMessageOrigin(e.Message, client.Name(), req.Model)
			return true
		}
		return false
	}
	for {
		// Consume no more than one buffered event before honoring cancellation.
		select {
		case ev, ok := <-stream:
			if !ok || handleStreamEvent(ev) {
				goto streamDone
			}
		default:
		}
		if err := streamCtx.Err(); err != nil {
			return provider.StopError, finalMsg, err
		}
		select {
		case <-streamCtx.Done():
			return provider.StopError, finalMsg, streamCtx.Err()
		case <-idle:
			return provider.StopError, finalMsg, ErrStreamIdleTimeout
		case ev, ok := <-stream:
			if !ok || handleStreamEvent(ev) {
				goto streamDone
			}
		}
	}
streamDone:

	// Append assistant message to transcript. Aborted turns (Esc / Ctrl+C)
	// produce partial content. When the partial message is text only we
	// keep whatever was streamed up to the cancel so the user does not
	// lose visible work (a cut-off summary is still useful). If the
	// partial message already contained tool-call blocks we drop the
	// whole thing, because an unmatched tool_use would fail the next
	// turn with a tool_result mismatch error.
	if stop == provider.StopAborted {
		finalMsg.Content = dropDanglingServerToolUses(finalMsg.Content)
	}
	// A refused reply never joins the transcript or runs its tools.
	keep := len(finalMsg.Content) > 0 && !isRefusal(finalErr)
	if stop == provider.StopAborted && keep {
		hasToolCall := false
		for _, c := range finalMsg.Content {
			if _, ok := c.(provider.ToolCallBlock); ok {
				hasToolCall = true
				break
			}
		}
		if hasToolCall {
			keep = false
		}
	}
	if keep {
		emit := finalMsg
		suppress := false

		// BeforeAssistantMessage hook: extensions can suppress or
		// rewrite the visible text. The transcript keeps the
		// model's original output so the model still sees what it
		// said on subsequent turns.
		if a.BeforeAssistantMessage != nil {
			orig := extractText(finalMsg)
			if orig != "" {
				allowed, _, replacement := a.BeforeAssistantMessage(orig)
				if !allowed {
					suppress = true
				} else if replacement != "" && replacement != orig {
					emit = replaceText(finalMsg, replacement)
				}
			}
		}

		a.mu.Lock()
		a.messages = append(a.messages, finalMsg)
		// Set with the reply, before callbacks that may replace the transcript.
		if finalErr == nil {
			a.promptCache = newPromptCacheState(client.Name(), req, sentAt, usage, stop)
		}
		a.rev++
		a.mu.Unlock()
		a.fireMessageAppended(finalMsg)
		if !suppress {
			sink(EvAssistantMessage{Message: emit})
		}
		// Now surface tool calls as EvToolCall events so UIs can render them
		// in order before the tool results arrive.
		for _, c := range finalMsg.Content {
			if tc, ok := c.(provider.ToolCallBlock); ok {
				sink(EvToolCall{ID: tc.ID, Name: tc.Name, Args: tc.Arguments})
			}
		}
	}

	return stop, finalMsg, finalErr
}

func drainProviderStream(stream <-chan provider.Event) {
	for range stream {
	}
}

// ToolResultCommitError supplies a user-safe explanation when a host rejects
// a tool result during durable-state commit. Internal storage errors remain in
// Err; callers without this type retain the generic failure message.
type ToolResultCommitError struct {
	Message string
	Err     error
}

func (e *ToolResultCommitError) Error() string {
	if e == nil || e.Err == nil {
		return "tool result commit failed"
	}
	return e.Err.Error()
}

func (e *ToolResultCommitError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

func toolResultCommitMessage(err error) string {
	var safe *ToolResultCommitError
	if errors.As(err, &safe) && strings.TrimSpace(safe.Message) != "" {
		return safe.Message
	}
	return "tool result state could not be persisted"
}

// MaxParallelToolCalls bounds the calls of one batch that run at once.
const MaxParallelToolCalls = 8

// parallelBatchEnd returns the end of the batch starting at calls[start]:
// consecutive parallel-safe calls form one batch, any other call runs alone.
func parallelBatchEnd(calls []provider.ToolCallBlock, start int, tools Registry) int {
	end := start
	for end < len(calls) {
		tool, err := tools.Get(calls[end].Name)
		if err != nil || !IsParallelSafe(tool) {
			break
		}
		end++
	}
	return max(end, start+1)
}

// startBatch runs n calls concurrently and returns one result channel per
// call. Guards and confirmations still run one call at a time: a call starts
// only once the previous one called guarded or returned. Once ctx ends, the
// remaining calls get aborted instead of starting.
func startBatch[T any](ctx context.Context, n int, run func(i int, guarded func()) T, aborted func(i int, err error) T) []<-chan T {
	results := make([]<-chan T, n)
	slots := make(chan struct{}, MaxParallelToolCalls)
	for i := range n {
		done := make(chan T, 1)
		results[i] = done
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
		}
		if err := ctx.Err(); err != nil {
			done <- aborted(i, err)
			continue
		}
		guarded := make(chan struct{})
		release := sync.OnceFunc(func() { close(guarded) })
		go func() {
			defer func() { <-slots }()
			// A refused call never starts: release on return too.
			defer release()
			done <- run(i, release)
		}()
		<-guarded
	}
	return results
}

// executeTools runs or skips each tool call in the assistant message and returns
// a single tool-role message carrying all results.
func (a *Agent) executeTools(ctx context.Context, msg provider.Message, sink func(AgentEvent)) (provider.Message, bool) {
	result, hadError, _ := a.executeToolsWithObservations(ctx, msg, sink)
	return result, hadError
}

func (a *Agent) executeToolsWithObservations(ctx context.Context, msg provider.Message, sink func(AgentEvent)) (provider.Message, bool, []repetitionObservation) {
	dispatcher := newToolEventDispatcher(sink)
	sink = dispatcher.emit
	var executed provider.Message
	skipping := false
	var results []provider.Content
	var addedTools []string
	var loadedSkills map[string]RetainedSkill
	hadError := false
	tools := a.ToolsSnapshot()

	var calls []provider.ToolCallBlock
	for _, c := range msg.Content {
		if tc, ok := c.(provider.ToolCallBlock); ok {
			calls = append(calls, tc)
		}
	}
	var running []<-chan ToolResult
	batchStart, batchEnd := 0, 0
	for index, tc := range calls {
		if index == batchEnd {
			batchStart, batchEnd = index, parallelBatchEnd(calls, index, tools)
			// A batch is run or skipped as a whole.
			if len(results) > 0 && !skipping {
				a.mu.Lock()
				for _, queued := range a.queued {
					if !queued.message.HostEvent {
						skipping = true
						break
					}
				}
				a.mu.Unlock()
			}
			if batch := calls[batchStart:batchEnd]; !skipping && len(batch) > 1 {
				running = startBatch(ctx, len(batch), func(i int, guarded func()) ToolResult {
					return a.callTool(ctx, batch[i], tools, dispatcher, guarded)
				}, func(_ int, err error) ToolResult { return abortedResult(err) })
			}
		}
		var res ToolResult
		if skipping {
			res = ToolResult{
				Content: []provider.Content{provider.TextBlock{Text: "Skipped: the user sent a new message before this tool ran. Read it, then re-run this tool if still needed."}},
				IsError: true,
			}
		} else {
			executed.Content = append(executed.Content, tc)
			switch {
			case batchEnd-batchStart > 1:
				res = <-running[index-batchStart]
				// Usage is counted here, so totals grow in call order.
				a.foldToolUsage(&res, sink)
				dispatcher.flush()
			case ctx.Err() != nil:
				res = abortedResult(ctx.Err())
			default:
				res = a.runOneToolWithDispatcher(ctx, tc, tools, dispatcher)
			}
		}
		// A plan tool result carries the parsed operation, not the resulting
		// checklist: core validates it against the current plan and materializes
		// what would be stored. Nothing mutates state here; that happens only
		// after CommitToolResult persisted the materialized list below.
		if op, ok := res.Details.(PlanOperation); ok && !res.IsError {
			update, err := a.previewPlanOperation(op)
			switch {
			case err != nil:
				// Validation failed: keep the current plan and surface the reason.
				res = ToolResult{
					Content: []provider.Content{provider.TextBlock{Text: err.Error()}},
					IsError: true,
					Timing:  res.Timing,
				}
			case op.Action == "show":
				// show is a read: return the listing without persisting a meta row
				// or committing anything.
				res.Content = []provider.Content{provider.TextBlock{Text: planResultText(op.Action, update)}}
				res.Details = nil
				res.PlanOperation = nil
			default:
				res.Details = update
				res.PlanOperation = &op
				res.Content = []provider.Content{provider.TextBlock{Text: planResultText(op.Action, update)}}
			}
		}
		if op, ok := res.Details.(RulesOperation); ok && !res.IsError {
			update, err := a.previewRulesOperation(op)
			switch {
			case err != nil:
				res = ToolResult{
					Content: []provider.Content{provider.TextBlock{Text: err.Error()}},
					IsError: true,
					Timing:  res.Timing,
				}
			case !update.Changed:
				// list and duplicate adds are reads: nothing to persist.
				res.Content = []provider.Content{provider.TextBlock{Text: rulesResultText(op, update)}}
				res.Details = nil
				res.RulesOperation = nil
			default:
				res.Details = update
				res.RulesOperation = &op
				res.Content = []provider.Content{provider.TextBlock{Text: rulesResultText(op, update)}}
			}
		}
		if a.CommitToolResult != nil {
			if err := a.CommitToolResult(tc.ID, res); err != nil {
				res = ToolResult{
					Content: []provider.Content{provider.TextBlock{Text: toolResultCommitMessage(err)}},
					IsError: true,
					Timing:  res.Timing,
				}
			}
		}
		if res.IsError {
			hadError = true
		}
		results = append(results, provider.ToolResultBlock{
			CallID:   tc.ID,
			Content:  res.Content,
			IsError:  res.IsError,
			Timing:   res.Timing,
			Context:  res.Context,
			Activity: res.Activity,
		})
		for _, name := range res.ActivateTools {
			if _, err := tools.Get(name); err == nil && !containsString(addedTools, name) {
				addedTools = append(addedTools, name)
			}
		}
		if a.OnToolResult != nil {
			a.OnToolResult(tc.ID, res)
		}
		// Commit the validated plan only after the result was persisted: a failed
		// write replaced the result above and cleared PlanOperation, so state and
		// the event stream stay untouched.
		if update, ok := res.Details.(PlanUpdate); ok && !res.IsError && res.PlanOperation != nil {
			a.commitPlanUpdate(update)
			sink(EvPlanUpdate{CallID: tc.ID, Update: update})
		}
		if update, ok := res.Details.(RulesUpdate); ok && !res.IsError && res.RulesOperation != nil {
			a.commitRulesUpdate(update)
		}
		if res.RetainSkill != nil && !res.IsError {
			// Live retention and the persisted record share one timestamp, so
			// fork replay keeps the same recency order.
			loaded := *res.RetainSkill
			if loaded.Used.IsZero() {
				loaded.Used = time.Now().UTC()
			}
			a.RetainSkill(loaded)
			if loadedSkills == nil {
				loadedSkills = make(map[string]RetainedSkill)
			}
			loadedSkills[tc.ID] = loaded
		}
		sink(EvToolResult{ID: tc.ID, Result: res})
	}

	toolMessage := provider.Message{
		Role:           provider.RoleTool,
		Content:        results,
		Time:           time.Now(),
		AddedToolNames: addedTools,
		Meta:           loadedSkillsMeta(loadedSkills),
	}
	dispatcher.flush()
	return toolMessage, hadError, repetitionCallObservations(executed, toolMessage)
}

func (a *Agent) runOneTool(ctx context.Context, tc provider.ToolCallBlock, tools Registry, sink func(AgentEvent)) ToolResult {
	return a.runOneToolWithDispatcher(ctx, tc, tools, newToolEventDispatcher(sink))
}

func (a *Agent) runOneToolWithDispatcher(ctx context.Context, tc provider.ToolCallBlock, tools Registry, dispatcher *toolEventDispatcher) ToolResult {
	res := a.callTool(ctx, tc, tools, dispatcher, nil)
	a.foldToolUsage(&res, dispatcher.emit)
	dispatcher.flush()
	return res
}

// callTool runs one call up to its result. onStart is set for a call of a
// parallel batch and runs once the guards passed, right before execution.
func (a *Agent) callTool(ctx context.Context, tc provider.ToolCallBlock, tools Registry, dispatcher *toolEventDispatcher, onStart func()) ToolResult {
	sink := dispatcher.emit
	executed := tc.Arguments
	var inv *nestedInvoker
	if tc.ID != "" {
		inv = &nestedInvoker{agent: a, tools: tools, parent: tc, sink: sink}
		ctx = withNestedInvoker(ctx, inv)
		ctx = withToolCallID(ctx, tc.ID)
	}
	res, _ := a.invokeTool(ctx, tc, tools, invokeHooks{
		started: func(args json.RawMessage) {
			executed = args
			sink(EvToolExecutionStarted{ID: tc.ID, Name: tc.Name})
			if onStart != nil {
				onStart()
			}
		},
		progress: func(text string) { sink(EvToolProgress{ID: tc.ID, Text: text}) },
	})
	if res.Activity != nil && !bytes.Equal(executed, tc.Arguments) {
		// A guard rewrote the call: show what ran, not what was asked.
		res.Activity.Args = executed
	}
	if res.Activity.Empty() {
		res.Activity = nil
	}
	if inv != nil {
		inv.close()
	}
	return res
}

// extractText concatenates all TextBlock content in a message. Used
// by BeforeAssistantMessage so guards see a single string instead of
// having to walk provider.Content themselves.
func mirrorToolImagesAsUser(msg provider.Message) provider.Message {
	var content []provider.Content
	for _, c := range msg.Content {
		tr, ok := c.(provider.ToolResultBlock)
		if !ok {
			continue
		}
		for _, inner := range tr.Content {
			switch v := inner.(type) {
			case provider.TextBlock:
				// Keep short textual context so the model understands why
				// the images appeared, but don't duplicate giant read
				// outputs verbatim.
				if len(v.Text) > 0 && len(v.Text) <= 500 {
					content = append(content, v)
				}
			case provider.ImageBlock:
				content = append(content, v)
			}
		}
	}
	if len(content) == 0 {
		return provider.Message{}
	}
	prefix := provider.TextBlock{Text: "Tool output included the following image content:"}
	content = append([]provider.Content{prefix}, content...)
	return provider.Message{Role: provider.RoleUser, Content: content, Time: time.Now()}
}

const (
	maxTurnContextBytes        = 16 * 1024
	turnContextTruncatedMarker = "\n[extension context truncated]"
)

func boundedTurnContext(text string) string {
	text = strings.TrimSpace(text)
	if len(text) <= maxTurnContextBytes {
		return text
	}
	limit := maxTurnContextBytes - len(turnContextTruncatedMarker)
	cut := limit
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return strings.TrimSpace(text[:cut]) + turnContextTruncatedMarker
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func extractText(msg provider.Message) string {
	var out string
	for _, c := range msg.Content {
		if tb, ok := c.(provider.TextBlock); ok {
			if out != "" {
				out += "\n"
			}
			out += tb.Text
		}
	}
	return out
}

// replaceText returns a copy of msg with every TextBlock replaced by
// a single TextBlock containing replacement. Non-text content (tool
// calls, etc.) is preserved in order.
func replaceText(msg provider.Message, replacement string) provider.Message {
	out := provider.Message{Role: msg.Role}
	out.Content = make([]provider.Content, 0, len(msg.Content))
	replaced := false
	for _, c := range msg.Content {
		if _, ok := c.(provider.TextBlock); ok {
			if !replaced {
				out.Content = append(out.Content, provider.TextBlock{Text: replacement})
				replaced = true
			}
			continue
		}
		out.Content = append(out.Content, c)
	}
	if !replaced {
		out.Content = append(out.Content, provider.TextBlock{Text: replacement})
	}
	return out
}

// dropDanglingServerToolUses removes server tool calls that have no result in
// the same content. An aborted partial must not persist one: the provider
// rejects a pending server call that is not resumed immediately.
func dropDanglingServerToolUses(content []provider.Content) []provider.Content {
	answered := map[string]bool{}
	dangling := false
	for _, c := range content {
		if b, ok := c.(provider.ServerToolBlock); ok && b.Kind != provider.ServerToolKindUse {
			answered[b.ID] = true
		}
	}
	for _, c := range content {
		if b, ok := c.(provider.ServerToolBlock); ok && b.Kind == provider.ServerToolKindUse && !answered[b.ID] {
			dangling = true
			break
		}
	}
	if !dangling {
		return content
	}
	out := make([]provider.Content, 0, len(content))
	for _, c := range content {
		if b, ok := c.(provider.ServerToolBlock); ok && b.Kind == provider.ServerToolKindUse && !answered[b.ID] {
			continue
		}
		out = append(out, c)
	}
	return out
}
