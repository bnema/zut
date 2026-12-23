package telegram

import (
	"fmt"
	"io"
	"os"

	"github.com/bnema/zut/packages/internal/filemode"
)

func defaultOpen(path string) (io.ReadCloser, error) {
	// Opening a pipe blocks the send with no way to cancel it.
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if filemode.Blocks(info.Mode()) {
		return nil, fmt.Errorf("%s is a pipe, socket or device", path)
	}
	return os.Open(path)
}
