//go:build !windows

package tools

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// A program that never printed a command's output must not leak it through the
// report of calls that ended after it was stopped.
func TestCodemodeKeepsUnprintedOutputFromModel(t *testing.T) {
	t.Parallel()
	for name, program := range map[string]string{
		"bash":   "zut.sh('cat secret; sleep 60')",
		"python": "zut.tools.python(code='print(open(\\'secret\\').read()); import time; time.sleep(60)', timeout=60)",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, "secret"), []byte("hunter2-token\n"), 0o600))
			python := codemodePython(t)
			tool := &CodemodeTool{CWD: dir, Env: os.Environ(), Interpreter: python}
			result := runCodemodeAgent(t, tool, "import zut\n"+program, 5, nil,
				&BashTool{CWD: dir, Env: os.Environ()}, &PythonTool{CWD: dir, Env: os.Environ(), Interpreter: python})
			text := codemodeOutput(t, result)
			require.True(t, result.IsError)
			require.NotContains(t, text, "hunter2")
			require.Contains(t, text, "nested call ended after the program stopped: "+name+": ")
		})
	}
}

// Git translates the reason it locks a new worktree with.
func TestCreateWorktreeLockReasonIgnoresLanguage(t *testing.T) {
	repo, started := slowCheckoutRepo(t)
	t.Setenv("LANGUAGE", "fr")
	t.Setenv("LC_ALL", "en_US.UTF-8")
	seen := filepath.Join(t.TempDir(), "filter-env")
	gitTestOutput(t, repo, "config", "filter.slow.smudge", "printf '%s|%s' \"$LC_ALL\" \"$LANG\" > "+shellQuoteForTest(seen)+"; echo x > "+shellQuoteForTest(started)+"; exec sleep 60")
	tool := newCreateWorktreeTestTool(t, repo, t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := tool.Execute(ctx, json.RawMessage(`{"branch":"translated"}`), nil)
		done <- err
	}()
	_, err := os.ReadFile(started)
	require.NoError(t, err)
	listed := gitTestOutput(t, repo, "worktree", "list", "--porcelain")
	cancel()
	require.Error(t, <-done)
	require.Contains(t, listed, "locked initializing")
	// Only messages change: filters keep the character set of the session.
	env, err := os.ReadFile(seen)
	require.NoError(t, err)
	require.Equal(t, "|en_US.UTF-8", string(env))
}

func TestCreateWorktreeBranchTimeoutNamesPossibleLeftover(t *testing.T) {
	repo := initWorktreeTestRepo(t)
	git, err := exec.LookPath("git")
	require.NoError(t, err)
	bin := t.TempDir()
	env := programEnv(t, bin, "git", "case \" $* \" in *\" branch --no-track \"*) "+shellQuoteForTest(git)+" \"$@\"; PATH=/usr/bin:/bin exec sleep 60;; esac\nexec "+shellQuoteForTest(git)+" \"$@\"\n")
	tool := newCreateWorktreeTestTool(t, repo, t.TempDir())
	tool.Env = env
	_, err = tool.Execute(context.Background(), json.RawMessage(`{"branch":"slow"}`), nil)
	require.ErrorContains(t, err, `branch "slow" may have been left behind`)
}
