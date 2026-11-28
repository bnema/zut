package modes

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// jail_by_default is daemon-owned: the toggle sends a session patch and the
// daemon applies it to the session sandbox.
func TestJailByDefaultSettingSendsSessionPatch(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		i, port := newPortSettingsInteractive(t, InteractiveConfig{})
		patches := expectApplySettings(port, nil)
		i.applySettingToggle("jail_by_default", enabled)
		select {
		case patch := <-patches:
			require.NotNil(t, patch.JailByDefault)
			require.Equal(t, enabled, *patch.JailByDefault)
		case <-time.After(5 * time.Second):
			t.Fatal("ApplySettings was not called")
		}
		drainLoopCall(t, i)
		require.NotNil(t, i.cfg.JailByDefault, "settings dialog mirrors the applied default")
		require.Equal(t, enabled, *i.cfg.JailByDefault)
	}
}
