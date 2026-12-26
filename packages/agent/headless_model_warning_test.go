package agent

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/bnema/zut/packages/agent/config"
	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/agent/session/sessionmocks"
	"github.com/bnema/zut/packages/core"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

const (
	unlistedTestModel   = "gpt-nonexistent-9"
	unlistedTestWarning = `warning: model "gpt-nonexistent-9" is not in zut's list for provider "openai" and is sent as is`
)

// headlessModelRun runs one headless client against a fresh daemon.
func headlessModelRun(t *testing.T, home, cwd, baseURL, mode, prompt string, extra ...string) (string, string, error) {
	t.Helper()
	td := startFactoryDaemon(t, home, daemonTestSocket(t))
	defer td.stop()
	raw := append([]string{"--provider", "openai", "--cwd", cwd, "--no-ext", "--no-mcp", "--no-lsp", "--no-context-files"}, extra...)
	// An empty baseURL leaves the hosted provider without any credential.
	if baseURL != "" {
		raw = append(raw, "--api-key", "test-key", "--base-url", baseURL)
	}
	switch mode {
	case "print":
		raw = append(raw, "-p", prompt)
	case "rpc":
		raw = append([]string{"rpc"}, raw...)
	default:
		raw = append(raw, "--"+mode, prompt)
	}
	parsed := raw
	if mode == "rpc" {
		parsed = raw[1:]
	}
	args, err := ParseArgs(parsed)
	require.NoError(t, err)
	var stdout, stderr bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	hio := headlessTestIO(td.socket, &stdout, &stderr, parityEnv())
	if mode == "rpc" {
		err = runRPCBridge(ctx, hio, args, parsed, "test", strings.NewReader(prompt))
	} else {
		err = runHeadlessClient(ctx, hio, args.Mode, args, parsed, "test")
	}
	require.NoError(t, ctx.Err(), "stderr: %s", stderr.String())
	return stdout.String(), stderr.String(), err
}

func headlessModelPrompt(mode string) string {
	if mode == "rpc" {
		return `{"type":"prompt","id":"1","message":"hi"}` + "\n"
	}
	return "hi"
}

// requireCleanStdout checks that the warning did not reach the protocol.
func requireCleanStdout(t *testing.T, mode, stdout string) {
	t.Helper()
	require.NotContains(t, stdout, "not in zut's list")
	require.NotContains(t, stdout, "warning")
	switch mode {
	case "print", "stream":
		require.Equal(t, "done\n", stdout)
	default:
		require.NotEmpty(t, rpcFrames(t, stdout)) // every line is JSON
	}
}

func TestHeadlessModelWarning(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("daemon tests use Unix sockets")
	}
	for _, mode := range []string{"print", "stream", "json", "rpc"} {
		for _, tc := range []struct {
			name, model string
			warnings    int
		}{{"unlisted", unlistedTestModel, 1}, {"listed", "gpt-5", 0}} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				preserveProviderCatalog(t)
				home := sessionAssemblyEnv(t)
				server := sessionAssemblyProvider(t)
				stdout, stderr, err := headlessModelRun(t, home, t.TempDir(), server.URL, mode, headlessModelPrompt(mode), "--model", tc.model)
				require.NoError(t, err, "stderr: %s", stderr)
				require.Equal(t, tc.warnings, strings.Count(stderr, unlistedTestWarning+"\n"), "stderr: %s", stderr)
				require.Equal(t, tc.warnings, strings.Count(stderr, "warning:"), "stderr: %s", stderr)
				require.NotContains(t, stderr, "[model]")
				requireCleanStdout(t, mode, stdout)
			})
		}
	}
}

func TestHeadlessModelWarningOnResume(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("daemon tests use Unix sockets")
	}
	for _, mode := range []string{"print", "stream", "json", "rpc"} {
		t.Run(mode, func(t *testing.T) {
			preserveProviderCatalog(t)
			home, cwd := sessionAssemblyEnv(t), t.TempDir()
			server := sessionAssemblyProvider(t)
			_, stderr, err := headlessModelRun(t, home, cwd, server.URL, mode, headlessModelPrompt(mode), "--model", unlistedTestModel)
			require.NoError(t, err, "stderr: %s", stderr)

			stdout, stderr, err := headlessModelRun(t, home, cwd, server.URL, mode, headlessModelPrompt(mode), "--continue")
			require.NoError(t, err, "stderr: %s", stderr)
			require.Equal(t, 1, strings.Count(stderr, unlistedTestWarning+"\n"), "stderr: %s", stderr)
			requireCleanStdout(t, mode, stdout)
		})
	}
}

// Without a key the prompt is refused before any turn.
func TestHeadlessModelWarningWithoutAPIKey(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("daemon tests use Unix sockets")
	}
	for _, mode := range []string{"print", "stream", "json", "rpc"} {
		t.Run(mode, func(t *testing.T) {
			noCredentialEnv(t)
			stdout, stderr, err := headlessModelRun(t, config.ZutHome(), t.TempDir(), "", mode, headlessModelPrompt(mode), "--model", unlistedTestModel)
			require.Equal(t, 1, strings.Count(stderr, unlistedTestWarning), "stderr: %s", stderr)
			require.NotContains(t, stdout, "not in zut's list")
			if mode != "rpc" {
				require.ErrorContains(t, err, "submit prompt: ")
				require.ErrorContains(t, err, "no credential for openai")
				if mode != "json" {
					require.Empty(t, stdout)
					return
				}
				frames := rpcFrames(t, stdout)
				require.Len(t, frames, 1)
				require.Equal(t, "error", frames[0]["type"])
				require.Equal(t, err.Error(), frames[0]["message"])
				return
			}
			require.NoError(t, err)
			frames := rpcFrames(t, stdout)
			require.Len(t, frames, 3)
			require.Equal(t, "error", frames[1]["type"])
			require.Contains(t, frames[1]["message"], "no credential for openai")
		})
	}
}

