package tui

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	"image/png"
	"math"
	"os"
	"strconv"
	"strings"

	"github.com/bnema/zut/packages/internal/imagelimit"
)

// ImageProtocol describes which inline-image escape the current
// terminal understands.
type ImageProtocol int

const (
	ImageProtocolNone   ImageProtocol = iota // no inline images, use text fallback
	ImageProtocolITerm2                      // iTerm2 proprietary OSC 1337 File= (also: WezTerm)
	ImageProtocolKitty                       // Kitty graphics protocol
)

// ImageProbeUseful reports whether the terminal's answer to
// SeqQueryKittyGraphics could change the protocol: the environment neither
// identifies the terminal nor turns images off.
func ImageProbeUseful() bool {
	_, unknown := detectImageProtocol()
	return unknown
}

// ResolveImageProtocol returns the inline-image protocol of the current
// terminal, or ImageProtocolNone. kittyConfirmed is the terminal's answer to
// SeqQueryKittyGraphics; false means it was not asked or did not confirm.
//
// The default is to auto-detect from the environment: if the terminal
// advertises iTerm2 or Kitty-graphics support, we use it. The answer only
// upgrades a terminal the environment does not know; it never replaces an
// override, a detected protocol or a deliberate text fallback. The
// ZUT_INLINE_IMAGES env var overrides the default:
//
//	ZUT_INLINE_IMAGES=off         -> force text fallback
//	ZUT_INLINE_IMAGES=placeholder -> force text fallback (alias for off)
//	ZUT_INLINE_IMAGES=iterm       -> force iTerm2 protocol
//	ZUT_INLINE_IMAGES=kitty       -> force Kitty protocol
//	ZUT_INLINE_IMAGES=auto        -> explicit auto-detect (same as default)
func ResolveImageProtocol(kittyConfirmed bool) ImageProtocol {
	protocol, unknown := detectImageProtocol()
	if unknown && kittyConfirmed {
		return ImageProtocolKitty
	}
	return protocol
}

// detectImageProtocol applies the override, then auto-detection. unknown means
// the None result is a lack of information rather than a decision.
func detectImageProtocol() (protocol ImageProtocol, unknown bool) {
	switch strings.ToLower(os.Getenv("ZUT_INLINE_IMAGES")) {
	case "off", "none", "false", "0", "placeholder", "text":
		return ImageProtocolNone, false
	case "iterm", "iterm2":
		return ImageProtocolITerm2, false
	case "kitty":
		return ImageProtocolKitty, false
	}
	return detectImageProtocolAuto()
}

// detectImageProtocolAuto returns the best protocol by sniffing the
// current terminal via env vars.
func detectImageProtocolAuto() (protocol ImageProtocol, unknown bool) {
	termProgram := os.Getenv("TERM_PROGRAM")
	term := os.Getenv("TERM")
	kittyWindow := os.Getenv("KITTY_WINDOW_ID")

	// VS Code's integrated terminal and Herdr panes can inherit protocol
	// indicators from their host terminal without reliably rendering the
	// corresponding image escapes. Default to the text fallback in these
	// intermediaries. Users can still force a protocol via ZUT_INLINE_IMAGES.
	if strings.EqualFold(termProgram, "vscode") || os.Getenv("HERDR_ENV") != "" {
		return ImageProtocolNone, false
	}

	if kittyWindow != "" || strings.Contains(term, "kitty") || strings.Contains(term, "ghostty") {
		return ImageProtocolKitty, false
	}
	if termProgram == "ghostty" || termProgram == "kitty" {
		return ImageProtocolKitty, false
	}
	if termProgram == "WezTerm" {
		return ImageProtocolITerm2, false
	}
	// iTerm2's OSC 1337 inline image rendering is incompatible with
	// zut's full-screen per-row redraw: subsequent row clears erase
	// all but the first rendered image row, and doNotMoveCursor=1 is
	// not reliable across iTerm versions. Leave ghostty/kitty untouched
	// and fall back to the text placeholder in iTerm by default. Users
	// can still force the protocol with ZUT_INLINE_IMAGES=iterm.
	if termProgram == "iTerm.app" {
		return ImageProtocolNone, false
	}
	if strings.Contains(strings.ToLower(termProgram), "ghostty") {
		return ImageProtocolKitty, false
	}
	// A dumb terminal or the Linux console cannot draw images: do not ask.
	return ImageProtocolNone, term != "dumb" && term != "linux"
}

