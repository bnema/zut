package tui

import (
	"fmt"
	"strings"
	"testing"
)

const partialJSONBenchBytes = 1 << 20

func BenchmarkPartialJSONStreaming(b *testing.B) {
	bash := `{"command":"` + strings.Repeat("x", partialJSONBenchBytes) + `"}`
	writePathFirst := `{"path":"/tmp/example.go","content":"` + strings.Repeat("x", partialJSONBenchBytes) + `"}`
	writeContentFirst := `{"content":"` + strings.Repeat("x", partialJSONBenchBytes) + `","path":"/tmp/example.go"}`
	var edit strings.Builder
	edit.WriteString(`{"path":"/tmp/example.go","edits":[`)
	for idx := 0; idx < 100; idx++ {
		if idx > 0 {
			edit.WriteByte(',')
		}
		fmt.Fprintf(&edit, `{"oldText":"old %d","newText":"new %d"}`, idx, idx)
	}
	edit.WriteString(`]}`)

	b.Run("bash_1MiB_without_path", func(b *testing.B) {
		for b.Loop() {
			ExtractPartialStringField(bash, "path")
			ExtractPartialStringField(bash, "file_path")
		}
	})
	b.Run("write_path_first", func(b *testing.B) {
		for b.Loop() {
			ExtractPartialStringField(writePathFirst, "path")
		}
	})
	b.Run("write_content_first", func(b *testing.B) {
		for b.Loop() {
			ExtractPartialStringField(writeContentFirst, "path")
		}
	})
	b.Run("edit_many_edits", func(b *testing.B) {
		raw := edit.String()
		b.ResetTimer()
		for b.Loop() {
			ExtractCurrentEdit(raw)
		}
	})
}
