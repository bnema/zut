package session

import (
	"encoding/json"
	"github.com/bnema/zut/packages/agent/extproto"
	"github.com/bnema/zut/packages/agent/skills"
	"github.com/bnema/zut/packages/agent/tools"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"os"
	"slices"
	"time"
	"unicode/utf8"
)

// ID identifies a session contract value.
type ID string

// AttachState identifies a session contract value.
type AttachState string

// RunState identifies a session contract value.
type RunState string

// InputOrigin identifies a session contract value.
type InputOrigin string

// SubmitMode identifies a session contract value.
type SubmitMode string

// ShellResult is the bounded terminal log of a shell escape.
type ShellResult struct {
	Output    string `json:"output"`
	IsError   bool   `json:"is_error"`
	Cancelled bool   `json:"cancelled"`
}

// Info is a terminal-free session contract payload.
type Info struct {
	ID            string           `json:"id"`
	Title         string           `json:"title"`
	CWD           string           `json:"cwd"`
	RepoRoot      string           `json:"repo_root"`
	Provider      string           `json:"provider"`
	Model         string           `json:"model"`
	Reasoning     string           `json:"reasoning"`
	FastMode      bool             `json:"fast_mode"`
	Attach        AttachState      `json:"attach"`
	Run           RunState         `json:"run"`
	CurrentOrigin InputOrigin      `json:"current_origin"`
	Activity      Activity         `json:"activity"`
	Goal          *GoalSummary     `json:"goal"`
	PlanStep      *PlanStepSummary `json:"plan_step"`
	// CurrentWork is one line saying what the session does now; empty when unknown.
	CurrentWork     string            `json:"current_work,omitempty"`
	Residents       []ResidentSummary `json:"residents"`
	Schedules       int               `json:"schedules"`
	Deferred        int               `json:"deferred"`
	Usage           provider.Usage    `json:"usage"`
	ContextUsed     int               `json:"context_used"`
	ContextMax      int               `json:"context_max"`
	CreatedAt       time.Time         `json:"created_at"`
	UpdatedAt       time.Time         `json:"updated_at"`
	LastUserInputAt time.Time         `json:"last_user_input_at"`
	// LastTurnEndedAt is zero until a turn ends in this live session.
	LastTurnEndedAt time.Time `json:"last_turn_ended_at,omitzero"`
	SessionPath     string    `json:"session_path"`
	// Jailed is the live sandbox lock state; nil means unknown.
	Jailed           *bool `json:"jailed,omitempty"`
	NoYolo           bool  `json:"no_yolo,omitempty"`
	SessionsDisabled bool  `json:"sessions_disabled,omitempty"`
	// SideChat marks a side conversation (/btw): a headless fork that other
	// sessions are not told about. Absent from older daemons.
	SideChat   bool   `json:"side_chat,omitempty"`
	AuthMethod string `json:"auth_method,omitempty"` // Credential classification only.
	// Profiles lists the model profile slots (empty entry = unassigned).
	Profiles []QuickModelShortcut `json:"profiles,omitempty"`
	// ActiveProfile is this session's one-based active slot (0 none).
	ActiveProfile int `json:"active_profile,omitempty"`
	// Advisor is the persisted advisor configuration. Absent from older
	// daemons and when the session has no advisor settings backend.
	Advisor *AdvisorStatus `json:"advisor,omitempty"`
	// Limits is the account-wide subscription allowance last reported by the
	// session's provider. Absent when the provider reports none.
	Limits *provider.SubscriptionLimits `json:"limits,omitempty"`
	// SkillPins lists pinned skills armed for the next genuine user prompt.
	// Nil when nothing is pending, or from older daemons.
	SkillPins *SkillPinsInfo `json:"skill_pins,omitempty"`
	// ExtensionCommands is the slash-command catalog registered by the
	// session's extensions. Nil from older daemons and when no extension
	// command is registered.
	ExtensionCommands []ExtensionCommand `json:"extension_commands,omitempty"`
}

