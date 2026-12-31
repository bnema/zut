//go:build !linux

package machinestate

// Read is only implemented on Linux.
func Read(string) (Reading, bool) { return Reading{}, false }
