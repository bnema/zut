package session

import (
	"errors"
	"strings"
)

// NoteProjectError reports a note whose project is unknown or ambiguous.
type NoteProjectError struct {
	// Projects are the names the session may choose from.
	Projects []string
}

func (e *NoteProjectError) Error() string {
	if len(e.Projects) == 0 {
		return "this session works on no project yet"
	}
	return "name the project of the note: " + strings.Join(e.Projects, ", ")
}

var (
	// ErrSeqTooOld reports event sequence too old.
	ErrSeqTooOld = errors.New("event sequence too old")
	// ErrClosed reports session closed.
	ErrClosed = errors.New("session closed")
	// ErrNotAttached reports session not attached.
	ErrNotAttached = errors.New("session not attached")
	// ErrBusy reports session busy.
	ErrBusy = errors.New("session busy")
	// ErrUnknownRequest reports unknown request.
	ErrUnknownRequest = errors.New("unknown request")
	// ErrMessageBudget reports a pair of sessions that exchanged too many
	// messages since the user last typed in either one.
	ErrMessageBudget = errors.New("inter-session message budget exhausted")
	// ErrTargetInactive reports a message to a session that is not in progress
	// and that the user has not agreed to wake up.
	ErrTargetInactive = errors.New("target session is inactive")
	// ErrNoteBudget reports a session that wrote too many notes since the user
	// last typed in it.
	ErrNoteBudget = errors.New("project note budget exhausted")
	// ErrInvalidFork reports incompatible or unavailable fork inputs.
	ErrInvalidFork = errors.New("invalid fork request")
	// ErrForkParentNotFound reports a fork whose parent transcript is not
	// owned by a live session, so its policy cannot be inherited.
	ErrForkParentNotFound = errors.New("parent session not found")
	// ErrProfileEmpty reports an unassigned model profile slot.
	ErrProfileEmpty = errors.New("model profile empty")
)
