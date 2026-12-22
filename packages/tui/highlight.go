package tui

import (
	"bytes"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/alecthomas/chroma/v2"
	"github.com/alecthomas/chroma/v2/formatters"
	"github.com/alecthomas/chroma/v2/lexers"
	"github.com/alecthomas/chroma/v2/styles"
)

// HighlightCode syntax-colors src and returns the result split into lines,
// ready for a line-based diff renderer. If no language is given or
// chroma has no lexer for it, src is returned as-is (one entry per line).
// Safe to call from multiple goroutines.
//
// Results are memoised by (lang, src) so repeated calls from the view
// builder (which runs on every redraw) don't re-tokenise. Cache is
// bounded and evicts oldest entries past its cap.
func HighlightCode(src, lang string) []string {
	return Dark.HighlightCode(src, lang)
}

// HighlightCode syntax-colors src using this theme's syntax palette.
func (th Theme) HighlightCode(src, lang string) []string {
	styleKey := th.syntaxKey()
	if out, ok := highlightCache.lookup(styleKey, lang, src); ok {
		return out
	}
	out, cacheable := th.highlightCode(src, lang)
	if cacheable {
		highlightCache.store(styleKey, lang, src, out)
	}
	return out
}

// highlightCodeUncached highlights src without touching highlightCache.
// Live streaming uses it so ever-growing prefixes never fill the cache.
func (th Theme) highlightCodeUncached(src, lang string) []string {
	out, _ := th.highlightCode(src, lang)
	return out
}

// highlightCode does the highlighting work. cacheable is false only when
// no formatter is available, matching the historical cache behavior.
func (th Theme) highlightCode(src, lang string) (out []string, cacheable bool) {
	lexer := chooseLexer(lang)
	if lexer == nil {
		return strings.Split(src, "\n"), true
	}
	iterator, err := lexer.Tokenise(nil, src)
	if err != nil {
		return strings.Split(src, "\n"), true
	}
	if th.UseTerminalPalette {
		return formatTerminalTokens(th, iterator), true
	}
	style := th.chromaStyle()
	formatterName := "terminal256"
	if th.Terminal.ColorDepth() == ColorDepthTrueColor {
		formatterName = "terminal16m"
	}
	formatter := formatters.Get(formatterName)
	if formatter == nil {
		return strings.Split(src, "\n"), false
	}
	var buf bytes.Buffer
	if err := formatter.Format(&buf, style, iterator); err != nil {
		return strings.Split(src, "\n"), true
	}
	return strings.Split(strings.TrimRight(stripANSIBackgrounds(buf.String()), "\n"), "\n"), true
}

// formatTerminalTokens keeps Chroma's lexer but owns terminal formatting for
// adaptive themes. Chroma's terminal formatters map duplicate ANSI RGB values
// through the xterm cube, losing an intended palette slot such as bright blue.
func formatTerminalTokens(th Theme, iterator chroma.Iterator) []string {
	var out strings.Builder
	// Resolving a style and building its sequence costs more than a token.
	prefixes := make(map[chroma.TokenType]string)
	for token := iterator(); token != chroma.EOF; token = iterator() {
		prefix, ok := prefixes[token.Type]
		if !ok {
			color, bold, italic := terminalTokenStyle(th, token.Type)
			prefix = th.fgPrefix(color)
			if bold {
				prefix += "\x1b[1m"
			}
			if italic {
				prefix += "\x1b[3m"
			}
			prefixes[token.Type] = prefix
		}
		// Coalesced Chroma tokens can span rows. Close the style before each
		// newline and reopen it for the next segment so every rendered row is
		// self-contained and cannot bleed into padding or following text.
		for index, segment := range strings.Split(token.Value, "\n") {
			if index > 0 {
				out.WriteByte('\n')
			}
			if segment == "" {
				continue
			}
			out.WriteString(prefix)
			out.WriteString(segment)
			out.WriteString(reset)
		}
	}
	return strings.Split(strings.TrimRight(out.String(), "\n"), "\n")
}

