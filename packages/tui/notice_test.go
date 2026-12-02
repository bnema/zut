package tui

import (
	"strings"
	"testing"
)

func TestRenderNoticeSplitsExplicitNewlines(t *testing.T) {
	th := Theme{Error: Color256(1)}
	rows := RenderNotice(th, Notice{Kind: NoticeError, Text: "failed to start\n\n  exec: python3\nstderr log: /tmp/ext.log"}, 80)
	want := []string{"  ✖ failed to start", "    ", "      exec: python3", "    stderr log: /tmp/ext.log"}
	if len(rows) != len(want) {
		t.Fatalf("rows = %q, want %d rows", rows, len(want))
	}
	for n, row := range rows {
		if expected := th.FGColor(th.Error, want[n]); row != expected {
			t.Errorf("row %d = %q, want %q", n, row, expected)
		}
	}
}

func TestRenderNoticeWrapsAndCaps(t *testing.T) {
	text := strings.Repeat("provider returned an unexpected payload ", 20)
	for _, cols := range []int{20, 40, 120} {
		rows := RenderNotice(Dark, Notice{Kind: NoticeError, Text: text}, cols)
		if len(rows) != MaxNoticeRows {
			t.Fatalf("cols %d: rows = %d, want cap %d", cols, len(rows), MaxNoticeRows)
		}
		if !strings.HasSuffix(stripANSI(rows[len(rows)-1]), "…") {
			t.Fatalf("cols %d: capped notice must end with an ellipsis: %q", cols, rows)
		}
		for _, row := range rows {
			if strings.ContainsAny(row, "\r\n") || visibleWidth(row) > cols {
				t.Fatalf("cols %d: bad row %q", cols, row)
			}
		}
	}
}

func TestRenderNoticeKindsAndFade(t *testing.T) {
	for _, tc := range []struct {
		n      Notice
		marker string
		color  TerminalColor
	}{
		{Notice{Kind: NoticeOK, Text: "saved"}, "✓ saved", Dark.Tool},
		{Notice{Kind: NoticeError, Text: "boom"}, "✖ boom", Dark.Error},
		{Notice{Kind: NoticeError, Text: "boom", Faded: true}, "✖ boom", Dark.Muted},
	} {
		rows := RenderNotice(Dark, tc.n, 80)
		if want := Dark.FGColor(tc.color, "  "+tc.marker); len(rows) != 1 || rows[0] != want {
			t.Fatalf("notice %+v = %q, want %q", tc.n, rows, want)
		}
	}
	if rows := RenderNotice(Dark, Notice{}, 80); rows != nil {
		t.Fatalf("empty notice rendered %q", rows)
	}
}
