package tui

import (
	"testing"

	"github.com/mattn/go-runewidth"
)

func TestResolveGlyphs(t *testing.T) {
	cases := []struct {
		mode, term string
		want       string
	}{
		{"", "xterm-256color", GlyphsNerd},
		{"auto", "linux", GlyphsASCII},
		{"auto", "vt100", GlyphsASCII},
		{"auto", "xterm-mono", GlyphsASCII},
		{"auto", "dumb", GlyphsASCII},
		{"bogus", "xterm-kitty", GlyphsNerd},
		{"nerd", "linux", GlyphsNerd},
		{"unicode", "xterm", GlyphsUnicode},
		{"ASCII", "xterm-kitty", GlyphsASCII},
	}
	for _, c := range cases {
		if got := ResolveGlyphs(c.mode, c.term).Mode; got != c.want {
			t.Errorf("ResolveGlyphs(%q, %q) = %s, want %s", c.mode, c.term, got, c.want)
		}
	}
}

func TestGlyphSetsAreOneCell(t *testing.T) {
	for _, set := range []GlyphSet{NerdGlyphs(), UnicodeGlyphs(), ASCIIGlyphs()} {
		if w := runewidth.StringWidth(set.Pin); w != 1 {
			t.Errorf("%s pin %q width = %d, want 1", set.Mode, set.Pin, w)
		}
	}
	ascii := ASCIIGlyphs()
	for _, r := range ascii.Pin + ascii.NoteSep {
		if r > 0x7e {
			t.Errorf("ASCII glyph %q is not ASCII", r)
		}
	}
}
