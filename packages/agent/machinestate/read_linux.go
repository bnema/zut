package machinestate

import (
	"io"
	"os"
	"runtime"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// Read measures the machine and the filesystem holding dir. It returns false
// when the memory cannot be read.
func Read(dir string) (Reading, bool) {
	file, err := os.Open("/proc/meminfo")
	if err != nil {
		return Reading{}, false
	}
	defer file.Close()
	reading, ok := parseMeminfo(file)
	if !ok {
		return Reading{}, false
	}
	reading.CPUs = runtime.NumCPU()
	if data, err := os.ReadFile("/proc/loadavg"); err == nil {
		first, _, _ := strings.Cut(string(data), " ")
		reading.Load, _ = strconv.ParseFloat(first, 64)
	}
	var disk unix.Statfs_t
	if unix.Statfs(dir, &disk) == nil && disk.Bsize > 0 {
		// Block counts are in fragments, which FUSE may size apart from Bsize.
		size := uint64(disk.Bsize)
		if disk.Frsize > 0 {
			size = uint64(disk.Frsize)
		}
		reading.DiskFree, reading.DiskTotal = disk.Bavail*size, disk.Blocks*size
	}
	return reading, true
}

func parseMeminfo(source io.Reader) (Reading, bool) {
	data, err := io.ReadAll(source)
	if err != nil {
		return Reading{}, false
	}
	values := map[string]uint64{}
	for line := range strings.Lines(string(data)) {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		if kib, err := strconv.ParseUint(fields[1], 10, 64); err == nil {
			values[fields[0]] = kib * 1024
		}
	}
	reading := Reading{
		RAMAvailable: values["MemAvailable:"], RAMTotal: values["MemTotal:"],
		SwapTotal: values["SwapTotal:"],
	}
	reading.SwapUsed = reading.SwapTotal - min(values["SwapFree:"], reading.SwapTotal)
	_, known := values["MemAvailable:"]
	return reading, known && reading.RAMTotal > 0
}