func terminalTokenStyle(th Theme, typ chroma.TokenType) (TerminalColor, bool, bool) {
	color, bold, italic := terminalTokenDefault(th, typ)
	if entry, ok := terminalSyntaxEntry(th, typ); ok {
		if entry.Colour.IsSet() {
			color = ColorRGB(int(entry.Colour.Red()), int(entry.Colour.Green()), int(entry.Colour.Blue()))
		}
		if entry.Bold != chroma.Pass {
			bold = entry.Bold == chroma.Yes
		}
		if entry.Italic != chroma.Pass {
			italic = entry.Italic == chroma.Yes
		}
	}
	return color, bold, italic
}

func terminalTokenDefault(th Theme, typ chroma.TokenType) (TerminalColor, bool, bool) {
	switch {
	case typ.InCategory(chroma.Comment):
		return th.Muted, false, true
	case typ == chroma.LiteralStringEscape || typ == chroma.Error:
		return th.Error, false, false
	case typ.InSubCategory(chroma.LiteralString):
		return th.Tool, false, false
	case typ.InSubCategory(chroma.LiteralNumber):
		return th.Warning, false, false
	case typ.InCategory(chroma.Keyword):
		return th.Accent, true, false
	case typ.InCategory(chroma.Name):
		return TerminalPaletteSlot(14), false, false
	default:
		return TerminalDefault(), false, false
	}
}

func terminalSyntaxEntry(th Theme, typ chroma.TokenType) (chroma.StyleEntry, bool) {
	if entry := terminalSyntaxOverride(th.Syntax, typ); entry != "" {
		parsed, err := chroma.ParseStyleEntry(entry)
		return parsed, err == nil
	}
	if th.SyntaxBaseStyle != "" {
		return styles.Get(th.SyntaxBaseStyle).Get(typ), true
	}
	return chroma.StyleEntry{}, false
}

func terminalSyntaxOverride(s SyntaxTheme, typ chroma.TokenType) string {
	switch {
	case typ == chroma.KeywordConstant:
		return firstSyntaxOverride(s.KeywordConstant, s.Keyword)
	case typ == chroma.KeywordDeclaration:
		return firstSyntaxOverride(s.KeywordDeclaration, s.Keyword)
	case typ == chroma.KeywordNamespace:
		return firstSyntaxOverride(s.KeywordNamespace, s.Keyword)
	case typ == chroma.KeywordReserved:
		return firstSyntaxOverride(s.KeywordReserved, s.Keyword)
	case typ == chroma.KeywordType:
		return firstSyntaxOverride(s.KeywordType, s.Keyword)
	case typ.InCategory(chroma.Keyword):
		return s.Keyword
	case typ == chroma.NameBuiltin:
		return firstSyntaxOverride(s.NameBuiltin, s.NameFunction)
	case typ == chroma.NameFunction:
		return s.NameFunction
	case typ == chroma.NameClass:
		return firstSyntaxOverride(s.NameClass, s.NameFunction)
	case typ == chroma.NameDecorator:
		return firstSyntaxOverride(s.NameDecorator, s.NameFunction)
	case typ == chroma.LiteralStringEscape:
		return firstSyntaxOverride(s.LiteralStringEscape, s.LiteralString)
	case typ.InSubCategory(chroma.LiteralString):
		return s.LiteralString
	case typ.InSubCategory(chroma.LiteralNumber):
		return s.LiteralNumber
	case typ == chroma.CommentPreproc:
		return firstSyntaxOverride(s.CommentPreproc, s.Comment)
	case typ.InCategory(chroma.Comment):
		return s.Comment
	case typ.InCategory(chroma.Operator):
		return s.Operator
	case typ.InCategory(chroma.Punctuation):
		return s.Punctuation
	default:
		return s.Text
	}
}

func firstSyntaxOverride(entries ...string) string {
	for _, entry := range entries {
		if entry != "" {
			return entry
		}
	}
	return ""
}

