package core

import (
	"os"

	"golang.org/x/sys/unix"
)

// locksBlockIO reports whether a flock on f would block reads and writes
// through other descriptors. Linux emulates flock on SMB mounts with mandatory
// byte-range locks (flock(2), "CIFS details"), so transcripts there are never
// locked, and therefore never removed. An unknown filesystem counts as SMB.
func locksBlockIO(f *os.File) bool {
	var st unix.Statfs_t
	if err := unix.Fstatfs(int(f.Fd()), &st); err != nil {
		return true
	}
	// The width and sign of st.Type depend on the architecture.
	switch uint32(st.Type) {
	case unix.CIFS_SUPER_MAGIC, unix.SMB2_SUPER_MAGIC, unix.SMB_SUPER_MAGIC:
		return true
	}
	return false
}