// ExtensionCommand is one extension-registered slash command (bare name,
// without the leading slash).
type ExtensionCommand struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// SkillPinsInfo is the pinned-skill preload awaiting the first genuine user
// prompt of the conversation.
type SkillPinsInfo struct {
	Pending []PinnedSkill `json:"pending,omitempty"`
	// Warnings report pins that could not be resolved or loaded.
	Warnings []string `json:"warnings,omitempty"`
}

// PinnedSkill is one pending pinned skill and the scopes that pin it.
type PinnedSkill struct {
	Name    string `json:"name"`
	Project bool   `json:"project,omitempty"`
	Global  bool   `json:"global,omitempty"`
}

// SkillList is the skill_list reply: the user-visible skills of the session
// (built-ins excluded) and the pin preferences for its cwd.
type SkillList struct {
	CWD    string       `json:"cwd,omitempty"`
	Skills []SkillEntry `json:"skills"`
	Pins   skills.Pins  `json:"pins"`
	// Warnings report pin preferences that could not be loaded; Pins is
	// empty then and the skills are still listed.
	Warnings []string `json:"warnings,omitempty"`
}

// SkillEntry is one listed skill. Body is the markdown instructions, sent so
// the client can view a skill and expand /skill:<name> into its invocation
// prompt; it is bounded by the SKILL.md files the user installed.
type SkillEntry struct {
	Name                   string   `json:"name"`
	Aliases                []string `json:"aliases,omitempty"`
	Description            string   `json:"description,omitempty"`
	Body                   string   `json:"body,omitempty"`
	Path                   string   `json:"path,omitempty"`
	Source                 string   `json:"source,omitempty"`
	DisableModelInvocation bool     `json:"disable_model_invocation,omitempty"`
}

// Advisor effective modes reported in AdvisorStatus.Effective.
const (
	AdvisorEffectiveNative = "native"
	AdvisorEffectiveClient = "client"
)

// AdvisorStatus is the effective advisor configuration.
type AdvisorStatus struct {
	Enabled bool `json:"enabled"`
	// Model is the canonical "provider/model[:reasoning]" spec, or empty.
	Model string `json:"model,omitempty"`
	// Mode is "auto" or "client".
	Mode string `json:"mode"`
	// MaxTokens caps each advisor call; 0 uses the model default.
	MaxTokens int `json:"max_tokens,omitempty"`
	// Effective is the live advisor path: "native" (provider server tool;
	// the spec's reasoning suffix is not used), "client" (the advisor tool),
	// or empty when the session has no advisor.
	Effective string `json:"effective,omitempty"`
}

// AdvisorChange updates the advisor configuration. A nil field is unchanged.
// Setting Model also enables the advisor.
type AdvisorChange struct {
	Model   *string `json:"model,omitempty"`
	Enabled *bool   `json:"enabled,omitempty"`
}

// ActivityKindWaitingResidents denotes an idle main turn awaiting running residents.
const ActivityKindWaitingResidents = "waiting_residents"

// inProgressWindow keeps a session in progress between two turns.
const inProgressWindow = 10 * time.Minute

// InProgress reports whether the session works now or ended a turn recently.
// Any other session is inactive: only the user may have it woken up.
func (i Info) InProgress(now time.Time) bool {
	switch i.Run {
	case RunStateRunning, RunStateCompacting:
		return true
	case RunStateClosing, RunStateClosed:
		return false
	}
	return !i.LastTurnEndedAt.IsZero() && now.Sub(i.LastTurnEndedAt) < inProgressWindow
}

// Activity is a terminal-free session contract payload.
type Activity struct {
	Kind  string    `json:"kind"`
	Tool  string    `json:"tool"`
	Since time.Time `json:"since"`
}

// GoalSummary is a terminal-free session contract payload.
type GoalSummary struct {
	Objective string `json:"objective"`
	Status    string `json:"status"`
}

// PlanStepSummary is a terminal-free session contract payload.
type PlanStepSummary struct {
	Index int    `json:"index"`
	Total int    `json:"total"`
	Text  string `json:"text"`
}

