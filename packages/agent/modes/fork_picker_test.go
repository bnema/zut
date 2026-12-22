package modes

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/tui"
)

func twoTurnTranscript() []provider.Message {
	return []provider.Message{
		jumpTextMsg(provider.RoleUser, "first prompt"),
		jumpTextMsg(provider.RoleAssistant, "first reply"),
		jumpTextMsg(provider.RoleUser, "second prompt"),
		jumpTextMsg(provider.RoleAssistant, "second reply"),
	}
}

// A very long prompt is cut once, so drawing it costs no more than a short
// one. The filter still matches the whole first line, and a closed picker
// keeps nothing of the transcript.
func TestForkPickerBoundsPreview(t *testing.T) {
	line := strings.Repeat("long ", 200_000) + "needle"
	d := newForkDialog()
	d.Open([]provider.Message{jumpTextMsg(provider.RoleUser, line)})

	require.Equal(t, forkPreviewRunes+len("..."), len(d.visible[0].Preview))
	d.HandleKey(tui.Key{Kind: tui.KeyPaste, Paste: "NEEDLE"})
	require.Len(t, d.visible, 1)

	act := d.HandleKey(tui.Key{Kind: tui.KeyEnter})
	require.Equal(t, forkDialogAction{Select: true, MessageIdx: 0}, act)
	require.Nil(t, d.all)
	require.Nil(t, d.visible)
}

func TestForkPickerPreviewStripsControlSequences(t *testing.T) {
	d := newForkDialog()
	d.Open([]provider.Message{jumpTextMsg(provider.RoleUser, "\x1b[31mred\x1b[0m \x1b]0;title\atext\bend")})
	require.Equal(t, "red text end", d.visible[0].Preview)
}

// Filtering the picker must not race the renderer (run with -race). The
// goroutine reads the dialog as redraw does, without the rest of the frame, so
// the two overlap often enough for the detector to see an unlocked write.
func TestForkPickerFilterWhileRendering(t *testing.T) {
	i, _, _, _ := newTreePortInteractive(t, t.TempDir(), "/w", twoTurnTranscript())
	i.runSlash(context.Background(), "/fork")

	rendering, stop, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	render := func() {
		i.mu.Lock()
		defer i.mu.Unlock()
		i.forkDialog.Render(tui.Dark, 80)
	}
	go func() {
		defer close(done)
		render()
		close(rendering)
		for {
			select {
			case <-stop:
				return
			default:
				render()
			}
		}
	}()
	<-rendering
	for range 200 {
		i.handleKey(context.Background(), tui.Key{Kind: tui.KeyRune, Rune: 's'})
		i.handleKey(context.Background(), tui.Key{Kind: tui.KeyBackspace})
	}
	close(stop)
	<-done
	i.handleKey(context.Background(), tui.Key{Kind: tui.KeyEsc})
}