// highlightResultCache is a simple FIFO cache bounded by entries and bytes:
// past its entry capacity we drop the oldest half, and past its byte budget
// the oldest entries until it fits. That's good enough since tool_result text
// doesn't change once emitted, so cache hits are frequent and evictions rare.
type highlightResultCache struct {
	mu       sync.Mutex
	max      int
	maxBytes int
	bytes    int // keys and output of the stored entries
	data     map[string][]string
	order    []string
}

// highlightCacheBytes keeps both sides of the largest highlighted diff hunk:
// addedFileHighlightMaxBytes of source colored token by token takes up to
// about 13 MiB per side in true color. An ordinary block takes a few KiB.
const highlightCacheBytes = 32 << 20

func newHighlightCache() *highlightResultCache {
	return &highlightResultCache{max: 512, maxBytes: highlightCacheBytes}
}

func highlightEntryBytes(key string, out []string) int {
	n := len(key)
	for _, line := range out {
		n += len(line)
	}
	return n
}

func (c *highlightResultCache) key(styleKey, lang, src string) string {
	return styleKey + "\x00" + lang + "\x00" + src
}

func (c *highlightResultCache) lookup(styleKey, lang, src string) ([]string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.data[c.key(styleKey, lang, src)]
	return v, ok
}

func (c *highlightResultCache) store(styleKey, lang, src string, out []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.data == nil {
		c.data = make(map[string][]string)
	}
	k := c.key(styleKey, lang, src)
	size := highlightEntryBytes(k, out)
	if c.maxBytes > 0 && size > c.maxBytes {
		return
	}
	if old, ok := c.data[k]; ok {
		c.bytes -= highlightEntryBytes(k, old)
	} else {
		c.order = append(c.order, k)
	}
	c.data[k] = out
	c.bytes += size
	cut := 0
	if c.max > 0 && len(c.order) > c.max {
		// Evict the oldest half so we amortise the cost.
		cut = len(c.order) / 2
	}
	for i := 0; i < len(c.order) && (i < cut || c.maxBytes > 0 && c.bytes > c.maxBytes); i++ {
		old := c.order[i]
		c.bytes -= highlightEntryBytes(old, c.data[old])
		delete(c.data, old)
		cut = max(cut, i+1)
	}
	if cut > 0 {
		c.order = append([]string(nil), c.order[cut:]...)
	}
}

var highlightCache = newHighlightCache()

// LanguageFromPath maps file extensions to chroma lexer names.
func LanguageFromPath(p string) string {
	ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(p)), ".")
	base := strings.ToLower(filepath.Base(p))
	if lang := filenameLang[base]; lang != "" {
		return lang
	}
	return extLang[ext]
}

// stripANSIBackgrounds removes SGR background-color attributes emitted by
// terminal syntax formatters while preserving foreground colors and styles.
// Chroma's inherited styles can assign black backgrounds to a few tokens
// (notably punctuation/error-ish spans), which looks like random black blocks
// inside zut's tool bodies. Foreground color is enough for code.
//
// Extended color parameters ("38;5;N", "38;2;R;G;B" and their "48;..."
// background twins) are consumed as whole units. The color index of an
// extended foreground is a value, not a standalone ANSI code: stripping a
// "45" or "101" out of "\x1b[38;5;45m" leaves the malformed "\x1b[38;5m",
// whose leftover "5" terminals read as blink (SGR 5). A truncated extended
// color cannot be rendered anyway, so it is dropped rather than forwarded.
func stripANSIBackgrounds(s string) string {
	var out strings.Builder
	out.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] != 0x1b || i+1 >= len(s) || s[i+1] != '[' {
			out.WriteByte(s[i])
			i++
			continue
		}
		j := i + 2
		for j < len(s) && s[j] != 'm' {
			j++
		}
		if j >= len(s) {
			out.WriteString(s[i:])
			break
		}
		params := strings.Split(s[i+2:j], ";")
		kept := make([]string, 0, len(params))
		for p := 0; p < len(params); p++ {
			param := params[p]
			switch param {
			case "38", "48":
				span, complete := extendedColorSpan(params, p)
				if complete && param == "38" {
					kept = append(kept, span...)
				}
				// Consume the whole unit either way: a truncated
				// "38;5" must not leave its "5" to be read as blink.
				p += len(span) - 1
				continue
			case "49":
				continue
			}
			// 40-47 and 100-107 are ANSI background colors.
			if len(param) == 2 && param[0] == '4' && param[1] >= '0' && param[1] <= '7' {
				continue
			}
			if len(param) == 3 && param[0] == '1' && param[1] == '0' && param[2] >= '0' && param[2] <= '7' {
				continue
			}
			kept = append(kept, param)
		}
		if len(kept) > 0 {
			out.WriteString("\x1b[")
			out.WriteString(strings.Join(kept, ";"))
			out.WriteByte('m')
		}
		i = j + 1
	}
	return out.String()
}

