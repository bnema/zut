package modes

import (
	"context"
	"fmt"
	"github.com/bnema/zut/packages/agent/session"
	"strings"
	"testing"

	"github.com/bnema/zut/packages/tui"
)

func newNotesTestInteractive() *Interactive {
	i := &Interactive{dirty: make(chan struct{}, 1)}
	i.cfg.Theme = tui.Theme{
		Muted: tui.Color256(8), Warning: tui.Color256(3), Error: tui.Color256(1),
		Tool: tui.Color256(2), Accent: tui.Color256(4),
	}
	return i
}

func applyTestChrome(i *Interactive, chrome session.ExtChrome) {
	i.handleSessionEvent(context.Background(), session.Event{Kind: session.EvExtChrome, Data: session.ExtChromeEvent{ExtChrome: chrome}})
}

func TestPersistentExtensionWidgetRowsAreBounded(t *testing.T) {
	i := newNotesTestInteractive()
	lines := make([]string, 20)
	for idx := range lines {
		lines[idx] = "line"
	}
	applyTestChrome(i, session.ExtChrome{Widgets: map[string]map[string]session.ExtWidget{"extension": {"widget": {Position: "above_input", Title: "Title", Lines: lines}}}})

	i.mu.Lock()
	got := i.extensionChromeLinesLocked(80)
	i.mu.Unlock()
	if len(got) != maxExtensionWidgetRows {
		t.Fatalf("widget rows = %d, want %d: %v", len(got), maxExtensionWidgetRows, got)
	}
	if !strings.Contains(strings.Join(got, "\n"), "extension widgets truncated") {
		t.Fatalf("bounded widget rows omitted truncation marker: %v", got)
	}
}

func TestPersistentExtensionStatusRowsAreBounded(t *testing.T) {
	i := newNotesTestInteractive()
	statuses := map[string]session.ExtStatus{}
	for n := 0; n < maxExtensionStatusRows+4; n++ {
		statuses[fmt.Sprintf("status-%d", n)] = session.ExtStatus{Level: "info", Text: "line"}
	}

	applyTestChrome(i, session.ExtChrome{Statuses: map[string]map[string]session.ExtStatus{"extension": statuses}})

	i.mu.Lock()
	got := i.extensionChromeLinesLocked(80)
	i.mu.Unlock()
	if len(got) != maxExtensionStatusRows {
		t.Fatalf("status rows = %d, want %d: %v", len(got), maxExtensionStatusRows, got)
	}
	if !strings.Contains(strings.Join(got, "\n"), "extension statuses truncated") {
		t.Fatalf("bounded status rows omitted truncation marker: %v", got)
	}
}

func TestPersistentExtensionStatusAndWidget(t *testing.T) {
	i := newNotesTestInteractive()
	applyTestChrome(i, session.ExtChrome{
		Statuses: map[string]map[string]session.ExtStatus{"sample": {"progress": {Level: "success", Text: "2/4 tasks checked"}}},
		Widgets:  map[string]map[string]session.ExtWidget{"sample": {"plan": {Position: "above_input", Title: "Plan", Lines: []string{"Current phase: parse", "[ ] read files"}}}},
	})

	i.mu.Lock()
	lines := i.extensionChromeLinesLocked(80)
	statusKey := i.extensionStatusesKeyLocked()
	widgetKey := i.extensionWidgetsKeyLocked()
	i.mu.Unlock()
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "2/4 tasks checked") || !strings.Contains(joined, "Plan") || !strings.Contains(joined, "[ ] read files") {
		t.Fatalf("persistent extension chrome = %q", joined)
	}
	if !strings.Contains(statusKey, "sample/progress/success/2/4 tasks checked") {
		t.Fatalf("status cache key = %q", statusKey)
	}
	if !strings.Contains(widgetKey, "sample/plan/above_input/Plan") {
		t.Fatalf("widget cache key = %q", widgetKey)
	}

	applyTestChrome(i, session.ExtChrome{})
	if len(i.extStatuses) != 0 || len(i.extWidgets) != 0 {
		t.Fatalf("persistent extension chrome was not cleared: statuses=%v widgets=%v", i.extStatuses, i.extWidgets)
	}
}

func TestInteractiveRedrawPlacesWidgetAboveInput(t *testing.T) {
	term := &alertTestTerminal{}
	i := NewInteractive(InteractiveConfig{Terminal: term, Theme: tui.Dark})
	i.rend.Resize(80, 24)
	applyTestChrome(i, session.ExtChrome{Widgets: map[string]map[string]session.ExtWidget{"sample": {"plan": {Position: "above_input", Title: "Plan", Lines: []string{"[ ] read files"}}}}})
	i.redraw()

	out := stripANSIBytes(term.String())
	if !strings.Contains(out, "Plan") || !strings.Contains(out, "[ ] read files") {
		t.Fatalf("redraw omitted above-input widget: %q", out)
	}
}
