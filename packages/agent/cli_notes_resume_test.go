package agent

import (
	"slices"
	"testing"

	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
)

// A shortened resume keeps the latest notes block, which holds the cursor.
func TestTrimMessagesForResumeKeepsNotesCursor(t *testing.T) {
	text := []provider.Content{provider.TextBlock{Text: "x"}}
	note := func(cursor string) provider.Message {
		return provider.Message{Role: provider.RoleDeveloper, Content: text,
			Meta: map[string]string{"internal_context": "true", "shared_notes_cursor": cursor}}
	}
	cursors := func(messages []provider.Message) (out []string) {
		for _, m := range messages {
			if core.IsSharedNotesMessage(m) {
				out = append(out, m.Meta["shared_notes_cursor"])
			}
		}
		return out
	}
	old := []provider.Message{note("1"), note("2")}
	tail := slices.Repeat([]provider.Message{{Role: provider.RoleUser, Content: text}}, 100)

	trimmed := trimMessagesForResume(append(slices.Clone(old), tail...), 100)
	if got := cursors(trimmed); !slices.Equal(got, []string{"2"}) || len(trimmed) != 101 {
		t.Fatalf("cursors = %v in %d messages, want the latest block carried", got, len(trimmed))
	}
	// A block in the kept tail is enough.
	recent := append(slices.Clone(old), tail[:99]...)
	if got := cursors(trimMessagesForResume(append(recent, note("3")), 100)); !slices.Equal(got, []string{"3"}) {
		t.Fatalf("cursors = %v, want only the recent block", got)
	}
}