// ResidentSummary is a terminal-free session contract payload.
type ResidentSummary struct {
	ID string `json:"id"`
	// Title is the short label given at spawn; empty when none was given.
	Title     string    `json:"title,omitempty"`
	Profile   string    `json:"profile"`
	State     string    `json:"state"`
	Workspace string    `json:"workspace"`
	Task      string    `json:"task"`
	UpdatedAt time.Time `json:"updated_at"`
	// HistoryRev changes only when the child's finalized history grows, so
	// clients can skip history reloads on live-only updates. Absent (zero)
	// from older daemons.
	HistoryRev        uint64         `json:"history_rev,omitempty"`
	TurnStartedAt     time.Time      `json:"turn_started_at,omitzero"`
	ActivityUpdatedAt time.Time      `json:"activity_updated_at,omitzero"`
	WaitingForModel   bool           `json:"waiting_for_model,omitempty"`
	Usage             provider.Usage `json:"usage,omitzero"`
	ContextUsed       int            `json:"context_used,omitempty"`
	ContextMax        int            `json:"context_max,omitempty"`
	Subscription      bool           `json:"subscription,omitempty"`
}

// Snapshot is a terminal-free session contract payload.
type Snapshot struct {
	Info        Info                       `json:"info"`
	Seq         uint64                     `json:"seq"`
	Messages    []provider.Message         `json:"messages"`
	Live        LiveTurn                   `json:"live"`
	Queue       []QueuedInput              `json:"queue"`
	Plan        map[string]core.PlanUpdate `json:"plan"`
	GoalHistory []core.SessionGoal         `json:"goal_history"`
	Pending     []PendingRequest           `json:"pending"`
	Deferred    []DeferredAction           `json:"deferred"`
	ExtChrome   ExtChrome                  `json:"ext_chrome"`
	Notes       []Note                     `json:"notes"`
}

// LiveTurn is a terminal-free session contract payload.
type LiveTurn struct {
	TurnID        string      `json:"turn_id"`
	AssistantText string      `json:"assistant_text"`
	Tools         []LiveTool  `json:"tools"`
	Origin        InputOrigin `json:"origin"`
}

// LiveTool is a terminal-free session contract payload.
type LiveTool struct {
	ID   string          `json:"id"`
	Name string          `json:"name"`
	Args json.RawMessage `json:"args"`
	// ArgsPartial carries streamed arguments that are not yet valid JSON
	// (Args is nil then); a RawMessage cannot encode partial JSON.
	ArgsPartial  string       `json:"args_partial,omitempty"`
	State        string       `json:"state"`
	Calls        []NestedCall `json:"calls,omitempty"`
	CallsTotal   int          `json:"calls_total,omitempty"`
	CallsRunning int          `json:"calls_running,omitempty"`
	CallsErrors  int          `json:"calls_errors,omitempty"`
	CallsDenied  int          `json:"calls_denied,omitempty"`
	CallsEarlier int          `json:"calls_earlier,omitempty"`
	CallsActive  []string     `json:"calls_active,omitempty"`
	activeCalls  map[string]struct{}
	Nested       []string `json:"nested,omitempty"`
	Progress     string   `json:"progress"`
	// StartedAt is when execution began; zero while the call is pending.
	StartedAt time.Time        `json:"started_at,omitzero"`
	Result    *core.ToolResult `json:"result"`
}

// Input is a terminal-free session contract payload.
type Input struct {
	// Hidden contains extra hidden messages appended before the prompt by the
	// turn cluster, carrying Meta. Only text blocks are supported; other blocks
	// are skipped with an error note.
	Hidden []provider.Message `json:"hidden,omitempty"`
	// HostEvent is queued as core.QueuedMessage.HostEvent by the turn cluster.
	HostEvent bool                  `json:"host_event,omitempty"`
	Text      string                `json:"text"`
	Images    []provider.ImageBlock `json:"images"`
	Mode      SubmitMode            `json:"mode"`
	Origin    InputOrigin           `json:"origin"`
	From      *Sender               `json:"from"`
	// NoSkillPins is set by clients for generated prompts (/study, extension
	// prompt actions) that must not consume pinned skills. The opt-out
	// polarity keeps the default behavior for older clients.
	NoSkillPins bool `json:"no_skill_pins,omitempty"`
	// Retained on internal retries of an already-expanded prompt.
	skillPinsRaw *string
	// asEvidence, on a sub-agent report, is its wording for a turn that
	// something else started. Text is the wording for its own turn.
	asEvidence string
	// accepted is when a host update arrived; zero for other input.
	accepted time.Time
	// workSeq numbers a user message that current work describes; zero for
	// other input.
	workSeq uint64
	// workMerged numbers the older messages batched into this one.
	workMerged []uint64
	// delivered marks the retry of a turn, on a rescue model or after an
	// overflow compaction: its input is already in the transcript or held, so
	// the turn only continues. Whatever empties the transcript must clear it
	// and overflowCause.
	delivered bool
	// overflowCause is set on the retry of a turn that exceeded the context
	// window. overflows and stepsUsed count what the turn spent so far.
	overflowCause        error
	overflows, stepsUsed int
	// steerQueued makes the turn started for this input absorb queued input
	// that would steer it (see Controller.startTurnSteeringQueued).
	steerQueued bool
	// invokedSkills, once set, holds the /skill: invocations of the original
	// inputs, so merging or deferring the input does not re-derive them.
	invokedSkills []core.RetainedSkill
}

