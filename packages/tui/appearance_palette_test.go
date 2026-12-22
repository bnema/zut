package tui

import (
	"fmt"
	"io"
	"strings"
	"testing"
)

// kittyPaletteReplies mimics kitty: one ST-terminated reply per slot with
// 16-bit channels. Slot n is rgb(n+1, 2n+1, 3n+1).
func kittyPaletteReplies() string {
	var b strings.Builder
	for slot := range 16 {
		r, g, bl := slot+1, 2*slot+1, 3*slot+1
		fmt.Fprintf(&b, "\x1b]4;%d;rgb:%02x%02x/%02x%02x/%02x%02x\x1b\\", slot, r, r, g, g, bl, bl)
	}
	return b.String()
}

func TestAppearanceSourceParsesSeparatePaletteReplies(t *testing.T) {
	input := &appearanceBytes{data: []byte(kittyPaletteReplies())}
	parser := &AppearanceParser{}
	parser.SetPendingColors(true)
	var events []ColorEvent
	source := NewAppearanceSource(input.read, input.peek, parser, func(e InputEvent) { events = append(events, *e.Color) })
	if b, err := source.ReadByte(); err != io.EOF {
		t.Fatalf("reply leaked as input: %q, %v", b, err)
	}
	if len(events) != 16 {
		t.Fatalf("events = %d, want 16", len(events))
	}
	for slot, event := range events {
		if want := ColorRGB(slot+1, 2*slot+1, 3*slot+1); event.Slot != slot || event.Color != want {
			t.Fatalf("event %d = %#v, want %#v", slot, event, want)
		}
	}
}

func TestPaletteSlotColorsIgnoreReportedRGB(t *testing.T) {
	unknown := TerminalProfile{Depth: ColorDepthTrueColor}
	known := unknown
	for slot := range known.Palette {
		known.Palette[slot] = ColorRGB(200, slot, 100)
		known.PaletteKnown |= 1 << slot
	}
	for name, profile := range map[string]TerminalProfile{"known": known, "unknown": unknown} {
		th := TerminalTheme(profile)
		for slot := range 16 {
			fg, bg := 30+slot, 40+slot
			if slot >= 8 {
				fg, bg = 90+slot-8, 100+slot-8
			}
			r, g, b := xterm256RGB(slot)
			rgb := fmt.Sprintf("2;%d;%d;%dm", r, g, b)
			for _, tt := range []struct {
				color          TerminalColor
				wantFG, wantBG string
			}{
				{TerminalPaletteSlot(slot), fmt.Sprintf("\x1b[%dm", fg), fmt.Sprintf("\x1b[%dm", bg)},
				{Color256(slot), "\x1b[38;" + rgb, "\x1b[48;" + rgb},
				{ColorRGB(1, 2, slot), fmt.Sprintf("\x1b[38;2;1;2;%dm", slot), fmt.Sprintf("\x1b[48;2;1;2;%dm", slot)},
			} {
				if got := th.fgPrefix(tt.color); got != tt.wantFG {
					t.Errorf("%s slot %d %#v: fg = %q, want %q", name, slot, tt.color, got, tt.wantFG)
				}
				if got := th.bgPrefix(tt.color); got != tt.wantBG {
					t.Errorf("%s slot %d %#v: bg = %q, want %q", name, slot, tt.color, got, tt.wantBG)
				}
			}
		}
	}
}

func TestDimColorBlendsReportedPaletteSlot(t *testing.T) {
	profile := TerminalProfile{Depth: ColorDepthTrueColor, Background: ColorRGB(20, 40, 60), HasBackground: true}
	profile.Palette[12] = ColorRGB(220, 100, 0)
	profile.PaletteKnown = 1 << 12
	th := TerminalTheme(profile)
	if got, want := th.DimColor(TerminalPaletteSlot(12), 50), ColorRGB(120, 70, 30); got != want {
		t.Fatalf("known slot = %#v, want %#v", got, want)
	}
	// Slot 9 is unreported: blend the xterm value (255, 0, 0).
	if got, want := th.DimColor(TerminalPaletteSlot(9), 50), ColorRGB(138, 20, 30); got != want {
		t.Fatalf("unknown slot = %#v, want %#v", got, want)
	}
}
