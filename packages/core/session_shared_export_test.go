package core

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/bnema/zut/packages/provider"
	"github.com/stretchr/testify/require"
)

func TestExportLeavesOutSharedContext(t *testing.T) {
	root := t.TempDir()
	sess, err := NewSession(root, "/work", "test", "model", "test")
	require.NoError(t, err)
	// host is internal context that is not a shared block and must survive.
	host := provider.Message{Role: provider.RoleDeveloper, Content: []provider.Content{provider.TextBlock{Text: "time <now>"}},
		Meta: map[string]string{internalContextMarker: "true"}}
	summary := userRow("summary")
	summary.Meta = map[string]string{"compaction": "true"}
	require.NoError(t, sess.AppendMessage(userRow("before")))
	require.NoError(t, sess.AppendMessage(sharedRow("secret one")))
	require.NoError(t, sess.AppendCompaction([]provider.Message{host, sharedRow("secret two"), summary}))
	require.NoError(t, sess.AppendMessage(sharedRow("secret three")))
	require.NoError(t, sess.AppendMessage(userRow("after")))
	require.NoError(t, sess.Close())

	exported, err := ExportSession(sess.Path, filepath.Join(t.TempDir(), "out"))
	require.NoError(t, err)
	imported, err := ImportSession(exported, t.TempDir(), "/elsewhere", "test")
	require.NoError(t, err)
	for _, path := range []string{exported, imported} {
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		require.NotContains(t, string(data), "secret")
		require.Contains(t, string(data), "before", "rows replaced by a compaction are still exported")
	}
	// The older history stays readable.
	for _, path := range []string{sess.Path, exported, imported} {
		history, err := ReadArchivedSessionText(t.Context(), path, ArchivedOptions{})
		require.NoError(t, err)
		require.Len(t, history.Rows, 1, path)
		require.Equal(t, "before", history.Rows[0].Message.Content[0].(provider.TextBlock).Text)
	}
	texts := func(path string) (out []string) {
		snapshot, err := ReadSessionSnapshot(path)
		require.NoError(t, err)
		for _, m := range snapshot.Messages {
			out = append(out, m.Content[0].(provider.TextBlock).Text)
		}
		return out
	}
	require.Equal(t, []string{"time <now>", "summary", "after"}, texts(imported))
	require.Contains(t, texts(sess.Path), "secret three", "the source is untouched")
}
