//go:build linux

package mcp

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// startAsync runs start and delivers its joined failures.
func startAsync(start func() ([]error, error)) <-chan error {
	done := make(chan error, 1)
	go func() {
		failures, _ := start()
		done <- errors.Join(failures...)
	}()
	return done
}

// holdServer locks the server's state, which parks whoever needs it next, and
// returns the unlock. It is also unlocked on cleanup.
func holdServer(t *testing.T, m *Manager) func() {
	t.Helper()
	s := m.servers["fake"]
	s.mu.Lock()
	release := sync.OnceFunc(s.mu.Unlock)
	t.Cleanup(release)
	return release
}

// closeAndCheck closes m from two goroutines and requires that, when either
// call returns, every pid is already reaped.
func closeAndCheck(t *testing.T, m *Manager, pids []int) {
	t.Helper()
	returned := make(chan []int, 2)
	for range 2 {
		go func() {
			_ = m.Close()
			returned <- existingPIDs(pids)
		}()
	}
	for range 2 {
		if left := receive(t, returned, "Close"); len(left) != 0 {
			t.Errorf("server pids %v still exist (alive or unreaped) after Close returned", left)
		}
	}
}

func wantManagerClosed(t *testing.T, err error) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), "manager closed") || errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want the manager-closed error", err)
	}
}

// Close must not return while a synchronous start still has a live process,
// although the caller's context is never cancelled.
func TestManagerCloseReapsForegroundStart(t *testing.T) {
	for _, tc := range []struct {
		name     string
		required bool
		start    func(*Manager) ([]error, error)
	}{
		{"Start", false, func(m *Manager) ([]error, error) { return m.Start(context.Background()) }},
		{"StartBackground required", true, func(m *Manager) ([]error, error) {
			return m.StartBackground(context.Background(), nil)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, events, gate := heldConfig(t)
			cfg.Required = tc.required
			m := newCloseTestManager(t, cfg)
			requiredErr := make(chan error, 1)
			done := startAsync(func() ([]error, error) {
				failures, err := tc.start(m)
				requiredErr <- err
				return failures, err
			})
			// The server is a real subprocess: its readiness is only
			// observable by polling the event file it writes.
			waitEvent(t, events, "init-held")
			closeAndCheck(t, m, heldPIDs(t, gate))
			wantManagerClosed(t, receive(t, done, tc.name))
			if err := receive(t, requiredErr, tc.name); tc.required {
				wantManagerClosed(t, err)
			} else if err != nil {
				t.Errorf("requiredErr = %v for an optional server", err)
			}
		})
	}
}

// The same holds for a lazy reconnect made by a tool call.
func TestManagerCloseReapsToolCallReconnect(t *testing.T) {
	cfg, events, gate := heldConfig(t)
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	m := newCloseTestManager(t, cfg)
	if failures, err := m.Start(t.Context()); err != nil || len(failures) != 0 {
		t.Fatalf("start: failures=%v err=%v", failures, err)
	}
	echo := findTool(t, m, "mcp__fake__echo")
	// Drop the connection and hold the next handshake.
	if err := os.Remove(gate); err != nil {
		t.Fatal(err)
	}
	client := m.servers["fake"].live()
	_, _ = client.CallTool(t.Context(), "exit", []byte(`{}`))
	receive(t, client.Done(), "server exit")

	done := make(chan string, 1)
	go func() {
		res, err := echo.Execute(context.Background(), []byte(`{"text":"hi"}`), nil)
		if err != nil {
			done <- err.Error()
			return
		}
		done <- resultText(res)
	}()
	// Polled for the same reason as above: the event comes from a subprocess.
	eventually(t, "the reconnect to be held", func() bool { return countEvents(events, "init-held") == 2 })
	closeAndCheck(t, m, heldPIDs(t, gate))
	if got := receive(t, done, "tool call"); !strings.Contains(got, "manager closed") {
		t.Errorf("tool result = %q, want the manager-closed error", got)
	}
}

// A Manager waiting on a shared start stops waiting when it is closed; the
// process stays the pool's to reap.
func TestManagerCloseAbortsPooledStartWait(t *testing.T) {
	cfg, events, gate := heldConfig(t)
	pool := NewPool(time.Minute, nil)
	t.Cleanup(func() { _ = pool.Close() })
	m := newCloseTestManager(t, cfg)
	m.SetPool(pool)
	done := startAsync(func() ([]error, error) { return m.Start(context.Background()) })
	waitEvent(t, events, "init-held") // polled: written by the subprocess
	pids := heldPIDs(t, gate)
	closeAndCheck(t, m, nil)
	wantManagerClosed(t, receive(t, done, "Start"))
	for _, pid := range pids {
		if !processAlive(pid) {
			t.Errorf("shared server pid %d was stopped by Manager.Close", pid)
		}
	}
	_ = pool.Close()
	if left := existingPIDs(pids); len(left) != 0 {
		t.Errorf("server pids %v still exist after Pool.Close returned", left)
	}
}

// An attempt that already failed keeps its own error although Close begins
// before the attempt returns.
func TestManagerCloseKeepsEarlierStartError(t *testing.T) {
	for _, tc := range []struct {
		name    string
		timeout float64
		cancel  bool
		want    error
		text    string
	}{
		{"caller cancellation", 30, true, context.Canceled, "context canceled"},
		{"startup timeout", 2, false, context.DeadlineExceeded, "timed out after 2s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, events, gate := heldConfig(t)
			cfg.StartupTimeoutSec = tc.timeout
			m := newCloseTestManager(t, cfg)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := startAsync(func() ([]error, error) { return m.Start(ctx) })
			waitEvent(t, events, "init-held") // polled: written by the subprocess
			pids := heldPIDs(t, gate)
			// Parks the failed attempt before it returns.
			release := holdServer(t, m)
			if tc.cancel {
				cancel()
			} else {
				// The timed out attempt stops its process; only polling
				// can observe that.
				eventually(t, "the startup timeout", func() bool { return len(existingPIDs(pids)) == 0 })
			}
			closed := closeAsync(m)
			receive(t, m.closeCtx.Done(), "Close to begin")
			release()
			err := receive(t, done, "Start")
			if !errors.Is(err, tc.want) || !strings.Contains(err.Error(), tc.text) || strings.Contains(err.Error(), "manager closed") {
				t.Errorf("error = %v, want %q", err, tc.text)
			}
			receive(t, closed, "Close")
		})
	}
}

// The OAuth credential lock has a shorter deadline of its own.
func TestManagerCredentialLockDeadlineHasNoStartupHint(t *testing.T) {
	auth := filepath.Join(t.TempDir(), "mcp-auth.json")
	lock, err := os.OpenFile(auth+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Close() })
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	m := newCloseTestManager(t, ServerConfig{URL: newHTTPFake(false).start(t).URL, StartupTimeoutSec: 30})
	m.SetAuthPath(auth)
	failures, _ := m.Start(t.Context())
	err = errors.Join(failures...)
	if !errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "startupTimeoutSec") {
		t.Errorf("error = %v, want the credential lock deadline without the startup hint", err)
	}
}