// AutoCompactContinueMetaKey marks synthetic context that resumes work, after
// compaction or on a rescue model. Clients keep it out of the transcript view.
const AutoCompactContinueMetaKey = "auto_compact_continue"

const rescueContinuePrompt = "The previous reply was cut off by a provider error. Continue."

// Sender is a terminal-free session contract payload.
type Sender struct {
	SessionID ID     `json:"session_id"`
	Title     string `json:"title"`
	CWD       string `json:"cwd"`
}

// QueuedInput is a terminal-free session contract payload.
type QueuedInput struct {
	ID    string `json:"id"`
	Input Input  `json:"input"`
}

// PendingRequest is a terminal-free session contract payload.
type PendingRequest struct {
	ID        string                     `json:"id"`
	Kind      string                     `json:"kind"`
	Rescue    *RescueOptions             `json:"rescue"`
	Confirm   *core.ToolCallConfirmation `json:"confirm"`
	Questions []tools.Question           `json:"questions"`
	CreatedAt time.Time                  `json:"created_at"`
}

// RescueOptions is a terminal-free session contract payload.
type RescueOptions struct {
	Error      string   `json:"error"`
	Candidates []string `json:"candidates"`
}

// DeferredAction is a terminal-free session contract payload.
type DeferredAction struct {
	ID        string           `json:"id"`
	Kind      string           `json:"kind"`
	Tool      string           `json:"tool"`
	Summary   string           `json:"summary"`
	Questions []tools.Question `json:"questions"`
	TurnID    string           `json:"turn_id"`
	At        time.Time        `json:"at"`
}

// ExtChrome is a terminal-free session contract payload.
type ExtChrome struct {
	Statuses map[string]map[string]ExtStatus `json:"statuses"`
	Widgets  map[string]map[string]ExtWidget `json:"widgets"`
	Panels   []ExtPanel                      `json:"panels"`
	Alert    *extproto.AlertRequest          `json:"alert"`
}

// ExtStatus is a terminal-free session contract payload.
type ExtStatus struct {
	Level string `json:"level"`
	Text  string `json:"text"`
}

// ExtWidget is a terminal-free session contract payload.
type ExtWidget struct {
	Position string   `json:"position"`
	Title    string   `json:"title"`
	Lines    []string `json:"lines"`
}

// ExtPanel associates an extension with its existing extproto.PanelSpec.
type ExtPanel struct {
	Ext  string             `json:"ext"`
	Spec extproto.PanelSpec `json:"spec"`
}

// Note mirrors the level and text of interactive status and extension notes.
type Note struct {
	Level string `json:"level"`
	Text  string `json:"text"`
}

// SettingsPatch changes runtime domain settings. Orchestration is launch-only
// (CreateSpec.Args), not a runtime setting.
type SettingsPatch struct {
	AutoSubagentsEnabled *bool   `json:"auto_subagents_enabled"`
	WebSearchEnabled     *bool   `json:"web_search_enabled"`
	LSPEnabled           *bool   `json:"lsp_enabled"`
	SubagentLSPEnabled   *bool   `json:"subagent_lsp_enabled"`
	AutoCompactThreshold *int    `json:"auto_compact_threshold"`
	JailByDefault        *bool   `json:"jail_by_default"`
	FastMode             *bool   `json:"fast_mode"`
	GoalMaxTokenBudget   *uint64 `json:"goal_max_token_budget"`
}

