package tui

import (
	"bytes"
	"image"
	"image/png"
	"slices"
	"strings"
	"testing"

	"github.com/bnema/zut/packages/provider"
)

func TestFinishedImageRowsCarryNoWidthHint(t *testing.T) {
	t.Setenv("ZUT_CELL_ASPECT", "")
	var encoded bytes.Buffer
	// 60x24 pixels at 60 cells and a 2:1 cell ratio spans 12 rows.
	if err := png.Encode(&encoded, image.NewRGBA(image.Rect(0, 0, 60, 24))); err != nil {
		t.Fatal(err)
	}
	block := provider.ImageBlock{MimeType: "image/png", Data: encoded.Bytes()}

	for _, tc := range []struct {
		name   string
		proto  ImageProtocol
		escape string
	}{
		{"kitty", ImageProtocolKitty, "\x1b_G"},
		{"iterm2", ImageProtocolITerm2, "\x1b]1337;File="},
		{"text", ImageProtocolNone, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			view := &View{Theme: Dark, ImageProto: tc.proto}
			rows := trimFinishedToolRows(view.renderFinishedTool(finishedToolInput{
				name: "read", label: "read", content: []provider.Content{block},
			}, 80))
			if joined := strings.Join(rows, "\n"); strings.Contains(joined, "\x1e") {
				t.Fatalf("rendered rows contain a width hint: %q", rows)
			}
			caption := slices.IndexFunc(rows, func(row string) bool {
				return strings.Contains(row, "image - image/png")
			})
			if caption != len(rows)-1 {
				t.Fatalf("caption is not the last row: %q", rows)
			}
			if tc.escape == "" {
				if len(rows) != 2 {
					t.Fatalf("text fallback rows = %d, want header and caption: %q", len(rows), rows)
				}
				return
			}
			// Header, escape row, 11 reserved rows, gap row, caption.
			if len(rows) != 15 || !strings.Contains(rows[1], tc.escape) {
				t.Fatalf("image footprint changed: %d rows: %q", len(rows), rows)
			}
			for _, row := range rows[2:caption] {
				if !isBlankRow(row) {
					t.Fatalf("footprint row is not blank: %q", row)
				}
			}
		})
	}
}
