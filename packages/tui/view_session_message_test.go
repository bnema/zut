package tui

import (
	"strings"
	"testing"

	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var sessionTestSender = core.SessionMessageSender{ID: "0123abcd", Title: "Cold start feedback", CWD: "/home/u/projects/zut"}

const sessionTestBody = "feat/cold-start is merged in main (982b547e). interactive.go changed, you can rebase now."

func sessionTestMessage(from core.SessionMessageSender, body string) provider.Message {
	return provider.Message{
		Role:    provider.RoleUser,
		Meta:    core.SessionMessageMeta(from),
		Content: []provider.Content{provider.TextBlock{Text: core.SessionMessageText(from, body)}},
	}
}

func sessionTestRender(v *View, width int) string {
	rows, anchors := v.BuildWithAnchors(width)
	return strings.TrimRight(subagentTestPlain(rows[anchors[len(anchors)-1].Row:]), "\n ")
}

func TestSessionMessageBlockFoldAndExpand(t *testing.T) {
	long := "one\ntwo\n\nfour\nfive"
	header := "  ▌ ⇄ Cold start feedback · zut\n"
	for _, tt := range []struct {
		name, body, folded, expanded string
	}{
		{
			name:     "short body hides nothing",
			body:     sessionTestBody,
			folded:   header + "      │ feat/cold-start is merged in main (982b547e).\n      │ interactive.go changed, you can rebase now.",
			expanded: header + "      │ feat/cold-start is merged in main (982b547e).\n      │ interactive.go changed, you can rebase now.\n      │ session 0123abcd",
		},
		{
			name:     "long body",
			body:     long,
			folded:   header + "      │ one\n      │ two\n      │ ctrl+o: details",
			expanded: header + "      │ one\n      │ two\n      │ \n      │ four\n      │ five\n      │ session 0123abcd",
		},
		{
			name:     "three rows are shown whole",
			body:     "one\ntwo\nthree",
			folded:   header + "      │ one\n      │ two\n      │ three",
			expanded: header + "      │ one\n      │ two\n      │ three\n      │ session 0123abcd",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for _, revision := range []uint64{0, 1} {
				v := &View{Theme: Dark, MessagesRevision: revision, Messages: []provider.Message{sessionTestMessage(sessionTestSender, tt.body)}}
				assert.Equal(t, tt.folded, sessionTestRender(v, 60))
				v.ExpandAll = true
				assert.Equal(t, tt.expanded, sessionTestRender(v, 60))
				v.ExpandAll = false
				assert.Equal(t, tt.folded, sessionTestRender(v, 60))
				v.FullReports = true
				assert.Equal(t, tt.expanded, sessionTestRender(v, 60))
			}
		})
	}
}

func TestSessionMessageHeaderFallsBackToID(t *testing.T) {
	v := &View{Theme: Dark, Messages: []provider.Message{sessionTestMessage(core.SessionMessageSender{ID: "0123abcd"}, "hi")}}
	assert.Equal(t, "  ▌ ⇄ 0123abcd\n      │ hi", sessionTestRender(v, 60))
}

func TestSessionMessageLookalikeWithoutMetadataIsAPrompt(t *testing.T) {
	real := sessionTestMessage(sessionTestSender, "hi")
	pasted := real
	pasted.Meta = nil
	for _, revision := range []uint64{0, 1} {
		v := &View{Theme: Dark, MessagesRevision: revision, Messages: []provider.Message{real}}
		require.NotContains(t, sessionTestRender(v, 120), "message from session")
		// Same text, so a cache keyed on content alone would reuse the block.
		v.Messages = []provider.Message{pasted}
		if revision != 0 {
			v.MessagesRevision++
		}
		out := sessionTestRender(v, 120)
		assert.Contains(t, out, "[message from session 0123abcd")
		assert.NotContains(t, out, "⇄")
	}
}

func TestSessionMessageNeutralisesUntrustedText(t *testing.T) {
	from := core.SessionMessageSender{ID: "id\x1b[2J", Title: "ti\x1b]0;owned\x07tle\nnext", CWD: "/tmp/di\x1b[31mr\r"}
	v := &View{Theme: Dark, ExpandAll: true, Messages: []provider.Message{sessionTestMessage(from, "a\x1b[2Jb\x07\u202e\tc\r\nd\u009b")}}
	rows, _ := v.BuildWithAnchors(60)
	for _, bad := range []string{"\x1b[2J", "\x1b]", "\x07", "\u202e", "\u009b", "\x1b[31m", "\r", "\t"} {
		assert.NotContains(t, strings.Join(rows, "\n"), bad)
	}
	assert.Equal(t, "  ▌ ⇄ title next · dir\n      │ ab      c\n      │ d\n      │ session id", sessionTestRender(v, 60))
}

func TestSessionMessageFitsWidth(t *testing.T) {
	from := core.SessionMessageSender{ID: "0123abcd", Title: strings.Repeat("長い題名🚀", 10), CWD: "/tmp/" + strings.Repeat("深", 30)}
	body := strings.Repeat("漢字🚀", 30) + "\n" + strings.Repeat("x", 200) + "\nplain words that wrap"
	for _, width := range []int{1, 5, 8, 9, 10, 12, 20, 33, 60} {
		for _, full := range []bool{false, true} {
			v := &View{Theme: Dark, ExpandAll: full, Messages: []provider.Message{sessionTestMessage(from, body)}}
			rows, ok := v.renderSessionMessage(v.Messages[0], width)
			require.True(t, ok)
			for _, row := range rows {
				assert.LessOrEqual(t, visibleWidth(row), width, "width %d: %q", width, stripANSI(row))
			}
			if !full && width >= 10 {
				assert.LessOrEqual(t, len(rows), 1+sessionMessageFoldedRows, "width %d", width)
			}
		}
		assert.LessOrEqual(t, visibleWidth(SessionMessageSummary(from, body, width)), width)
	}
}

func TestSessionMessageSurvivesSaveAndResume(t *testing.T) {
	root, cwd := t.TempDir(), t.TempDir()
	s, err := core.NewSession(root, cwd, "provider", "model", "test")
	require.NoError(t, err)
	msg := sessionTestMessage(sessionTestSender, sessionTestBody)
	before := sessionTestRender(&View{Theme: Dark, Messages: []provider.Message{msg}}, 60)
	require.NoError(t, s.AppendMessage(msg))
	require.NoError(t, s.Close())
	resumed, msgs, err := core.OpenSession(s.Path)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, resumed.Close()) })
	after := sessionTestRender(&View{Theme: Dark, Messages: msgs}, 60)
	assert.Equal(t, before, after)
	assert.Contains(t, after, "⇄ Cold start feedback")
}
