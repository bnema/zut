//go:build !windows

package lsp

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A server that stops reading for a while is busy, not broken: the caller
// leaves when its context ends and the server survives.
func TestBusyServerOutlivesShortCallerContext(t *testing.T) {
	gate := filepath.Join(t.TempDir(), "gate")
	if err := syscall.Mkfifo(gate, 0o600); err != nil {
		t.Fatal(err)
	}
	m, root, logs := fakeServer(t, map[string]string{"ZUT_FAKE_LSP_GATE": gate}, ManagerOptions{})
	path := filepath.Join(root, "big.go")
	if err := os.WriteFile(path, []byte(strings.Repeat("x", 4<<20)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Request(context.Background(), root, "fake", "test/echo", nil); err != nil {
		t.Fatal(err)
	}
	client := cachedClient(t, m, root)
	if err := client.Notify("test/stall", nil); err != nil {
		t.Fatal(err)
	}
	awaitIdleLog(t, logs, "stalled")

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- m.Open(ctx, root, path) }()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("open error = %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Error("caller still blocked after its context ended")
	}

	release, err := os.OpenFile(gate, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_ = release.Close()
	if t.Failed() {
		<-done
	}
	if _, err := m.Request(context.Background(), root, "fake", "test/echo", nil); err != nil {
		t.Fatal(err)
	}
	if cachedClient(t, m, root) != client {
		t.Fatal("busy server was replaced")
	}
}

// A change whose delivery the caller gave up on may still arrive, so the next
// sync must not trust what it last recorded.
func TestFailedSyncIsResent(t *testing.T) {
	gate := filepath.Join(t.TempDir(), "gate")
	if err := syscall.Mkfifo(gate, 0o600); err != nil {
		t.Fatal(err)
	}
	m, root, logs := fakeServer(t, map[string]string{"ZUT_FAKE_LSP_GATE": gate}, ManagerOptions{})
	path := filepath.Join(root, "a.go")
	open := func(ctx context.Context, text string) error {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return m.Open(ctx, root, path)
	}
	if err := open(context.Background(), "A"); err != nil {
		t.Fatal(err)
	}
	if err := cachedClient(t, m, root).Notify("test/stall", nil); err != nil {
		t.Fatal(err)
	}
	awaitIdleLog(t, logs, "stalled")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := open(ctx, strings.Repeat("B", 4<<20)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("open error = %v", err)
	}
	release, err := os.OpenFile(gate, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_ = release.Close()
	if err := open(context.Background(), "A"); err != nil {
		t.Fatal(err)
	}
	raw, err := m.Request(context.Background(), root, "fake", "test/text", nil)
	if err != nil {
		t.Fatal(err)
	}
	var texts map[string]string
	if err := json.Unmarshal(raw, &texts); err != nil {
		t.Fatal(err)
	}
	for _, text := range texts {
		if text != "A" {
			t.Fatalf("server has %d bytes of %q, want A", len(text), text[:1])
		}
	}
	if len(texts) != 1 {
		t.Fatalf("documents = %d", len(texts))
	}
}

func TestSyncWaitsForItsTurnWithinItsContext(t *testing.T) {
	m, root, _ := fakeServer(t, map[string]string{}, ManagerOptions{})
	path := filepath.Join(root, "a.go")
	if err := os.WriteFile(path, []byte("A"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Request(context.Background(), root, "fake", "test/echo", nil); err != nil {
		t.Fatal(err)
	}
	client := cachedClient(t, m, root)
	client.syncing <- struct{}{} // another sync is in progress
	defer func() { <-client.syncing }()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := m.Open(ctx, root, path); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("open error = %v", err)
	}
}

func TestWriteToStalledServerIsBounded(t *testing.T) {
	client, err := NewClientWithOptions(ServerConfig{ID: "stalled", Command: "sleep", Args: []string{"60"}}, t.TempDir(), ClientOptions{WriteTimeout: 200 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	done := make(chan error, 1)
	go func() { done <- client.DidOpen(t.Context(), os.DevNull, "go", strings.Repeat("x", 4<<20)) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("write to a server that reads nothing succeeded")
		}
	case <-time.After(20 * time.Second):
		client.guard.Terminate(true)
		<-done
		t.Fatal("write is still blocked")
	}
}