// extendedColorSpan returns the parameter run that belongs to the extended
// color starting at params[i] ("38" or "48"): "5;N" or "2;R;G;B". complete
// reports whether the run can be rendered; a truncated run is still returned
// so its parameters are consumed instead of being reprocessed as standalone
// codes (a bare "5" would mean blink).
func extendedColorSpan(params []string, i int) (span []string, complete bool) {
	if i+1 >= len(params) {
		return params[i : i+1], false
	}
	switch params[i+1] {
	case "5":
		if i+2 >= len(params) {
			return params[i : i+2], false
		}
		return params[i : i+3], true
	case "2":
		if i+5 > len(params) {
			return params[i:], false
		}
		return params[i : i+5], true
	}
	return params[i : i+1], false
}

// chooseLexer picks the best lexer for a language hint; falls back to
// nil (no highlighting) if the hint is empty or unknown.
func chooseLexer(lang string) chroma.Lexer {
	if lang == "" {
		return nil
	}
	if l := lexers.Get(lang); l != nil {
		return chroma.Coalesce(l)
	}
	// Chroma accepts aliases; try common spellings.
	if l := lexers.Get(strings.ToLower(lang)); l != nil {
		return chroma.Coalesce(l)
	}
	return nil
}

// chromaStyle builds a syntax style from the theme. Falls back to
// chroma's bundled fallback style if the configured base style or
// overrides cannot be built.
func (th Theme) chromaStyle() *chroma.Style {
	base := th.SyntaxBaseStyle
	if base == "" {
		base = "monokai"
	}
	style := styles.Get(base)
	if style == nil {
		style = styles.Fallback
	}
	builder := style.Builder()
	add := func(tt chroma.TokenType, entry string) {
		if strings.TrimSpace(entry) != "" {
			builder.Add(tt, entry)
		}
	}
	syn := th.Syntax
	add(chroma.Keyword, syn.Keyword)
	add(chroma.KeywordConstant, syn.KeywordConstant)
	add(chroma.KeywordDeclaration, syn.KeywordDeclaration)
	add(chroma.KeywordNamespace, syn.KeywordNamespace)
	add(chroma.KeywordReserved, syn.KeywordReserved)
	add(chroma.KeywordType, syn.KeywordType)
	add(chroma.NameBuiltin, syn.NameBuiltin)
	add(chroma.NameFunction, syn.NameFunction)
	add(chroma.NameClass, syn.NameClass)
	add(chroma.NameDecorator, syn.NameDecorator)
	add(chroma.LiteralString, syn.LiteralString)
	add(chroma.LiteralStringEscape, syn.LiteralStringEscape)
	add(chroma.LiteralNumber, syn.LiteralNumber)
	add(chroma.Comment, syn.Comment)
	add(chroma.CommentPreproc, syn.CommentPreproc)
	add(chroma.Operator, syn.Operator)
	add(chroma.Punctuation, syn.Punctuation)
	add(chroma.Text, syn.Text)
	builder.Add(chroma.Background, " bg:")

	s, err := builder.Build()
	if err != nil {
		return styles.Fallback
	}
	return s
}

