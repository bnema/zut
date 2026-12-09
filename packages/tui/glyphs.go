package tui

import "strings"

// Glyph modes accepted by the "glyphs" setting.
const (
	// GlyphsAuto uses ASCII on a limited terminal (see ConsoleTerm) and
	// Nerd Font glyphs otherwise.
	GlyphsAuto    = "auto"
	GlyphsNerd    = "nerd"
	GlyphsUnicode = "unicode"
	GlyphsASCII   = "ascii"
)

// Pin glyphs mark pinned sessions. Every glyph is one terminal cell wide.
const (
	// GlyphPinNerd is nf-md-pin (U+F0403).
	GlyphPinNerd    = "\U000F0403"
	GlyphPinUnicode = "▲"
	GlyphPinASCII   = "*"
)

// Note separators join a label and a dimmed note.
const (
	GlyphNoteSepUnicode = "·"
	GlyphNoteSepASCII   = "-"
)

// GlyphSet is the resolved set of symbols for one terminal.
type GlyphSet struct {
	Mode    string
	Pin     string
	NoteSep string
}

// NerdGlyphs needs a Nerd Font.
func NerdGlyphs() GlyphSet {
	return GlyphSet{Mode: GlyphsNerd, Pin: GlyphPinNerd, NoteSep: GlyphNoteSepUnicode}
}

// UnicodeGlyphs needs no Nerd Font.
func UnicodeGlyphs() GlyphSet {
	return GlyphSet{Mode: GlyphsUnicode, Pin: GlyphPinUnicode, NoteSep: GlyphNoteSepUnicode}
}

// ASCIIGlyphs is safe on the Linux console and older terminals.
func ASCIIGlyphs() GlyphSet {
	return GlyphSet{Mode: GlyphsASCII, Pin: GlyphPinASCII, NoteSep: GlyphNoteSepASCII}
}

// NormalizeGlyphMode returns a known glyph mode; unknown values are auto.
func NormalizeGlyphMode(mode string) string {
	switch m := strings.ToLower(strings.TrimSpace(mode)); m {
	case GlyphsNerd, GlyphsUnicode, GlyphsASCII:
		return m
	}
	return GlyphsAuto
}

// ResolveGlyphs selects the set for mode. Auto uses ASCII when term names
// a limited terminal and Nerd Font glyphs otherwise.
func ResolveGlyphs(mode, term string) GlyphSet {
	switch NormalizeGlyphMode(mode) {
	case GlyphsNerd:
		return NerdGlyphs()
	case GlyphsUnicode:
		return UnicodeGlyphs()
	case GlyphsASCII:
		return ASCIIGlyphs()
	}
	if ConsoleTerm(term) {
		return ASCIIGlyphs()
	}
	return NerdGlyphs()
}

// ConsoleTerm reports whether a TERM value names a terminal with a limited
// glyph repertoire: the Linux and BSD consoles, plain ANSI, dumb, the DEC
// vt* family, and monochrome variants.
func ConsoleTerm(term string) bool {
	term = strings.ToLower(strings.TrimSpace(term))
	switch term {
	case "linux", "ansi", "cons25", "dumb":
		return true
	}
	return strings.HasPrefix(term, "linux-") || strings.HasPrefix(term, "cons25-") ||
		strings.HasSuffix(term, ".linux") || decVTTerm(term) ||
		strings.HasSuffix(term, "-m") || strings.HasSuffix(term, "-mono")
}

// decVTTerm reports a DEC vt name: "vt" followed by a digit (vt52, vt100,
// vt220-8bit, ...).
func decVTTerm(term string) bool {
	return len(term) > 2 && strings.HasPrefix(term, "vt") && term[2] >= '0' && term[2] <= '9'
}
