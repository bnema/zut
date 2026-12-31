package machinestate

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestReport(t *testing.T) {
	base := Reading{Load: 3.25, CPUs: 24, RAMAvailable: 40 * gib, RAMTotal: 100 * gib, SwapUsed: gib, SwapTotal: 4 * gib, DiskFree: 500 * gib, DiskTotal: 1000 * gib}
	text, cursor := base.Report("", false)
	assert.Equal(t, "[sys] load 3/24, ram free 40/100G, swap used 1.0/4.0G, disk free 500G", text)

	for name, tc := range map[string]struct {
		ram, disk  uint64
		newMessage bool
		shown      bool
	}{
		"unchanged":               {ram: 40, disk: 500},
		"new message":             {ram: 40, disk: 500, newMessage: true, shown: true},
		"ram moved by 10 percent": {ram: 30, disk: 500},
		"ram dropped further":     {ram: 29, disk: 500, shown: true},
		"ram freed":               {ram: 51, disk: 500, shown: true},
		"disk filled":             {ram: 40, disk: 399, shown: true},
	} {
		t.Run(name, func(t *testing.T) {
			next := base
			next.RAMAvailable, next.DiskFree = tc.ram*gib, tc.disk*gib
			text, _ := next.Report(cursor, tc.newMessage)
			assert.Equal(t, tc.shown, text != "")
		})
	}
}

func TestReportShowsLowRAMOnce(t *testing.T) {
	reading := Reading{RAMAvailable: 20 * gib, RAMTotal: 100 * gib}
	_, cursor := reading.Report("", true)
	reading.RAMAvailable = 14 * gib
	text, cursor := reading.Report(cursor, false)
	assert.NotEmpty(t, text)

	reading.RAMAvailable = 13 * gib
	text, _ = reading.Report(cursor, false)
	assert.Empty(t, text)
}

// Below 10% free, only the floor can still report a filling disk.
func TestReportShowsLowDiskOnce(t *testing.T) {
	reading := Reading{RAMAvailable: 50 * gib, RAMTotal: 100 * gib, DiskFree: 50 * gib, DiskTotal: 1000 * gib}
	_, cursor := reading.Report("", true)
	reading.DiskFree = 9 * gib
	text, cursor := reading.Report(cursor, false)
	assert.Contains(t, text, "disk free 9.0G")

	reading.DiskFree = 8 * gib
	text, _ = reading.Report(cursor, false)
	assert.Empty(t, text)
}