// RenderInlineImage returns a terminal escape sequence that draws data
// inline. If the protocol is None, returns "" so the caller can fall
// back to a text placeholder.
//
// maxCellsWide caps the rendered width in terminal cells (columns) for
// protocols that honor it. 0 means "let the terminal decide".
func RenderInlineImage(proto ImageProtocol, data []byte, mime string, maxCellsWide int) string {
	return RenderInlineImageScaled(proto, data, mime, maxCellsWide, 0)
}

// RenderInlineImageScaled renders an image with both width and height
// clamps (in terminal cells). Values <= 0 mean "let the terminal decide".
func RenderInlineImageScaled(proto ImageProtocol, data []byte, mime string, maxCellsWide, maxCellsHigh int) string {
	switch proto {
	case ImageProtocolITerm2:
		return renderITerm2(data, maxCellsWide, maxCellsHigh)
	case ImageProtocolKitty:
		return renderKitty(data, maxCellsWide, maxCellsHigh)
	}
	return ""
}

// renderITerm2 builds an OSC 1337 File= sequence. Works in iTerm2 and WezTerm.
//
// Reference: https://iterm2.com/documentation-images.html
func renderITerm2(data []byte, maxCellsWide, maxCellsHigh int) string {
	b64 := base64.StdEncoding.EncodeToString(data)
	var sb strings.Builder
	sb.WriteString("\x1b]1337;File=inline=1")
	if maxCellsWide > 0 {
		fmt.Fprintf(&sb, ";width=%d", maxCellsWide)
	}
	if maxCellsHigh > 0 {
		fmt.Fprintf(&sb, ";height=%d", maxCellsHigh)
	}
	sb.WriteString(";preserveAspectRatio=1")
	// doNotMoveCursor=1 keeps the cursor at the start of the image
	// after rendering. We need that so the caller can pad the tool body
	// row with spaces at a fixed terminal column without having to know
	// how many cells the image actually occupied (the rendered width
	// depends on the terminal's cell aspect ratio).
	sb.WriteString(";doNotMoveCursor=1:")
	sb.WriteString(b64)
	sb.WriteString("\x07")
	return sb.String()
}

// kittyEnsurePNG returns data unchanged when it is already a PNG, and
// otherwise decodes and re-encodes it to PNG so the Kitty graphics
// protocol (f=100, PNG-only) can render it. ok is false when the image cannot
// be converted or is too large to decode safely.
func kittyEnsurePNG(data []byte) (out []byte, ok bool) {
	if len(data) >= 8 && bytes.Equal(data[:8], []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A}) {
		return data, true
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || !imagelimit.Decodable(cfg) {
		return nil, false
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, false
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, false
	}
	return buf.Bytes(), true
}

