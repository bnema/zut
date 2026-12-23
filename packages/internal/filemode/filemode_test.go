package filemode

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReadFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "file")
	require.NoError(t, os.WriteFile(path, []byte("x"), 0o600))
	data, err := ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "x", string(data))

	_, err = ReadFile(filepath.Join(dir, "absent"))
	assert.ErrorIs(t, err, fs.ErrNotExist)

	_, err = ReadFile(os.DevNull)
	assert.EqualError(t, err, os.DevNull+" is a pipe, socket or device")
}

func TestBlocks(t *testing.T) {
	for _, mode := range []fs.FileMode{fs.ModeNamedPipe, fs.ModeSocket, fs.ModeDevice, fs.ModeDevice | fs.ModeCharDevice} {
		assert.True(t, Blocks(mode|0o600), "%s", mode)
	}
	for _, mode := range []fs.FileMode{0, fs.ModeIrregular, fs.ModeDir, fs.ModeSymlink} {
		assert.False(t, Blocks(mode|0o600), "%s", mode)
	}
}