func (th Theme) syntaxKey() string {
	syn := th.Syntax
	return strings.Join([]string{
		th.terminalSyntaxKeyPart(),
		th.SyntaxBaseStyle,
		syn.Keyword,
		syn.KeywordConstant,
		syn.KeywordDeclaration,
		syn.KeywordNamespace,
		syn.KeywordReserved,
		syn.KeywordType,
		syn.NameBuiltin,
		syn.NameFunction,
		syn.NameClass,
		syn.NameDecorator,
		syn.LiteralString,
		syn.LiteralStringEscape,
		syn.LiteralNumber,
		syn.Comment,
		syn.CommentPreproc,
		syn.Operator,
		syn.Punctuation,
		syn.Text,
	}, "\x1f")
}

func (th Theme) terminalSyntaxKeyPart() string {
	h := fnv64aInit
	h = fnv64aWriteByte(h, byte(th.Terminal.ColorDepth()))
	if th.UseTerminalPalette {
		h = fnv64aWriteByte(h, 1)
	} else {
		h = fnv64aWriteByte(h, 0)
	}
	h = fnv64aWriteUint64(h, uint64(th.Terminal.PaletteKnown))
	for _, color := range th.Terminal.Palette {
		h = hashThemeColor(h, color)
	}
	for _, color := range []TerminalColor{
		th.Terminal.Foreground,
		th.Terminal.Background,
		th.Accent,
		th.Muted,
		th.Tool,
		th.Warning,
		th.Error,
	} {
		h = hashThemeColor(h, color)
	}
	for _, value := range []bool{th.Terminal.HasForeground, th.Terminal.HasBackground, th.Terminal.TrueColor, th.Terminal.Light, th.Terminal.SchemeKnown} {
		if value {
			h = fnv64aWriteByte(h, 1)
		} else {
			h = fnv64aWriteByte(h, 0)
		}
	}
	return strconv.FormatUint(h, 16)
}

// extLang maps file extensions to chroma lexer names. Only
// extensions that chroma supports are included.
var extLang = map[string]string{
	"ts":         "typescript",
	"tsx":        "tsx",
	"js":         "javascript",
	"jsx":        "jsx",
	"mjs":        "javascript",
	"cjs":        "javascript",
	"py":         "python",
	"rb":         "ruby",
	"rs":         "rust",
	"go":         "go",
	"java":       "java",
	"kt":         "kotlin",
	"swift":      "swift",
	"c":          "c",
	"h":          "c",
	"cpp":        "cpp",
	"cc":         "cpp",
	"cxx":        "cpp",
	"hpp":        "cpp",
	"cs":         "csharp",
	"php":        "php",
	"sh":         "bash",
	"bash":       "bash",
	"zsh":        "bash",
	"fish":       "fish",
	"ps1":        "powershell",
	"sql":        "sql",
	"html":       "html",
	"htm":        "html",
	"css":        "css",
	"scss":       "scss",
	"sass":       "sass",
	"less":       "less",
	"json":       "json",
	"yaml":       "yaml",
	"yml":        "yaml",
	"toml":       "toml",
	"xml":        "xml",
	"md":         "markdown",
	"markdown":   "markdown",
	"dockerfile": "docker",
	"makefile":   "makefile",
	"lua":        "lua",
	"perl":       "perl",
	"pl":         "perl",
	"proto":      "protobuf",
	"tf":         "terraform",
	"hcl":        "terraform",
	"graphql":    "graphql",
	"gql":        "graphql",
	"vue":        "vue",
	"svelte":     "svelte",
	"r":          "r",
	"jl":         "julia",
	"ex":         "elixir",
	"exs":        "elixir",
	"scala":      "scala",
	"nix":        "nix",
}

var filenameLang = map[string]string{
	"dockerfile":     "docker",
	"makefile":       "makefile",
	"gnumakefile":    "makefile",
	".gitconfig":     "ini",
	".gitattributes": "ini",
	"cargo.toml":     "toml",
	"go.mod":         "go-module",
	"go.sum":         "text",
	"package.json":   "json",
	"tsconfig.json":  "json",
}