// renderKitty builds a Kitty graphics protocol sequence. Supports chunked
// data via the "m" continuation flag; chunk size is 4096 to stay under
// terminal escape-buffer limits.
//
// The Kitty protocol preserves aspect ratio automatically when only one
// of c= (columns) or r= (rows) is set. Setting both causes the image to
// be stretched non-uniformly. We pick whichever constraint is tighter
// for the input image so it fits inside maxCellsWide x maxCellsHigh.
//
// Reference: https://sw.kovidgoyal.net/kitty/graphics-protocol/
func renderKitty(data []byte, maxCellsWide, maxCellsHigh int) string {
	// The Kitty graphics protocol with f=100 expects a PNG payload; it
	// has no JPEG/GIF decoder. Feeding it non-PNG bytes makes kitty/
	// ghostty reserve the cell rectangle but paint nothing, leaving an
	// empty box. Re-encode anything that is not already PNG to PNG so
	// the image actually renders regardless of its source format.
	data, ok := kittyEnsurePNG(data)
	if !ok {
		return "" // The caller shows its text fallback.
	}
	b64 := base64.StdEncoding.EncodeToString(data)
	const chunk = 4096
	var sb strings.Builder

	// Pick the most constraining dimension and use only it. Kitty
	// preserves aspect ratio when exactly one of c/r is provided.
	//
	// C=1 tells kitty/ghostty to not move the cursor after rendering
	// the image. We need that so the caller can pad the tool body row
	// with spaces at a fixed terminal column without having to know
	// how many cells the image actually occupied (the rendered width
	// depends on the terminal's cell aspect ratio, which differs across
	// fonts/terminals).
	hdr := "a=T,f=100,C=1"
	if maxCellsWide > 0 && maxCellsHigh > 0 {
		if pxW, pxH := ImageDimensions(data); pxW > 0 && pxH > 0 {
			// rows that the native width would produce at maxCellsWide.
			// Round up so we don't under-reserve and let following text
			// paint over the image on terminals whose cell metrics differ.
			nativeRows := int(math.Ceil(float64(pxH) * float64(maxCellsWide) / float64(pxW) / CellAspectRatio()))
			if nativeRows > maxCellsHigh {
				hdr += fmt.Sprintf(",r=%d", maxCellsHigh)
			} else {
				hdr += fmt.Sprintf(",c=%d", maxCellsWide)
			}
		} else {
			hdr += fmt.Sprintf(",c=%d", maxCellsWide)
		}
	} else if maxCellsWide > 0 {
		hdr += fmt.Sprintf(",c=%d", maxCellsWide)
	} else if maxCellsHigh > 0 {
		hdr += fmt.Sprintf(",r=%d", maxCellsHigh)
	}

	for i := 0; i < len(b64); i += chunk {
		end := i + chunk
		if end > len(b64) {
			end = len(b64)
		}
		more := 1
		if end == len(b64) {
			more = 0
		}
		if i == 0 {
			fmt.Fprintf(&sb, "\x1b_G%s,m=%d;%s\x1b\\", hdr, more, b64[i:end])
		} else {
			fmt.Fprintf(&sb, "\x1b_Gm=%d;%s\x1b\\", more, b64[i:end])
		}
	}
	return sb.String()
}

// ImageDimensions returns width and height in pixels, or zeros on error.
// Used for the text fallback so the user sees something useful.
func ImageDimensions(data []byte) (int, int) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return 0, 0
	}
	return cfg.Width, cfg.Height
}

// defaultCellAspectRatio approximates how many pixel-rows one terminal
// row occupies. Typical monospace cells are ~2x tall as wide; we use 2.0
// as a safe default. Used to compute the rendered row count when scaling
// an image to fit a cell width.
const defaultCellAspectRatio = 2.0

// CellAspectRatio returns the pixel-height / pixel-width ratio for one
// terminal cell. ZUT_CELL_ASPECT lets users tune inline-image row
// reservation for terminals/fonts where the default causes overlap or
// excessive blank space. Values outside a sane range are ignored.
func CellAspectRatio() float64 {
	v := strings.TrimSpace(os.Getenv("ZUT_CELL_ASPECT"))
	if v == "" {
		return defaultCellAspectRatio
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || f < 0.5 || f > 5 {
		return defaultCellAspectRatio
	}
	return f
}

// RowsForInlineImage returns the number of terminal rows an image
// rendered at cellsWide columns will occupy, preserving aspect ratio.
// Clamped to maxRows. Returns 0 if the image cannot be decoded.
func RowsForInlineImage(data []byte, cellsWide, maxRows int) int {
	w, h := ImageDimensions(data)
	if w <= 0 || h <= 0 || cellsWide <= 0 {
		return 0
	}
	scaleX := float64(w) / float64(cellsWide)
	rows := max(1, int(math.Ceil(float64(h)/(scaleX*CellAspectRatio()))))
	if maxRows > 0 && rows > maxRows {
		return maxRows
	}
	return rows
}
