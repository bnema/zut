//go:build !linux && !windows

package core

import "os"

func locksBlockIO(*os.File) bool { return false }