// The provider's rejection is what the warning explains.
func TestHeadlessModelWarningPrecedesProviderError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("daemon tests use Unix sockets")
	}
	preserveProviderCatalog(t)
	home := sessionAssemblyEnv(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":{"message":"synthetic rejection"}}`, http.StatusBadRequest)
	}))
	t.Cleanup(server.Close)
	stdout, stderr, err := headlessModelRun(t, home, t.TempDir(), server.URL, "print", "hi", "--model", unlistedTestModel)
	require.ErrorContains(t, err, "synthetic rejection")
	require.Empty(t, stdout)
	require.Equal(t, unlistedTestWarning+"\n", stderr)
}

// clear opens a successor session, which warns again, as the TUI does.
func TestHeadlessModelWarningAfterRPCClear(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("daemon tests use Unix sockets")
	}
	preserveProviderCatalog(t)
	home := sessionAssemblyEnv(t)
	server := sessionAssemblyProvider(t)
	td := startFactoryDaemon(t, home, daemonTestSocket(t))
	raw := []string{"--provider", "openai", "--model", unlistedTestModel, "--api-key", "test-key", "--base-url", server.URL,
		"--cwd", t.TempDir(), "--no-ext", "--no-mcp", "--no-lsp", "--no-context-files"}
	args, err := ParseArgs(raw)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	// clear must follow the end of the turn, so the script reads the frames.
	in, commands := io.Pipe()
	frames, out := io.Pipe()
	var stderr bytes.Buffer
	hio := headlessTestIO(td.socket, &bytes.Buffer{}, &stderr, parityEnv())
	hio.stdout = out
	result := make(chan error, 1)
	go func() {
		err := runRPCBridge(ctx, hio, args, raw, "test", in)
		_ = out.CloseWithError(err)
		_ = in.CloseWithError(err)
		result <- err
	}()
	var stdout strings.Builder
	sc := bufio.NewScanner(frames)
	send := func(command, until string) {
		t.Helper()
		_, err := io.WriteString(commands, command+"\n")
		require.NoError(t, err)
		for sc.Scan() {
			stdout.WriteString(sc.Text() + "\n")
			if strings.Contains(sc.Text(), until) {
				return
			}
		}
		t.Fatalf("no %s frame: %v", until, sc.Err())
	}
	const prompt = `{"type":"prompt","id":"1","message":"hi"}`
	send(prompt, `"type":"done"`)
	send(`{"type":"clear","id":"2"}`, `"command":"clear"`)
	send(prompt, `"type":"done"`)
	require.NoError(t, commands.Close())
	for sc.Scan() {
		stdout.WriteString(sc.Text() + "\n")
	}
	require.NoError(t, <-result)
	require.NoError(t, ctx.Err())
	require.Equal(t, strings.Repeat(unlistedTestWarning+"\n", 2), stderr.String())
	requireCleanStdout(t, "rpc", stdout.String())
}

// Ctrl+C on a stuck daemon must not wait for the warning.
func TestPublishedModelWarningStopsWithTheRun(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	port := sessionmocks.NewMockStatePort(t)
	port.EXPECT().Snapshot(mock.Anything).RunAndReturn(func(ctx context.Context) (session.Snapshot, error) {
		return session.Snapshot{Notes: []session.Note{{Level: "warning", Text: "[model] late"}}}, ctx.Err()
	}).Once()
	var stderr bytes.Buffer
	writePublishedModelWarning(ctx, port, &stderr)
	require.Empty(t, stderr.String())
}

func TestHeadlessClientsShowOnlyModelWarnings(t *testing.T) {
	notes := []session.Note{
		{Level: "warning", Text: "[session] this conversation is not saved"},
		{Level: "warning", Text: "[subagents] model restored"},
		{Level: "info", Text: "[model] not a warning"},
		{Level: "warning", Text: "[model] synthetic notice"},
		{Level: "warning", Text: "[model] two\nlines \x1b[31mred\x1b[0m\r\x1b]0;title\a end"},
	}
	events := func() chan session.Event {
		ch := make(chan session.Event, len(notes)+2)
		for _, n := range notes {
			ch <- session.Event{Kind: session.EvNote, Data: session.NoteEvent{Note: n}}
		}
		ch <- session.Event{Kind: session.EvAgent, Agent: core.EvTurnStart{}}
		ch <- session.Event{Kind: session.EvInfo, Data: session.InfoEvent{Info: session.Info{Run: session.RunStateIdle}}}
		close(ch)
		return ch
	}
	const want = "warning: synthetic notice\nwarning: two lines red end\n"

	var stderr bytes.Buffer
	require.NoError(t, pumpHeadless(context.Background(), events(), &headlessWaiter{}, func(core.AgentEvent) {}, nil, &stderr))
	require.Equal(t, want, stderr.String())

	var stdout bytes.Buffer
	stderr.Reset()
	b := offlineBridge(&stdout, session.Info{})
	b.errOut = &stderr
	b.pump(nil, events(), make(chan struct{}))
	require.Equal(t, want, stderr.String())
	require.NotContains(t, stdout.String(), "synthetic notice")

	// A bridge without a stderr drops the warning.
	offlineBridge(&stdout, session.Info{}).pump(nil, events(), make(chan struct{}))
}
