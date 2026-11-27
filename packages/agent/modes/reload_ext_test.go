package modes

import (
	"strings"
	"testing"

	"github.com/bnema/zut/packages/agent/session/sessionmocks"
	"github.com/bnema/zut/packages/tui"
)

func TestRenderReloadErrorsPreservesMultilineAlignment(t *testing.T) {
	lines := renderReloadErrors(tui.Theme{Error: tui.Color256(1)}, []string{"failed to start\nextension directory: /tmp/ext\nstderr log: /tmp/ext.log"}, 80)
	if len(lines) != 3 {
		t.Fatalf("rendered %d lines, want 3: %q", len(lines), lines)
	}
	if !strings.Contains(lines[0], "✖ failed to start") {
		t.Fatalf("first line = %q, want error marker", lines[0])
	}
	for _, line := range lines[1:] {
		if !strings.Contains(line, "  ") {
			t.Fatalf("continuation line = %q, want indentation", line)
		}
	}
}

func TestStartupExtensionFailureAppearsInChatWithoutEnteringContext(t *testing.T) {
	i := NewInteractive(InteractiveConfig{
		Port:                   sessionmocks.NewMockPort(t),
		Theme:                  tui.Theme{Error: tui.Color256(1)},
		StartupExtensionErrors: []string{"startup failed: stderr log: /tmp/startup.log"},
	})

	chat := strings.Join(i.buildChatLocked(30), "\n")
	if !strings.Contains(chat, "startup failed") || !strings.Contains(chat, "/tmp/startup.log") {
		t.Fatalf("chat does not contain startup extension failure: %q", chat)
	}
	if got := len(i.portMsgs); got != 0 {
		t.Fatalf("session transcript contains %d startup error message(s), want none", got)
	}
}
