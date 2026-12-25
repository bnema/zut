package provider

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestUserModelBaseURL(t *testing.T) {
	snapshot := SnapshotCatalog()
	t.Cleanup(func() { RestoreCatalog(snapshot) })
	SetUserModels([]Model{
		{Provider: "deepseek", ID: "deepseek-v4-pro", ContextWindow: 1000, Source: "user"},
		{Provider: "groq", ID: "own", BaseURL: "http://127.0.0.1:9/v1", Source: "user"},
	})

	require.Equal(t, "http://127.0.0.1:9/v1", UserModelBaseURL("groq", "own"))
	require.Empty(t, UserModelBaseURL("openrouter", "own"))
	require.Empty(t, UserModelBaseURL("groq", "OWN"))
	// The merged model is "user" and has the catalog URL, which is not the user's.
	merged, err := FindModel("deepseek", "deepseek-v4-pro")
	require.NoError(t, err)
	require.Equal(t, "user", merged.Source)
	require.NotEmpty(t, merged.BaseURL)
	require.Empty(t, UserModelBaseURL("deepseek", "deepseek-v4-pro"))
}