// GoalCommand is a terminal-free session contract payload.
type GoalCommand struct {
	Op        string `json:"op"`
	Objective string `json:"objective"`
}

// ResidentCommand is a terminal-free session contract payload.
type ResidentCommand struct {
	Op      string `json:"op"`
	ChildID string `json:"child_id"`
	Prompt  string `json:"prompt"`
}

// Tree is a terminal-free session contract payload.
type Tree struct {
	Workspaces []WorkspaceNode `json:"workspaces"`
}

// WorkspaceNode is a terminal-free session contract payload.
//
// A workspace is one project: all worktrees of a repository, or a directory
// outside any repository. A session is listed under the project of its working
// directory and under each project it or its sub-agents wrote to. A directory
// outside any repository is listed only for a session without such writes.
type WorkspaceNode struct {
	RepoRoot string `json:"repo_root"`
	// Name is the short project name.
	Name     string        `json:"name,omitempty"`
	Sessions []SessionNode `json:"sessions"`
}

// SessionNode is a terminal-free session contract payload.
type SessionNode struct {
	Info      Info              `json:"info"`
	Residents []ResidentSummary `json:"residents"`
	// Work is what the session itself wrote in this project.
	Work ProjectWork `json:"work,omitzero"`
	// ResidentWork is the same per sub-agent ID, only for those that wrote.
	ResidentWork map[string]ProjectWork `json:"resident_work,omitempty"`
}

// ProjectWork describes recent writes of one agent in one project.
type ProjectWork struct {
	// Branches are the checked-out branches of the worktrees written to, or of
	// the working directory when nothing was written. Sorted.
	Branches []string `json:"branches,omitempty"`
	// Conflicts are repository-relative files the viewer wrote too, even in
	// another worktree. Sorted.
	Conflicts []string `json:"conflicts,omitempty"`
}

// ProjectNotes holds the notes kept for one project.
type ProjectNotes struct {
	// Key identifies the project; it is stable across daemon restarts and safe
	// in a file name.
	Key      string `json:"key"`
	Name     string `json:"name"`
	RepoRoot string `json:"repo_root"`
	// Notes are ordered from the oldest to the newest.
	Notes []ProjectNote `json:"notes"`
}

// ProjectNote is one note, written by a session for the others of its project.
type ProjectNote struct {
	// ID orders the notes of a project: a newer note has a greater ID.
	ID        string    `json:"id"`
	At        time.Time `json:"at"`
	SessionID ID        `json:"session_id"`
	Title     string    `json:"title,omitempty"`
	Text      string    `json:"text"`
}

// CreateSpec is a terminal-free session contract payload.
type CreateSpec struct {
	CWD        string    `json:"cwd"`
	Env        []string  `json:"env"`
	Args       []string  `json:"args"`
	ResumePath string    `json:"resume_path"`
	Fork       *ForkSpec `json:"fork"`
	Headless   bool      `json:"headless"`
	// Zutfile carries `zut run` packaged-agent settings that have no CLI
	// flag. Absent for ordinary sessions and older clients.
	Zutfile *ZutfileSpec `json:"zutfile,omitempty"`
	// NoAdvisor keeps the advisor out of this session (e.g. /btw side
	// chats, which must not forward their transcript). Absent for older
	// clients.
	NoAdvisor bool `json:"no_advisor,omitempty"`
	// Jail sets the new session's live sandbox lock: true locks, false
	// unlocks, nil keeps the jail_by_default setting. Successors (clear,
	// fork, picker resume) pass the predecessor's live state so /jail and
	// /unjail survive them. Absent for older clients.
	Jail *bool `json:"jail,omitempty"`
}

