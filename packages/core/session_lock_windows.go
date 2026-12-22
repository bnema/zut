//go:build windows

package core

import "os"

// Windows refuses to remove a file that another handle has open (os.OpenFile
// does not share delete access), so no lock is needed. Our own handle must be
// closed before removing.
const removeWhileOpen = false

func lockTranscriptShared(*os.File) {}

func tryLockExclusive(*os.File) bool { return true }
