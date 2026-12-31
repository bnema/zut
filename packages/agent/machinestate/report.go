// Package machinestate reads the state of the machine the agent works on and
// decides when the model needs to see it again.
package machinestate

import (
	"context"
	"fmt"
)

// Reading is one measurement. Sizes are in bytes; DiskTotal is zero when the
// disk could not be measured.
type Reading struct {
	Load                   float64
	CPUs                   int
	RAMAvailable, RAMTotal uint64
	SwapUsed, SwapTotal    uint64
	DiskFree, DiskTotal    uint64
}

const (
	// changePercent is how far free RAM or disk must move, relative to its
	// total, to be worth showing in the middle of a turn.
	changePercent = 10
	// Crossing below these floors is always shown: a share of the RAM, and a
	// free disk size under which builds start to fail.
	lowRAMPercent = 15
	gib           = 1 << 30
	lowDiskBytes  = 10 * gib
)

// Hook reports the machine holding dir, for core.Agent.MachineState.
func Hook(dir string) func(context.Context, string, bool) (string, string) {
	return func(_ context.Context, previous string, newMessage bool) (string, string) {
		reading, ok := Read(dir)
		if !ok {
			return "", ""
		}
		return reading.Report(previous, newMessage)
	}
}

// Report returns the text to show and the cursor to give back next time, or
// two empty strings when the model already has a good enough picture.
// previous is the cursor of the last report shown, empty when there is none.
func (r Reading) Report(previous string, newMessage bool) (string, string) {
	var last Reading
	_, err := fmt.Sscanf(previous, cursorFormat, &last.RAMAvailable, &last.RAMTotal, &last.DiskFree, &last.DiskTotal)
	if !newMessage && err == nil && !r.changedSince(last) {
		return "", ""
	}
	return r.String(), fmt.Sprintf(cursorFormat, r.RAMAvailable, r.RAMTotal, r.DiskFree, r.DiskTotal)
}

const cursorFormat = "%d %d %d %d"

func (r Reading) changedSince(last Reading) bool {
	return moved(last.RAMAvailable, r.RAMAvailable, r.RAMTotal) ||
		moved(last.DiskFree, r.DiskFree, r.DiskTotal) ||
		lowRAM(r.RAMAvailable, r.RAMTotal) && !lowRAM(last.RAMAvailable, last.RAMTotal) ||
		lowDisk(r.DiskFree, r.DiskTotal) && !lowDisk(last.DiskFree, last.DiskTotal)
}

func moved(before, after, total uint64) bool {
	return total > 0 && (max(before, after)-min(before, after))*100 > total*changePercent
}

func lowRAM(available, total uint64) bool { return available*100 < total*lowRAMPercent }

// lowDisk is false for a disk that could not be measured.
func lowDisk(free, total uint64) bool { return total > 0 && free < lowDiskBytes }

func (r Reading) String() string {
	// Kept short: the model pays for every block it is given.
	text := fmt.Sprintf("[sys] load %.0f/%d, ram free %s/%sG", r.Load, r.CPUs, size(r.RAMAvailable), size(r.RAMTotal))
	if r.SwapTotal > 0 {
		text += fmt.Sprintf(", swap used %s/%sG", size(r.SwapUsed), size(r.SwapTotal))
	}
	if r.DiskTotal > 0 {
		text += fmt.Sprintf(", disk free %sG", size(r.DiskFree))
	}
	return text
}

// size formats bytes as GiB, with a decimal only where it matters.
func size(bytes uint64) string {
	value := float64(bytes) / gib
	if value < 10 {
		return fmt.Sprintf("%.1f", value)
	}
	return fmt.Sprintf("%.0f", value)
}
