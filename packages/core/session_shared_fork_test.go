package core

import (
	"context"
	"testing"

	"github.com/bnema/zut/packages/provider"
	"github.com/stretchr/testify/require"
)

func sharedRow(text string) provider.Message {
	return provider.Message{Role: provider.RoleDeveloper, Content: []provider.Content{provider.TextBlock{Text: text}},
		Meta: map[string]string{internalContextMarker: "true", sharedContextKeyMeta: "k"}}
}

func userRow(text string) provider.Message {
	return provider.Message{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: text}}}
}

func TestBranchWithoutSharedContext(t *testing.T) {
	root := t.TempDir()
	parent, err := NewSession(root, "/work", "test", "model", "test")
	require.NoError(t, err)
	for _, m := range []provider.Message{userRow("one"), sharedRow("block"), userRow("two"), userRow("three")} {
		require.NoError(t, parent.AppendMessage(m))
	}
	require.NoError(t, parent.Close())

	branch := func(ctx context.Context) (texts []string, forkPoint int) {
		path, err := BranchSessionChecked(ctx, parent.Path, root, "/work", "test", 3, false, nil, nil)
		require.NoError(t, err)
		snapshot, err := ReadSessionSnapshot(path)
		require.NoError(t, err)
		for _, m := range snapshot.Messages {
			texts = append(texts, m.Content[0].(provider.TextBlock).Text)
		}
		return texts, snapshot.Meta.ForkPoint
	}
	texts, forkPoint := branch(t.Context())
	require.Equal(t, []string{"one", "block", "two"}, texts)
	require.Equal(t, 3, forkPoint)
	texts, forkPoint = branch(WithoutSharedContext(t.Context()))
	require.Equal(t, []string{"one", "two"}, texts, "the cut still counts the parent's messages")
	require.Equal(t, 2, forkPoint)
}
