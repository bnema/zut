package tui

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/bnema/zut/packages/provider"
)

var sgrRE = regexp.MustCompile("\x1b\\[[0-9;]*m")

// styleAt returns the foreground and attribute sequences in effect where want
// starts in row.
func styleAt(t *testing.T, row, want string) string {
	t.Helper()
	plain, active := "", []string(nil)
	var styles []string
	last := 0
	add := func(text string) {
		for range len(text) {
			styles = append(styles, strings.Join(active, ""))
		}
		plain += text
	}
	for _, loc := range sgrRE.FindAllStringIndex(row, -1) {
		add(row[last:loc[0]])
		switch seq := row[loc[0]:loc[1]]; {
		case seq == reset || seq == "\x1b[m":
			active = nil
		case !strings.HasPrefix(seq, "\x1b[48"):
			active = append(active, seq)
		}
		last = loc[1]
	}
	add(row[last:])
	at := strings.Index(plain, want)
	if at < 0 {
		t.Fatalf("%q not in %q", want, plain)
	}
	return styles[at]
}

// tokenStyle is the style of want when src is highlighted on its own.
func tokenStyle(t *testing.T, lang, src, want string) string {
	t.Helper()
	return styleAt(t, Dark.HighlightCode(src, lang)[0], want)
}

func rowWith(t *testing.T, rows []string, want string) string {
	t.Helper()
	for _, row := range rows {
		if strings.Contains(stripANSI(row), want) {
			return row
		}
	}
	t.Fatalf("no row with %q in %q", want, diffRows(rows))
	return ""
}

func freshHighlightCache(t *testing.T) {
	t.Helper()
	previous := highlightCache
	highlightCache = &highlightResultCache{max: 512}
	t.Cleanup(func() { highlightCache = previous })
}

func TestDiffHighlightKeepsStateAcrossRows(t *testing.T) {
	v := &View{Theme: Dark}
	comment := tokenStyle(t, "go", "// words", "words")
	str := tokenStyle(t, "go", "x := `words`", "words")
	for _, tc := range []struct {
		name, diff, style string
		words             []string
	}{
		{"comment", "@@ -1,3 +1,3 @@\n /*\n-old words\n+new words\n still words */\n", comment, []string{"old words", "new words", "still words"}},
		{"raw string", "@@ -1,3 +1,3 @@\n x := `\n-old words\n+new words\n still words`\n", str, []string{"old words", "new words", "still words"}},
		{"blank edges", "@@ -1,6 +1,6 @@\n \n /*\n-old words\n+new words\n */\n \n \n", comment, []string{"old words", "new words"}},
		{"note inside", "@@ -1,3 +1,3 @@\n /*\n-old words */\n\\ No newline at end of file\n+new words */\n", comment, []string{"old words", "new words"}},
		{"cut hunk", "@@ -1,9 +1,9 @@\n /*\n-old words */\n+new words */\n... [truncated at 9 bytes]", comment, []string{"old words", "new words"}},
		{"legacy", " /*\n-old words */\n+new words */\n...\n-x\n", comment, []string{"old words", "new words"}},
	} {
		rows := v.renderUnifiedDiff(tc.diff, 80, "a.go")
		for _, words := range tc.words {
			if got := styleAt(t, rowWith(t, rows, words), words); got != tc.style {
				t.Errorf("%s: %q styled %q, want %q", tc.name, words, got, tc.style)
			}
		}
	}
}

func TestDiffHighlightUsesEachSideOwnState(t *testing.T) {
	v := &View{Theme: Dark}
	rows := v.renderUnifiedDiff("@@ -1,3 +1,3 @@\n-x := 1 /*\n-return 2\n+x := 1\n+return 2\n */\n", 80, "a.go")
	comment := tokenStyle(t, "go", "// return", "return")
	keyword := tokenStyle(t, "go", "return 2", "return")
	if comment == keyword {
		t.Fatal("test needs distinct styles")
	}
	if got := styleAt(t, rows[1], "return"); got != comment {
		t.Errorf("deleted row styled %q, want comment %q", got, comment)
	}
	if got := styleAt(t, rows[3], "return"); got != keyword {
		t.Errorf("added row styled %q, want keyword %q", got, keyword)
	}
}

func TestDiffHighlightPerFileLanguage(t *testing.T) {
	v := &View{Theme: Dark}
	diff := "--- a/a.go\n+++ b/a.go\n@@ -1 +1,3 @@\n+/*\n+go words\n+*/\n--- a/b.py\n+++ b/b.py\n@@ -1 +1,3 @@\n+s = \"\"\"\n+py words\n+\"\"\"\n"
	for _, rows := range [][]string{
		v.renderUnifiedDiff(diff, 80, ""),
		v.renderToolText("applied:\n"+diff, 80, Dark.ToolOut, "", 1),
	} {
		if got, want := styleAt(t, rowWith(t, rows, "go words"), "go words"), tokenStyle(t, "go", "// go", "go"); got != want {
			t.Errorf("go row styled %q, want %q", got, want)
		}
		if got, want := styleAt(t, rowWith(t, rows, "py words"), "py words"), tokenStyle(t, "python", `s = """py"""`, "py"); got != want {
			t.Errorf("python row styled %q, want %q", got, want)
		}
	}
}

