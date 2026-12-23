//go:build !windows

package tools

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bnema/zut/packages/core"
	"github.com/stretchr/testify/require"
)

// boundedRun fails when fn is still blocked long after its context ended.
func boundedRun(t *testing.T, unblock func(), fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); fn() }()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		unblock()
		t.Error("call is still blocked")
		<-done
	}
}

func TestFileToolsDoNotBlockOnNamedPipe(t *testing.T) {
	dir := t.TempDir()
	pipe := filepath.Join(dir, "pipe")
	require.NoError(t, syscall.Mkfifo(pipe, 0o600))
	// Opening both ends releases a tool stuck opening either one.
	unblock := func() {
		f, err := os.OpenFile(pipe, os.O_RDWR, 0)
		require.NoError(t, err)
		require.NoError(t, f.Close())
	}
	for name, run := range map[string]struct {
		tool core.Tool
		args string
	}{
		"read":  {&ReadTool{CWD: dir}, `{"path":"pipe"}`},
		"write": {&WriteTool{CWD: dir}, `{"path":"pipe","content":"x"}`},
	} {
		t.Run(name, func(t *testing.T) {
			boundedRun(t, unblock, func() {
				_, err := run.tool.Execute(context.Background(), json.RawMessage(run.args), nil)
				require.Error(t, err)
			})
		})
	}
}

// TestDetachedChildHelper leaves a process holding the output pipes in its own
// session, outside the caller's process group.
func TestDetachedChildHelper(t *testing.T) {
	pidFile := os.Getenv("ZUT_DETACH_PIDFILE")
	if pidFile == "" {
		return
	}
	cmd := exec.Command("/bin/sleep", "60")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		os.Exit(1)
	}
	if err := os.WriteFile(pidFile, []byte(strconv.Itoa(cmd.Process.Pid)), 0o600); err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

// detachedChild is a shell line running TestDetachedChildHelper.
func detachedChild(t *testing.T, dir string) string {
	t.Helper()
	pidFile := filepath.Join(dir, "child.pid")
	t.Cleanup(func() {
		raw, err := os.ReadFile(pidFile)
		if err != nil {
			return
		}
		if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	return "ZUT_DETACH_PIDFILE=" + shellQuoteForTest(pidFile) + " " + shellQuoteForTest(os.Args[0]) + " -test.run='^TestDetachedChildHelper$'\n"
}

func programEnv(t *testing.T, dir, name, body string) []string {
	t.Helper()
	// A process forked by a parallel test while the script is open for writing
	// would keep it open, and running it would fail with "text file busy".
	syscall.ForkLock.RLock()
	err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body), 0o755)
	syscall.ForkLock.RUnlock()
	require.NoError(t, err)
	return []string{"PATH=" + dir + string(os.PathListSeparator) + os.Getenv("PATH")}
}

func TestGitDoesNotWaitForDetachedChild(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	env := programEnv(t, dir, "git", detachedChild(t, dir)+"echo ok\n")
	ctx := withToolEnv(context.Background(), env)
	boundedRun(t, func() {}, func() {
		out, err := createWorktreeGitOutput(ctx, dir, "status")
		require.NoError(t, err)
		require.Equal(t, "ok", out)
	})
	require.FileExists(t, filepath.Join(dir, "child.pid"))
}

func TestASTProbeDoesNotWaitForDetachedChild(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	env := programEnv(t, dir, "sg", "PATH=/usr/bin:/bin\n"+detachedChild(t, dir)+"wait\n")
	env[0] = "PATH=" + dir
	tool := &ASTTool{CWD: dir, Env: env}
	boundedRun(t, func() {}, func() {
		_, err := tool.Execute(context.Background(), json.RawMessage(`{"pattern":"a","path":"."}`), nil)
		require.Error(t, err)
	})
	require.FileExists(t, filepath.Join(dir, "child.pid"))
}

func TestGlobSkipsNamedPipeIgnoreFile(t *testing.T) {
	dir := t.TempDir()
	pipe := filepath.Join(dir, ".gitignore")
	require.NoError(t, syscall.Mkfifo(pipe, 0o600))
	unblock := func() {
		f, err := os.OpenFile(pipe, os.O_RDWR, 0)
		require.NoError(t, err)
		require.NoError(t, f.Close())
	}
	boundedRun(t, unblock, func() {
		_, err := (&GlobTool{CWD: dir}).Execute(context.Background(), json.RawMessage(`{"pattern":"*"}`), nil)
		require.NoError(t, err)
	})
}
