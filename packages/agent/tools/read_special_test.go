package tools

import (
	"context"
	"encoding/json"
	"os"
	"testing"

	"github.com/bnema/zut/packages/provider"
	"github.com/stretchr/testify/require"
)

func TestReadNullDeviceIsEmpty(t *testing.T) {
	args, err := json.Marshal(map[string]string{"path": os.DevNull})
	require.NoError(t, err)
	result, err := (&ReadTool{CWD: t.TempDir()}).Execute(context.Background(), args, nil)
	require.NoError(t, err)
	require.Empty(t, result.Content[0].(provider.TextBlock).Text)
}
