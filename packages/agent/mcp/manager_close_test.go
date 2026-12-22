package mcp

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func newCloseTestManager(t *testing.T, cfg ServerConfig) *Manager {
	t.Helper()
	m := NewManager(Config{Servers: map[string]ServerConfig{"fake": cfg}}, t.TempDir(), ClientInfo{}, nil)
	// Bounded: if a test leaves a Close stuck, another call would block on it.
	t.Cleanup(func() {
		select {
		case <-closeAsync(m):
		case <-time.After(5 * time.Second):
			t.Error("Close is stuck")
		}
	})
	return m
}

func closeAsync(m *Manager) <-chan struct{} {
	done := make(chan struct{})
	go func() { _ = m.Close(); close(done) }()
	return done
}

func receive[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(10 * time.Second):
		t.Fatal(what + " did not return")
		var zero T
		return zero
	}
}

// A later StartBackground must not detach earlier callbacks from Close, which
// ends their ctx and then waits for them.
func TestManagerCloseEndsContextOfEveryStartBackground(t *testing.T) {
	cfg, _ := fakeStdioConfig(t, nil)
	m := newCloseTestManager(t, cfg)
	entered := make(chan struct{})
	if _, err := m.StartBackground(context.Background(), func(ctx context.Context, _ string, _ time.Duration, _ error) {
		close(entered)
		<-ctx.Done()
	}); err != nil {
		t.Fatal(err)
	}
	receive(t, entered, "onReady")
	if _, err := m.StartBackground(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	receive(t, closeAsync(m), "Close")
}

// A reconnect whose caller gave up before Close reports the caller's error,
// although it only notices once Close has begun.
func TestManagerCloseKeepsCancellationDuringStaleCleanup(t *testing.T) {
	cfg, _ := fakeStdioConfig(t, nil)
	m := newCloseTestManager(t, cfg)
	m.SetStderrWriter(io.Discard)
	if failures, err := m.Start(t.Context()); err != nil || len(failures) != 0 {
		t.Fatalf("start: failures=%v err=%v", failures, err)
	}
	s := m.servers["fake"]
	client := s.live()
	_, _ = client.CallTool(t.Context(), "exit", []byte(`{}`))
	receive(t, client.Done(), "server exit")
	// Closing the stale transport ends by stopping its stderr sink.
	sink := client.t.(*stdioTransport).live
	sink.mu.Lock()
	release := sync.OnceFunc(sink.mu.Unlock)
	t.Cleanup(release)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := m.connect(ctx, s)
		done <- err
	}()
	// Taking the stale client is only observable in the entry's state.
	eventually(t, "the reconnect to take the stale client", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.client == nil
	})
	cancel()
	closed := closeAsync(m)
	receive(t, m.closeCtx.Done(), "Close to begin")
	release()
	if err := receive(t, done, "reconnect"); !errors.Is(err, context.Canceled) || errors.Is(err, errManagerClosed) {
		t.Errorf("error = %v, want the caller's cancellation", err)
	}
	receive(t, closed, "Close")
}

// Only the startup budget running out earns the startupTimeoutSec hint.
func TestManagerStartupTimeoutHint(t *testing.T) {
	for _, tc := range []struct {
		name          string
		budget        float64
		clientTimeout time.Duration
		hint          bool
	}{
		{"startup budget", 0.2, 0, true},
		{"shorter HTTP client timeout", 30, 200 * time.Millisecond, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newHTTPFake(false)
			f.hangInit = true
			cfg := ServerConfig{URL: f.start(t).URL, StartupTimeoutSec: tc.budget}
			m := NewManager(Config{Servers: map[string]ServerConfig{"fake": cfg}}, t.TempDir(), ClientInfo{}, &http.Client{Timeout: tc.clientTimeout})
			t.Cleanup(func() { _ = m.Close() })
			failures, _ := m.Start(t.Context())
			err := errors.Join(failures...)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("error = %v, want a deadline error", err)
			}
			if got := strings.Contains(err.Error(), "raise startupTimeoutSec"); got != tc.hint {
				t.Errorf("error = %v, startup hint = %v, want %v", err, got, tc.hint)
			}
		})
	}
}

// net/http may report a cancelled request with its cancel cause; an HTTP
// handshake aborted by Close must still report the manager-closed error.
func TestManagerCloseAbortsHTTPStart(t *testing.T) {
	f := newHTTPFake(false)
	f.hangInit = true
	f.initHeld = make(chan struct{}, 1)
	m := newCloseTestManager(t, ServerConfig{URL: f.start(t).URL, StartupTimeoutSec: 30})
	done := make(chan error, 1)
	go func() {
		failures, _ := m.Start(context.Background())
		done <- errors.Join(failures...)
	}()
	receive(t, f.initHeld, "initialize")
	receive(t, closeAsync(m), "Close")
	err := receive(t, done, "Start")
	if err == nil || err.Error() != `mcp server "fake": manager closed` || errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want the manager-closed error", err)
	}
}

// An attempt on the pooled path that finds the manager closed also keeps the
// caller's earlier cancellation.
func TestManagerClosedPooledAttemptKeepsCancellation(t *testing.T) {
	cfg, _ := fakeStdioConfig(t, nil)
	m := newCloseTestManager(t, cfg)
	pool := NewPool(0, nil)
	t.Cleanup(func() { _ = pool.Close() })
	receive(t, closeAsync(m), "Close")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := m.connectPooled(ctx, pool, m.servers["fake"]); !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want the caller's cancellation", err)
	}
}

// A Close that arrives while another is waiting for attempts waits for them
// too, but not for the callbacks the first one waits for.
func TestManagerSecondCloseWaitsForAttempts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := NewManager(Config{}, "", ClientInfo{}, nil)
		m.connects.Add(1)
		m.bg.Add(1)
		first := closeAsync(m)
		synctest.Wait()
		second := closeAsync(m)
		synctest.Wait()
		returned := func(done <-chan struct{}) bool {
			select {
			case <-done:
				return true
			default:
				return false
			}
		}
		if returned(first) || returned(second) {
			t.Error("Close returned with an attempt in progress")
		}
		m.connects.Done()
		synctest.Wait()
		if !returned(second) || returned(first) {
			t.Error("want only the second Close to have returned")
		}
		m.bg.Done()
		synctest.Wait()
		if !returned(first) {
			t.Error("first Close did not return")
		}
	})
}
