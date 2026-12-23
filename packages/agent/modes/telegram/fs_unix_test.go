//go:build !windows

package telegram

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestSendRejectsNamedPipe(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(server.Close)
	pipe := filepath.Join(t.TempDir(), "pipe")
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- NewClientWithBase("token", server.URL).SendDocument(context.Background(), 1, pipe, "")
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("named pipe was sent")
		}
	case <-time.After(20 * time.Second):
		f, err := os.OpenFile(pipe, os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		_ = f.Close()
		<-done
		t.Fatal("send is still blocked")
	}
}
