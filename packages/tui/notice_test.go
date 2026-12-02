package tui

import (
	"strings"
	"testing"
)

func TestLayoutNoticeSplitsExplicitNewlines(t *testing.T) {
	th := Theme{Error: Color256(1)}
	for _, cols := range []int{80, 20} {
		rows, overflow := LayoutNotice(th, Notice{Kind: NoticeError, Text: "failed to start\n\n  exec: python3\nstderr log: /tmp/ext.log"}, cols)
		if overflow && cols == 80 {
			t.Fatalf("cols %d: four rows must fit without overflow", cols)
		}
		for _, row := range rows {
			if !strings.HasPrefix(row, "\x1b[38;5;1m") || strings.ContainsAny(row, "\r\n") || visibleWidth(row) > cols {
				t.Fatalf("cols %d: bad row %q", cols, row)
			}
		}
		if cols == 80 {
			want := []string{"  ✖ failed to start", "    ", "      exec: python3", "    stderr log: /tmp/ext.log"}
			if got := plainRows(rows); strings.Join(got, "|") != strings.Join(want, "|") {
				t.Fatalf("rows = %q, want %q", got, want)
			}
		}
	}
}

func TestLayoutNoticeCapsAtFourRows(t *testing.T) {
	exact := "one\ntwo\nthree\nfour"
	rows, overflow := LayoutNotice(Dark, Notice{Kind: NoticeError, Text: exact}, 40)
	if len(rows) != 4 || overflow || strings.Contains(stripANSI(rows[3]), "…") {
		t.Fatalf("exactly four rows must show in full: %q overflow=%t", plainRows(rows), overflow)
	}
	text := strings.Repeat("provider returned an unexpected payload ", 20)
	for _, cols := range []int{10, 20, 40, 120} {
		rows, overflow := LayoutNotice(Dark, Notice{Kind: NoticeError, Text: text}, cols)
		if len(rows) != 4 || !overflow {
			t.Fatalf("cols %d: rows = %d overflow=%t, want 4 capped rows", cols, len(rows), overflow)
		}
		if !strings.HasSuffix(stripANSI(rows[3]), "…") {
			t.Fatalf("cols %d: capped notice must end with an ellipsis: %q", cols, plainRows(rows))
		}
		for _, row := range rows {
			if visibleWidth(row) > cols {
				t.Fatalf("cols %d: row overflows: %q", cols, stripANSI(row))
			}
		}
	}
}

func TestLayoutNoticeNeverDropsTextSilently(t *testing.T) {
	// A single unbroken token wider than the terminal must either show in
	// full or report overflow so the caller keeps the full text elsewhere.
	rows, overflow := LayoutNotice(Dark, Notice{Kind: NoticeError, Text: "abcdefghijkl"}, 10)
	shown := strings.ReplaceAll(strings.Join(plainRows(rows), ""), " ", "")
	if !overflow && !strings.Contains(shown, "abcdefghijkl") {
		t.Fatalf("text lost without overflow: %q", plainRows(rows))
	}
}

func TestLayoutNoticeKindsAndFade(t *testing.T) {
	for _, tc := range []struct {
		n      Notice
		marker string
		color  TerminalColor
	}{
		{Notice{Kind: NoticeOK, Text: "saved"}, "✓ saved", Dark.Tool},
		{Notice{Kind: NoticeError, Text: "boom"}, "✖ boom", Dark.Error},
		{Notice{Kind: NoticeError, Text: "boom", Faded: true}, "✖ boom", Dark.Muted},
	} {
		rows, _ := LayoutNotice(Dark, tc.n, 80)
		if want := Dark.FGColor(tc.color, "  "+tc.marker); len(rows) != 1 || rows[0] != want {
			t.Fatalf("notice %+v = %q, want %q", tc.n, rows, want)
		}
	}
	if rows, _ := LayoutNotice(Dark, Notice{}, 80); rows != nil {
		t.Fatalf("empty notice rendered %q", rows)
	}
}

func TestErrorRowsKeepsEveryLine(t *testing.T) {
	text := strings.Repeat("word ", 60) + "END"
	rows := ErrorRows(Dark, text, 30)
	if len(rows) <= MaxNoticeRows || !strings.Contains(stripANSI(rows[len(rows)-1]), "END") {
		t.Fatalf("full error rows = %q", plainRows(rows))
	}
	for _, row := range rows {
		if visibleWidth(row) > 30 {
			t.Fatalf("row overflows: %q", stripANSI(row))
		}
	}
}

func TestNoticeRowsFitNarrowTerminals(t *testing.T) {
	for _, cols := range []int{1, 2, 3, 4} {
		full := ErrorRows(Dark, "日本", cols)
		if got := strings.Join(plainRows(full), ""); !strings.Contains(got, "日") && cols >= 2 {
			t.Fatalf("cols %d: full error lost its text: %q", cols, plainRows(full))
		}
		capped, _ := LayoutNotice(Dark, Notice{Kind: NoticeError, Text: strings.Repeat("日本 ", 40)}, cols)
		for _, row := range append(full, capped...) {
			if visibleWidth(row) > cols {
				t.Fatalf("cols %d: row overflows: %q", cols, stripANSI(row))
			}
		}
	}
}
