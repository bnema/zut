//go:build !windows

package core

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// Removing a file leaves its open descriptors writing to an unlinked inode, so
// it must happen while the exclusive lock is still held.
const removeWhileOpen = true

// lockTranscriptShared marks f as open until it is closed. It waits for a
// pruner, which holds the exclusive lock only while it checks one file. Errors
// are ignored: a filesystem that cannot lock also fails tryLockExclusive.
func lockTranscriptShared(f *os.File) {
	if locksBlockIO(f) {
		return
	}
	for errors.Is(unix.Flock(int(f.Fd()), unix.LOCK_SH), unix.EINTR) {
	}
}

// tryLockExclusive reports whether no other open file holds a lock on f.
func tryLockExclusive(f *os.File) bool {
	return !locksBlockIO(f) && unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB) == nil
}
