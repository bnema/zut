package modes

import (
	"sync"
	"testing"

	"github.com/bnema/zut/packages/tui"
)

// The renderer reads the spinner under i.mu while the main loop installs
// themes. Meaningful under -race.
func TestInstallResolvedThemeConfiguresSpinnerUnderLock(t *testing.T) {
	i := newArchiveInteractive(t)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 100 {
			i.mu.Lock()
			_ = i.spin.Frame()
			i.mu.Unlock()
		}
	}()
	for range 100 {
		i.installResolvedTheme(tui.ThemeResolution{Theme: tui.Light})
	}
	wg.Wait()
}
