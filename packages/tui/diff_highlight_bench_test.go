package tui

import (
	"fmt"
	"strings"
	"testing"
)

// largeGoDiff returns one hunk of 2000 rows.
func largeGoDiff() string {
	var b strings.Builder
	b.WriteString("@@ -1,1500 +1,1500 @@\n")
	for i := range 500 {
		fmt.Fprintf(&b, " // step %d explains the next call\n", i)
		fmt.Fprintf(&b, "-\tvalue%d := compute(%d, \"old\")\n", i, i)
		fmt.Fprintf(&b, "+\tvalue%d := compute(%d, \"new\")\n", i, i)
		fmt.Fprintf(&b, " \tif value%d > 0 { return value%d }\n", i, i)
	}
	return b.String()
}

func BenchmarkLargeDiff(b *testing.B) {
	benchmarkLargeDiff(b, Dark)
}

// The default theme adapts to the terminal and formats tokens itself instead
// of through Chroma.
func BenchmarkLargeDiffTerminal(b *testing.B) {
	known := TerminalProfile{
		Foreground: ColorRGB(220, 220, 220), Background: ColorRGB(20, 20, 24),
		HasForeground: true, HasBackground: true,
		Depth: ColorDepthTrueColor, SchemeKnown: true,
	}
	for name, profile := range map[string]TerminalProfile{"unknown": {}, "known": known} {
		b.Run(name, func(b *testing.B) { benchmarkLargeDiff(b, TerminalTheme(profile)) })
	}
}

func benchmarkLargeDiff(b *testing.B, th Theme) {
	diff := largeGoDiff()
	v := &View{Theme: th}
	previous := highlightCache
	b.Cleanup(func() { highlightCache = previous })
	b.Run("cold", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			highlightCache = &highlightResultCache{max: 512}
			v.renderUnifiedDiff(diff, 100, "a.go")
		}
	})
	b.Run("cached", func(b *testing.B) {
		highlightCache = &highlightResultCache{max: 512}
		v.renderUnifiedDiff(diff, 100, "a.go")
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			v.renderUnifiedDiff(diff, 100, "a.go")
		}
	})
}
