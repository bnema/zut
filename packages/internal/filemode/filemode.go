// Package filemode classifies files by how opening them behaves.
package filemode

import (
	"fmt"
	"io/fs"
	"os"
)

// Blocks reports whether opening or reading a file of this mode can block with
// no way to cancel: a pipe, socket or device. Other irregular files, such as
// Windows cloud placeholders, are read like regular ones.
func Blocks(mode fs.FileMode) bool {
	return mode&(fs.ModeNamedPipe|fs.ModeSocket|fs.ModeDevice|fs.ModeCharDevice) != 0
}

// ReadFile is os.ReadFile refusing files whose mode Blocks: opening a pipe
// would block past any cancellation.
func ReadFile(path string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if Blocks(info.Mode()) {
		return nil, fmt.Errorf("%s is a pipe, socket or device", path)
	}
	return os.ReadFile(path)
}
