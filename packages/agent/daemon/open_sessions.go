package daemon

import (
	"errors"
	"io/fs"
	"os"
)

// SessionOpened closes once a session has been created and listed as open.
func (d *Daemon) SessionOpened() <-chan struct{} { return d.opened }

// Reconciled closes once the first open session has reconciled its stored
// sub-agents. Call it only after SessionOpened closed.
func (d *Daemon) Reconciled() <-chan struct{} { return d.reconciled }

// Generation changes whenever a session is opened or closed, or switches
// transcript.
func (d *Daemon) Generation() uint64 { return d.generation.Load() }

// WithOpenSessions calls fn with the transcript paths of the open sessions.
// No session can be opened, switched or closed until fn returns, and a session
// being opened is waited for, so keep fn short. It returns ErrStopping without
// calling fn when the daemon does not serve. A session that reports no
// transcript is listed with the existing one it was asked for.
func (d *Daemon) WithOpenSessions(fn func(paths []string)) error {
	d.opMu.Lock()
	defer d.opMu.Unlock()
	if d.isStopping() {
		return ErrStopping
	}
	var paths []string
	for _, e := range d.entries() {
		switch {
		case e.parentPath != "":
			paths = append(paths, e.parentPath)
		case e.requestedPath != "":
			// A session asked to create the file has nothing to protect.
			if _, err := os.Lstat(e.requestedPath); !errors.Is(err, fs.ErrNotExist) {
				paths = append(paths, e.requestedPath)
			}
		}
	}
	fn(paths)
	return nil
}
