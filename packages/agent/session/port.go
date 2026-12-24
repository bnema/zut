package session

import (
	"context"
	"github.com/bnema/zut/packages/agent/extproto"
	"github.com/bnema/zut/packages/agent/subagents"
	"github.com/bnema/zut/packages/agent/tools"
	"github.com/bnema/zut/packages/core"
)

// Port is the session API shared by local and remote clients.
// Subscribe replays events after afterSeq, or returns ErrSeqTooOld.
// Slow subscribers receive a final detached/slow_consumer AttachEvent and close.
// ExtensionPanelInput uses the existing PanelKeyFromHost wire key.
type Port interface {
	Info() Info
	Snapshot(ctx context.Context) (Snapshot, error)
	Subscribe(ctx context.Context, afterSeq uint64) (<-chan Event, error)
	Submit(ctx context.Context, in Input) error
	Abort(ctx context.Context) error
	Compact(ctx context.Context) error
	CancelQueued(ctx context.Context, id string) error
	SlideBackQueued(ctx context.Context) (Input, error)
	ClearQueuedUser(ctx context.Context) error
	AnswerConfirmation(ctx context.Context, reqID string, decision core.ConfirmDecision) error
	AnswerQuestion(ctx context.Context, reqID string, answers []tools.QuestionAnswer) error
	ResolveDeferred(ctx context.Context, id, action string) error
	SetModel(ctx context.Context, providerName, model string) error
	SetReasoning(ctx context.Context, level string) error
	SetFastMode(ctx context.Context, enabled bool) error
	ApplyProfile(ctx context.Context, n int) error
	// AssignProfile stores p in slot (1-9); activate, or an active slot,
	// also switches the session to it.
	AssignProfile(ctx context.Context, slot int, p QuickModelShortcut, activate bool) error
	// ClearProfile empties slot; an active slot detaches without a model change.
	ClearProfile(ctx context.Context, slot int) error
	ApplySettings(ctx context.Context, patch SettingsPatch) error
	// SetAdvisor changes the persisted advisor configuration and refreshes
	// the session tools so the advisor tool follows the enabled state.
	SetAdvisor(ctx context.Context, change AdvisorChange) (AdvisorStatus, error)
	SetGoal(ctx context.Context, command GoalCommand) error
	ChangeCWD(ctx context.Context, path string) error
	SetJail(ctx context.Context, enabled bool) error
	SetTitle(ctx context.Context, title string) error
	RunShell(ctx context.Context, command string) (ShellResult, error)
	ToggleSkillPin(ctx context.Context, name string, global bool) error
	// SkillList returns the user-visible skills and the cwd's pin
	// preferences. It is read-only and allowed while a turn runs.
	SkillList(ctx context.Context) (SkillList, error)
	ReloadExtensions(ctx context.Context) error
	InvokeExtensionCommand(ctx context.Context, name, args string) error
	ExtensionPanelInput(ctx context.Context, ext, panelID string, key extproto.PanelKeyFromHost) error
	ReloadCredentials(ctx context.Context) error
	// ResidentList returns recent-first snapshots and the total resident count.
	ResidentList(ctx context.Context, offset, limit int) ([]subagents.ResidentSnapshot, int, error)
	// ResidentHistory returns bounded finalized transcript content; cursor is opaque.
	ResidentHistory(ctx context.Context, childID, olderCursor string, limit int) (subagents.ResidentHistoryPage, error)
	ResidentAction(ctx context.Context, command ResidentCommand) error
	SessionsQuery(ctx context.Context) (Tree, error)
	// PredictNextPrompt returns the user's likely next message, or "" when
	// the session is not idle or the model has no confident guess. It is a
	// side request: no events, persistence, or usage accounting.
	PredictNextPrompt(ctx context.Context) (string, error)
}

// Directory provides daemon-owned discovery and guarded inter-session delivery.
type Directory interface {
	List(context.Context) []Info
	// Tree groups open sessions by project. Conflicts are the files viewer and
	// another session both wrote; an empty viewer leaves them out.
	Tree(ctx context.Context, viewer ID) Tree
	// RecordWrites notes absolute paths written by a session, or by its
	// sub-agent child when child is not empty.
	RecordWrites(from ID, child string, paths []string)
	// Send delivers text to another session. wake states that the user agreed
	// to wake an inactive target; without it, such a send is refused with
	// ErrTargetInactive.
	Send(ctx context.Context, from, to ID, text string, wake bool) error
	// AddNote keeps a note of session from for the sessions of a project, and
	// returns the name of that project. An empty project means the one of the
	// session's working directory, else the only one it works on; a
	// NoteProjectError lists the choices when that is not enough. It wakes
	// nobody.
	AddNote(ctx context.Context, from ID, project, text string) (string, error)
	// Notes returns the notes kept for the projects viewer works on, sorted by
	// project.
	Notes(ctx context.Context, viewer ID) []ProjectNotes
}

// Factory constructs daemon session handles.
type Factory interface {
	Create(context.Context, CreateSpec) (Handle, error)
}

// Handle extends the client port with daemon lifecycle operations.
type Handle interface {
	Port
	SetAttach(ctx context.Context, state AttachState, reason string)
	Close(ctx context.Context, reason string) error
	Idle() bool
	Done() <-chan struct{}
	// CloseReason returns the first recorded close reason, or empty before close.
	// It is safe to call concurrently and is final after Done closes.
	CloseReason() string
}