// ZutfileSpec is the packaged-agent part of a CreateSpec. Permissions is the
// manifest set already expanded for the workspace; a non-nil value must be
// enforced or session creation fails. Pre runs once when the session is
// created, never when clearing a session.
type ZutfileSpec struct {
	Name        string               `json:"name,omitempty"`
	DataDir     string               `json:"data_dir,omitempty"`
	Permissions *tools.PermissionSet `json:"permissions,omitempty"`
	SkillDirs   []string             `json:"skill_dirs,omitempty"`
	Pre         string               `json:"pre,omitempty"`
}

// WithoutPre returns a copy of z with Pre cleared, for session clear.
func (z *ZutfileSpec) WithoutPre() *ZutfileSpec {
	if z == nil {
		return nil
	}
	c := *z
	c.Pre = ""
	return &c
}

// ForkSpec mirrors core.BranchSession and BranchSessionHidden. UpToMessage is
// the number of message rows copied; root, cwd and version come from CreateSpec/Deps.
type ForkSpec struct {
	ParentPath  string `json:"parent_path"`
	UpToMessage int    `json:"up_to_message"`
	Hidden      bool   `json:"hidden"`
	// HistorySegment selects a zero-based historical era; nil uses the effective transcript.
	HistorySegment *int `json:"history_segment,omitempty"`
	// ParentFile is daemon-only identity captured at parent lookup, never client supplied.
	ParentFile os.FileInfo `json:"-"`
}

const (
	// AttachStateAttached denotes attached.
	AttachStateAttached AttachState = "attached"
	// AttachStateDetached denotes detached.
	AttachStateDetached AttachState = "detached"
)
const (
	// RunStateIdle denotes idle.
	RunStateIdle RunState = "idle"
	// RunStateRunning denotes running.
	RunStateRunning RunState = "running"
	// RunStateCompacting denotes compacting.
	RunStateCompacting RunState = "compacting"
	// RunStateClosing denotes closing.
	RunStateClosing RunState = "closing"
	// RunStateClosed denotes closed.
	RunStateClosed RunState = "closed"
)
const (
	// InputOriginUser denotes user.
	InputOriginUser InputOrigin = "user"
	// InputOriginScheduler denotes scheduler.
	InputOriginScheduler InputOrigin = "scheduler"
	// InputOriginGoal denotes goal.
	InputOriginGoal InputOrigin = "goal"
	// InputOriginExtension denotes extension.
	InputOriginExtension InputOrigin = "extension"
	// InputOriginResident denotes resident.
	InputOriginResident InputOrigin = "resident"
	// InputOriginInterSession denotes inter_session.
	InputOriginInterSession InputOrigin = "inter_session"
	// InputOriginTelegram denotes telegram.
	InputOriginTelegram InputOrigin = "telegram"
)
const (
	// SubmitModeAuto denotes auto.
	SubmitModeAuto SubmitMode = "auto"
	// SubmitModeSteer denotes steer.
	SubmitModeSteer SubmitMode = "steer"
	// SubmitModeQueue denotes queue.
	SubmitModeQueue SubmitMode = "queue"
)

// NestedCall is display metadata, separate from the model-visible result.
type NestedCall struct {
	ID          string          `json:"id"`
	Name        string          `json:"name"`
	Args        json.RawMessage `json:"args,omitempty"`
	ArgsSummary string          `json:"args_summary,omitempty"`
	Done        bool            `json:"done,omitempty"`
	IsError     bool            `json:"is_error,omitempty"`
	Denied      bool            `json:"denied,omitempty"`
	Summary     string          `json:"summary,omitempty"`
	StartedAt   time.Time       `json:"started_at,omitzero"`
	// Step describes a finished call without its diff, which is only kept
	// with the final result.
	Step *provider.ToolStep `json:"step,omitempty"`
}

// NestedDisplayText bounds retained display text at a UTF-8 boundary.
func NestedDisplayText(text string) string {
	if len(text) <= 200 {
		return text
	}
	end := 200
	for end > 0 && !utf8.RuneStart(text[end]) {
		end--
	}
	return text[:end]
}

func (t *LiveTool) appendNestedCall(call NestedCall) {
	if len(t.Calls) == 8 {
		// Calls can overlap: forget a finished one before a running one.
		oldest := max(0, slices.IndexFunc(t.Calls, func(c NestedCall) bool { return c.Done }))
		copy(t.Calls[oldest:], t.Calls[oldest+1:])
		t.Calls[7] = call
	} else {
		t.Calls = append(t.Calls, call)
	}
	t.CallsEarlier = t.CallsTotal - len(t.Calls)
}

