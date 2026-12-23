//go:build !windows

package lsp

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestOpenRejectsNamedPipe(t *testing.T) {
	dir := t.TempDir()
	pipe := mkfifo(t, dir)
	manager := NewManager()
	t.Cleanup(func() { _ = manager.Close() })
	done := make(chan error, 1)
	go func() {
		manager.RequestAll(t.Context(), dir, pipe, "textDocument/hover", nil)
		done <- manager.Open(t.Context(), dir, pipe)
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("named pipe was opened")
		}
	case <-time.After(20 * time.Second):
		f, err := os.OpenFile(pipe, os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		_ = f.Close()
		<-done
		t.Fatal("open is still blocked")
	}
}

func TestConfigRejectsNamedPipe(t *testing.T) {
	pipe := mkfifo(t, t.TempDir())
	done := make(chan error, 1)
	go func() {
		_, _, _, err := readConfigFile(pipe)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("named pipe was read")
		}
	case <-time.After(20 * time.Second):
		f, err := os.OpenFile(pipe, os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		_ = f.Close()
		<-done
		t.Fatal("read is still blocked")
	}
}

func mkfifo(t *testing.T, dir string) string {
	t.Helper()
	pipe := filepath.Join(dir, "pipe")
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Fatal(err)
	}
	return pipe
}