func TestDiffHighlightCachesTwoBlocksPerHunk(t *testing.T) {
	freshHighlightCache(t)
	v := &View{Theme: Dark}
	diff := largeGoDiff() + "@@ -3000 +3000 @@\n-a\n+b\n@@ -4000,0 +4000 @@\n+only added\n"
	v.renderUnifiedDiff(diff, 100, "a.go")
	if got := len(highlightCache.data); got != 5 {
		t.Fatalf("cache entries = %d, want 5", got)
	}
	// Neither a repeat nor another width highlights anything again.
	v.renderUnifiedDiff(diff, 100, "a.go")
	v.renderUnifiedDiff(diff, 40, "a.go")
	if got := len(highlightCache.data); got != 5 {
		t.Fatalf("cache entries after rerender = %d", got)
	}
}

// An unchanged finished diff is served from the rendered rows: the frame does
// not reach the highlighter at all.
func TestUnchangedDiffFrameDoesNotHighlight(t *testing.T) {
	freshHighlightCache(t)
	diff := "@@ -1 +1 @@\n-a := 1\n+a := 2\n"
	view := &View{Theme: Dark, ExpandAll: true, MessagesRevision: 1, Messages: []provider.Message{
		{Role: provider.RoleAssistant, Content: []provider.Content{provider.ToolCallBlock{ID: "e", Name: "edit", Arguments: []byte(`{"path":"a.go"}`)}}},
		{Role: provider.RoleTool, Content: []provider.Content{provider.ToolResultBlock{CallID: "e", Content: []provider.Content{provider.TextBlock{Text: diff}}}}},
	}}
	live := ToolCallView{ID: "live", Name: "edit", RawJSONBuf: `{"path":"a.go"}`, Result: diff, Done: true}
	view.ToolCalls = []ToolCallView{live} // Build drops rows of unknown calls.
	first, firstLive := view.Build(80), view.RenderToolCall(live, 80)
	if len(highlightCache.data) == 0 {
		t.Fatal("first frame did not highlight")
	}
	highlightCache = &highlightResultCache{max: 512}
	if !slices.Equal(view.Build(80), first) || !slices.Equal(view.RenderToolCall(live, 80), firstLive) {
		t.Fatal("frame changed")
	}
	if got := len(highlightCache.data); got != 0 {
		t.Fatalf("unchanged frame highlighted %d blocks", got)
	}
}

func TestDiffHighlightWrapsInsideTokens(t *testing.T) {
	v := &View{Theme: Dark}
	const code = "\ts := \"界界界界 abcdefghijklmnopqrstuvwxyz\x1b[31m0123456789\""
	rows := v.renderUnifiedDiff("@@ -1 +1 @@\n+"+code+"\n", 24, "a.go")
	if len(rows) < 3 {
		t.Fatalf("not wrapped: %q", diffRows(rows))
	}
	str := tokenStyle(t, "go", `x := "a"`, `a`)
	want := wrapCodeLine(sanitizeLine(code, codeTabStop), 24-4-7)
	for i, row := range rows {
		// The gutter is 4 cells of indent plus 7 of number and sign.
		if got := strings.TrimRight(stripANSI(row)[11:], " "); got != strings.TrimRight(want[i], " ") {
			t.Fatalf("row %d = %q, want %q", i, got, want[i])
		}
		if visibleWidth(row) > 24 || !strings.HasSuffix(row, reset) {
			t.Fatalf("row %d is open or too wide: %q", i, row)
		}
		if i > 0 {
			if got := styleAt(t, row, want[i][:1]); got != str {
				t.Fatalf("row %d styled %q, want %q", i, got, str)
			}
			if got := styleAt(t, row, "     "); got == str {
				t.Fatalf("style leaked into the gutter: %q", row)
			}
		}
	}
}

func TestDiffHighlightFallsBackToPlain(t *testing.T) {
	v := &View{Theme: Dark}
	var big strings.Builder
	big.WriteString("@@ -0,0 +1,10001 @@\n")
	for i := range addedFileHighlightMaxLines + 1 {
		fmt.Fprintf(&big, "+return %d\n", i)
	}
	for name, rows := range map[string][]string{
		"oversized hunk":   v.renderUnifiedDiff(big.String(), 80, "a.go"),
		"unknown language": v.renderUnifiedDiff("@@ -0,0 +1 @@\n+return 0\n", 80, "a.unknown"),
	} {
		if got := styleAt(t, rows[0], "return"); got != styleAt(t, Dark.FGColor(Dark.Tool, "return"), "return") {
			t.Errorf("%s: styled %q", name, got)
		}
	}
}
