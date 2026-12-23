package lsp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// fakeServer configures the fake LSP server with extra environment variables.
func fakeServer(t *testing.T, env map[string]string, options ManagerOptions) (*Manager, string, <-chan string) {
	t.Helper()
	t.Setenv("ZUT_HOME", t.TempDir())
	root := t.TempDir()
	env["ZUT_FAKE_LSP"] = "1"
	raw, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	config := `{"autoDetect":false,"servers":{"fake":{"command":` + strconv.Quote(os.Args[0]) + `,"args":["-test.run=^TestFakeLSPProcess$"],"env":` + string(raw) + `}}}`
	if err := os.WriteFile(filepath.Join(root, "lsp.json"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	logs := make(chan string, 10)
	options.OnLog = func(_, message string) { logs <- message }
	m := NewManagerWithOptions(options)
	t.Cleanup(func() { _ = m.Close() })
	return m, root, logs
}

func cachedClient(t *testing.T, m *Manager, root string) *Client {
	t.Helper()
	ws, err := m.workspace(root)
	if err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return ws.clients["fake"]
}

func TestDeadServerIsReplacedAndDocumentsResent(t *testing.T) {
	for _, how := range []string{"exits", "killed"} {
		t.Run(how, func(t *testing.T) {
			m, root, _ := fakeServer(t, map[string]string{}, ManagerOptions{})
			path := filepath.Join(root, "a.go")
			if err := os.WriteFile(path, []byte("package a\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := m.Open(context.Background(), root, path); err != nil {
				t.Fatal(err)
			}
			client := cachedClient(t, m, root)
			if how == "exits" {
				if err := client.Notify("test/exit", nil); err != nil {
					t.Fatal(err)
				}
			} else {
				client.guard.Terminate(true)
			}
			<-client.done
			statuses, err := m.Status(root, "")
			if err != nil {
				t.Fatal(err)
			}
			if statuses[0].State != "stopped" || statuses[0].Error == "" {
				t.Fatalf("status of a dead server = %q %q", statuses[0].State, statuses[0].Error)
			}
			raw, err := m.Request(context.Background(), root, "fake", "test/opened", nil)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(raw), "a.go") {
				t.Fatalf("documents on the new server = %s", raw)
			}
			if cachedClient(t, m, root) == client {
				t.Fatal("dead client still cached")
			}
		})
	}
}

func TestIdleShutdownClearsEarlyDeathsAfterALongRun(t *testing.T) {
	for _, ran := range []time.Duration{earlyDeath - time.Second, earlyDeath} {
		t.Run(ran.String(), func(t *testing.T) {
			m, root, _ := fakeServer(t, map[string]string{}, ManagerOptions{})
			if _, err := m.Request(context.Background(), root, "fake", "test/echo", nil); err != nil {
				t.Fatal(err)
			}
			ws, err := m.workspace(root)
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now().Add(time.Hour)
			m.mu.Lock()
			ws.crashes["fake"] = maxEarlyDeaths - 1
			ws.started["fake"] = now.Add(-ran)
			m.mu.Unlock()
			m.sweepIdle(now)
			want := 0
			if ran < earlyDeath {
				want = maxEarlyDeaths - 1
			}
			m.mu.Lock()
			defer m.mu.Unlock()
			if ws.clients["fake"] != nil || ws.crashes["fake"] != want {
				t.Fatalf("client = %v, crashes = %d, want %d", ws.clients["fake"], ws.crashes["fake"], want)
			}
		})
	}
}

func serverState(t *testing.T, m *Manager, root string) string {
	t.Helper()
	statuses, err := m.Status(root, "")
	if err != nil {
		t.Fatal(err)
	}
	return statuses[0].State
}

func TestServerFailingToInitializeStopsBeingRestarted(t *testing.T) {
	for name, test := range map[string]struct {
		env     map[string]string
		timeout time.Duration
	}{
		"exits":     {env: map[string]string{"ZUT_FAKE_LSP_EXIT_ON_INIT": "1"}},
		"times out": {env: map[string]string{"ZUT_FAKE_LSP_HANG_INITIALIZE": "1"}, timeout: 100 * time.Millisecond},
	} {
		t.Run(name, func(t *testing.T) {
			m, root, _ := fakeServer(t, test.env, ManagerOptions{RequestTimeout: test.timeout})
			var last error
			for attempt := range maxEarlyDeaths + 1 {
				_, last = m.Request(context.Background(), root, "fake", "test/echo", nil)
				if last == nil {
					t.Fatal("request succeeded")
				}
				if got := strings.Contains(last.Error(), "lsp reload"); got != (attempt == maxEarlyDeaths) {
					t.Fatalf("attempt %d error = %v", attempt, last)
				}
				if state := serverState(t, m, root); state != "error" {
					t.Fatalf("state = %q", state)
				}
			}
		})
	}
}

// Leaving early says nothing about the server.
func TestCallerEndingStartupDoesNotCount(t *testing.T) {
	m, root, logs := fakeServer(t, map[string]string{"ZUT_FAKE_LSP_HANG_INITIALIZE": "1"}, ManagerOptions{})
	for _, end := range []string{"cancel", "deadline", "cancel", "deadline"} {
		ctx, cancel := context.WithCancel(context.Background())
		if end == "deadline" {
			ctx, cancel = context.WithTimeout(context.Background(), 100*time.Millisecond)
		}
		result := make(chan error, 1)
		go func() {
			_, err := m.Request(ctx, root, "fake", "test/echo", nil)
			result <- err
		}()
		if end == "cancel" {
			awaitIdleLog(t, logs, "initializing")
			cancel()
		}
		err := <-result
		cancel()
		if err == nil || strings.Contains(err.Error(), "lsp reload") {
			t.Fatalf("%s: error = %v", end, err)
		}
		if state := serverState(t, m, root); state != "stopped" {
			t.Fatalf("%s: state = %q", end, state)
		}
		// A deadline may or may not have let the server announce itself.
		for len(logs) > 0 {
			<-logs
		}
	}
}

func TestUnresolvableServerIsMissing(t *testing.T) {
	m, root, _ := fakeServer(t, map[string]string{}, ManagerOptions{})
	config := `{"autoDetect":false,"servers":{"fake":{"command":"zut-no-such-server"}}}`
	if err := os.WriteFile(filepath.Join(root, "lsp.json"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	for range maxEarlyDeaths + 1 {
		_, err := m.Request(context.Background(), root, "fake", "test/echo", nil)
		if err == nil || strings.Contains(err.Error(), "lsp reload") {
			t.Fatalf("error = %v", err)
		}
		if state := serverState(t, m, root); state != "missing" {
			t.Fatalf("state = %q", state)
		}
	}
}

func TestMalformedMessageIsLoggedNotKeptAsStopReason(t *testing.T) {
	m, root, logs := fakeServer(t, map[string]string{}, ManagerOptions{})
	if _, err := m.Request(context.Background(), root, "fake", "test/echo", nil); err != nil {
		t.Fatal(err)
	}
	client := cachedClient(t, m, root)
	if err := client.Notify("test/garbage", nil); err != nil {
		t.Fatal(err)
	}
	// The reply proves the reader got past the malformed message.
	if _, err := client.Request(context.Background(), "test/echo", nil); err != nil {
		t.Fatal(err)
	}
	select {
	case message := <-logs:
		if !strings.Contains(message, "decode LSP message") {
			t.Errorf("log = %q", message)
		}
	default:
		t.Error("malformed message was not logged")
	}
	if err := client.Notify("test/exit", nil); err != nil {
		t.Fatal(err)
	}
	<-client.done
	if reason := client.processError().Error(); strings.Contains(reason, "decode") {
		t.Errorf("stop reason = %q", reason)
	}
}

func TestServerDyingAtOnceStopsBeingRestarted(t *testing.T) {
	starts := filepath.Join(t.TempDir(), "starts")
	m, root, _ := fakeServer(t, map[string]string{"ZUT_FAKE_LSP_EXIT_AFTER_INIT": "1", "ZUT_FAKE_LSP_STARTS": starts}, ManagerOptions{})
	var last error
	for range 6 {
		_, last = m.Request(context.Background(), root, "fake", "test/echo", nil)
		if client := cachedClient(t, m, root); client != nil {
			<-client.done
		}
	}
	if last == nil || !strings.Contains(last.Error(), "lsp reload") {
		t.Fatalf("error = %v", last)
	}
	raw, err := os.ReadFile(starts)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(raw), "start"); got != 3 {
		t.Fatalf("server started %d times, want 3", got)
	}
}
