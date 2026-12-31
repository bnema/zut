package machinestate

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestParseMeminfo(t *testing.T) {
	reading, ok := parseMeminfo(strings.NewReader("MemTotal: 1000 kB\nMemAvailable: 400 kB\nSwapTotal: 100 kB\nSwapFree: 60 kB\n"))
	assert.True(t, ok)
	assert.Equal(t, Reading{RAMTotal: 1000 << 10, RAMAvailable: 400 << 10, SwapTotal: 100 << 10, SwapUsed: 40 << 10}, reading)

	_, ok = parseMeminfo(strings.NewReader("MemTotal: 1000 kB\n"))
	assert.False(t, ok)
}