// StartNestedCall retains only a bounded display record, never raw arguments.
func (t *LiveTool) StartNestedCall(id, name, target string, at time.Time) {
	if t.activeCalls == nil {
		t.activeCalls = make(map[string]struct{})
	}
	if _, exists := t.activeCalls[id]; exists {
		return
	}
	t.activeCalls[id] = struct{}{}
	t.CallsTotal++
	t.CallsRunning++
	t.appendNestedCall(NestedCall{ID: id, Name: name, ArgsSummary: NestedDisplayText(target), StartedAt: at})
}

// FinishNestedCall accounts for results even after their display record expires.
func (t *LiveTool) FinishNestedCall(e core.EvNestedToolResult) {
	step := provider.ToolStep{Name: e.Name, IsError: e.IsError, Denied: e.Denied}
	if e.Step != nil {
		step = *e.Step
		step.Diff = ""
	} else if e.IsError || e.Denied {
		step.Output = NestedDisplayText(e.Summary) // From an older peer.
	}
	_, started := t.activeCalls[e.ID]
	if started {
		delete(t.activeCalls, e.ID)
		t.CallsRunning--
	} else {
		t.CallsTotal++
	}
	if e.Denied {
		t.CallsDenied++
	} else if e.IsError {
		t.CallsErrors++
	}
	for j := range t.Calls {
		call := &t.Calls[j]
		if started && call.ID == e.ID {
			if step.Target == "" {
				step.Target = call.ArgsSummary
			}
			call.Done, call.IsError, call.Denied, call.Summary, call.Step = true, e.IsError, e.Denied, NestedDisplayText(e.Summary), &step
			return
		}
	}
	if !started {
		t.appendNestedCall(NestedCall{ID: e.ID, Name: e.Name, Done: true, IsError: e.IsError, Denied: e.Denied, Summary: NestedDisplayText(e.Summary), Step: &step})
	}
}

// NestedActivity projects the retained calls for display: the finished ones,
// the ones still running, and when each of those started.
func (t *LiveTool) NestedActivity() (done *provider.ToolActivity, running []provider.ToolStep, since []time.Time) {
	done = &provider.ToolActivity{Omitted: t.CallsEarlier}
	for _, call := range t.Calls {
		switch {
		case !call.Done:
			running = append(running, provider.ToolStep{Name: call.Name, Target: call.ArgsSummary})
			since = append(since, call.StartedAt)
		case call.Step != nil:
			done.Steps = append(done.Steps, *call.Step)
		default:
			step := provider.ToolStep{Name: call.Name, Target: call.ArgsSummary, IsError: call.IsError, Denied: call.Denied}
			if call.IsError || call.Denied {
				step.Output = call.Summary
			}
			done.Steps = append(done.Steps, step)
		}
	}
	return done, running, since
}

// RestoreNestedCalls initializes display counters and active IDs from a snapshot.
func (t *LiveTool) RestoreNestedCalls() {
	t.activeCalls = make(map[string]struct{})
	for _, id := range t.CallsActive {
		t.activeCalls[id] = struct{}{}
	}
	t.CallsActive = nil
	for j := range t.Calls {
		call := &t.Calls[j]
		if call.ArgsSummary == "" {
			call.ArgsSummary = NestedDisplayText(string(call.Args))
		}
		call.Args = nil
		call.Summary = NestedDisplayText(call.Summary)
		if !call.Done {
			t.activeCalls[call.ID] = struct{}{}
		}
	}
	if t.CallsTotal == 0 {
		t.CallsTotal = len(t.Calls)
		t.CallsRunning = len(t.activeCalls)
		for _, call := range t.Calls {
			if call.Denied {
				t.CallsDenied++
			} else if call.IsError {
				t.CallsErrors++
			}
		}
	}
	if len(t.Calls) > 8 {
		t.Calls = append([]NestedCall(nil), t.Calls[len(t.Calls)-8:]...)
	}
	t.CallsEarlier = t.CallsTotal - len(t.Calls)
}
