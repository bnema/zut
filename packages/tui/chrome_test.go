package tui

import (
	"reflect"
	"strings"
	"testing"
)

func TestChromeRowAlignsAndWraps(t *testing.T) {
	row := ChromeRow{Left: []ChromeGroup{{"left"}, {"a", "b"}}, Right: []ChromeGroup{{"r1"}, {"r2"}}}
	if got := plainRows(row.Render(Dark, 30)); len(got) != 1 || got[0] != "  left · a b"+strings.Repeat(" ", 11)+"r1 · r2" {
		t.Fatalf("aligned row = %q", got)
	}
	got := plainRows(row.Render(Dark, 12))
	want := []string{"  left · a b", "  r1 · r2"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("wrapped row = %q, want %q", got, want)
	}
	if got := (ChromeRow{Left: []ChromeGroup{{""}}, Right: []ChromeGroup{nil}}).Render(Dark, 40); got != nil {
		t.Fatalf("empty row rendered %q", got)
	}
}

func TestComposeChromeSpacing(t *testing.T) {
	c := Chrome{Above: []string{"above"}, Input: []string{"> in"}, Attached: []string{"resident"}, Below: []string{"session"}}
	for _, tc := range []struct {
		style string
		rows  []string
		start int
	}{
		{InputStylePlain, []string{"", "above", "", "> in", "resident", "", "session"}, 3},
		{InputStyleBlock, []string{"", "above", "", "> in", "resident", "", "session"}, 3},
		{InputStyleLines, []string{"", "above", "> in", "resident", "session"}, 2},
	} {
		c.InputStyle = tc.style
		rows, start := ComposeChrome(c)
		if !reflect.DeepEqual(rows, tc.rows) || start != tc.start {
			t.Fatalf("%s: rows = %q start %d, want %q start %d", tc.style, rows, start, tc.rows, tc.start)
		}
	}
	rows, start := ComposeChrome(Chrome{Overlays: []string{"", "popup"}, Input: []string{"> in"}})
	if want := []string{"", "popup", "", "> in"}; !reflect.DeepEqual(rows, want) || start != 3 {
		t.Fatalf("bare input: rows = %q start %d", rows, start)
	}
}
