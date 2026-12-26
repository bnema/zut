package modes

import (
	"bytes"
	"image"
	"image/png"
	"strings"
	"testing"
	"time"

	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/agent/session/sessiontest"
	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/tui"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func setUnknownTerminal(t *testing.T, term string) {
	t.Helper()
	t.Setenv("ZUT_INLINE_IMAGES", "")
	t.Setenv("TERM", term)
	t.Setenv("TERM_PROGRAM", "")
	t.Setenv("KITTY_WINDOW_ID", "")
	t.Setenv("HERDR_ENV", "")
}

// inlineImagesItem opens /settings on the Run goroutine and returns the item.
func inlineImagesItem(t *testing.T, i *Interactive) settingsItem {
	t.Helper()
	found := make(chan settingsItem, 1)
	i.loopCalls <- func() {
		i.openSettingsDialog()
		for _, item := range i.settingsDialog.items {
			if item.key == "inline_images_enabled" {
				found <- item
			}
		}
		i.settingsDialog.Close()
	}
	select {
	case item := <-found:
		return item
	case <-time.After(5 * time.Second):
		t.Fatal("no inline images setting")
		return settingsItem{}
	}
}

func TestInteractiveGraphicsReplyShowsImages(t *testing.T) {
	setUnknownTerminal(t, "xterm-256color")
	var picture bytes.Buffer
	require.NoError(t, png.Encode(&picture, image.NewRGBA(image.Rect(0, 0, 8, 8))))

	port := sessiontest.NewPort(t)
	events := make(chan session.Event, 4)
	port.MockStatePort.EXPECT().Snapshot(mock.Anything).Return(session.Snapshot{
		Info: session.Info{ID: "s1", Run: session.RunStateIdle},
		Messages: []provider.Message{
			{Role: provider.RoleAssistant, Content: []provider.Content{
				provider.ToolCallBlock{ID: "t1", Name: "read", Arguments: []byte(`{"path":"a.png"}`)},
			}},
			{Role: provider.RoleTool, Content: []provider.Content{
				provider.ToolResultBlock{CallID: "t1", Content: []provider.Content{
					provider.ImageBlock{MimeType: "image/png", Data: picture.Bytes()},
				}},
			}},
		},
	}, nil).Once()
	expectPortSubscribe(port, events, nil)

	r, term := startPortKeys(t, port)
	r.waitOutput(t, "image - image/png")
	require.Contains(t, term.String(), tui.SeqQueryKittyGraphics)
	require.NotContains(t, term.String(), "a=T")
	before := inlineImagesItem(t, r.i)
	require.Equal(t, "this terminal does not support inline images", before.hint)

	term.send("\x1b_Gi=31;OK\x1b\\")
	require.Eventually(t, func() bool { return strings.Contains(term.String(), "\x1b_Ga=T") }, 5*time.Second, 10*time.Millisecond)

	after := inlineImagesItem(t, r.i)
	require.Equal(t, "terminal supports kitty/ghostty", after.hint)
	require.False(t, after.disabled)
}

func TestInteractiveGraphicsReplyRespectsDisabledSetting(t *testing.T) {
	setUnknownTerminal(t, "xterm-256color")
	disabled := false
	i := NewInteractive(InteractiveConfig{Terminal: &alertTestTerminal{}, InlineImagesEnabled: &disabled})
	i.confirmKittyGraphics()
	require.Equal(t, tui.ImageProtocolNone, i.view.ImageProto)

	i.applySettingToggle("inline_images_enabled", true)
	require.Equal(t, tui.ImageProtocolKitty, i.view.ImageProto)
}

func TestInteractiveProbeStartupOutput(t *testing.T) {
	setUnknownTerminal(t, "xterm-256color")
	port := sessiontest.NewPort(t)
	events := make(chan session.Event, 4)
	port.MockStatePort.EXPECT().Snapshot(mock.Anything).Return(session.Snapshot{Info: session.Info{ID: "s1", Run: session.RunStateIdle}}, nil).Once()
	expectPortSubscribe(port, events, nil)

	disabled := false
	r := startPortInteractive(t, port, nil, func(i *Interactive) { i.cfg.TerminalTitleEnabled = &disabled })
	// A loop call runs only after the startup queries are written.
	ran := make(chan struct{})
	r.i.loopCalls <- func() { close(ran) }
	waitSignal(t, ran, "loop call")

	output := r.term.String()
	before, after, found := strings.Cut(output, tui.SeqQueryKittyGraphics)
	require.True(t, found, "no graphics query")
	require.NotContains(t, before, tui.SeqClearScreenNoHome)
	require.Contains(t, after, tui.SeqClearScreenNoHome, "the clear must wipe an echoed query")
	require.NotContains(t, output, "\x1b]0;", "titles are disabled")
}

func TestInteractiveDoesNotAskADumbTerminal(t *testing.T) {
	setUnknownTerminal(t, "dumb")
	port := sessiontest.NewPort(t)
	events := make(chan session.Event, 4)
	port.MockStatePort.EXPECT().Snapshot(mock.Anything).Return(session.Snapshot{Info: session.Info{ID: "s1", Run: session.RunStateIdle}}, nil).Once()
	expectPortSubscribe(port, events, nil)

	r, term := startPortKeys(t, port)
	// A loop call runs only after the startup queries are written.
	ran := make(chan struct{})
	r.i.loopCalls <- func() { close(ran) }
	waitSignal(t, ran, "loop call")
	require.NotContains(t, term.String(), tui.SeqQueryKittyGraphics)
}
