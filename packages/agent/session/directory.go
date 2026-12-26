package session

import "context"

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
