//go:build !windows

package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

// slowCheckoutRepo has a filter that reports on started and then stays in the
// middle of every checkout.
func slowCheckoutRepo(t *testing.T) (repo, started string) {
	t.Helper()
	repo = initWorktreeTestRepo(t)
	started = filepath.Join(t.TempDir(), "started")
	require.NoError(t, syscall.Mkfifo(started, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte("README.md filter=slow\n"), 0o644))
	gitTestOutput(t, repo, "add", ".gitattributes")
	gitTestOutput(t, repo, "commit", "-qm", "attributes")
	gitTestOutput(t, repo, "config", "filter.slow.smudge", "echo x > "+shellQuoteForTest(started)+"; exec sleep 60")
	return repo, started
}

func TestCreateWorktreeCancelledDuringCheckoutLeavesNothing(t *testing.T) {
	repo, started := slowCheckoutRepo(t)
	tool := newCreateWorktreeTestTool(t, repo, t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := tool.Execute(ctx, json.RawMessage(`{"branch":"feature/cancelled"}`), nil)
		done <- err
	}()
	_, err := os.ReadFile(started) // returns once the checkout is under way
	require.NoError(t, err)
	cancel()
	err = <-done
	require.ErrorIs(t, err, context.Canceled)
	require.NotContains(t, gitTestOutput(t, repo, "worktree", "list", "--porcelain"), "feature/cancelled")
	require.Equal(t, 1, strings.Count(gitTestOutput(t, repo, "worktree", "list", "--porcelain"), "worktree "))
	require.Empty(t, gitTestOutput(t, repo, "branch", "--list", "feature/cancelled"))
}

func TestCreateWorktreeKeepsBranchItDidNotCreate(t *testing.T) {
	repo := initWorktreeTestRepo(t)
	tool := newCreateWorktreeTestTool(t, repo, t.TempDir())
	ctx := withToolEnv(context.Background(), tool.Env)
	plan, err := tool.plan(ctx, json.RawMessage(`{"branch":"feature/theirs"}`))
	require.NoError(t, err)
	// Someone else creates the branch after the plan was checked.
	gitTestOutput(t, repo, "branch", "feature/theirs")
	_, err = executeCreateWorktreePlan(ctx, plan, nil)
	require.Error(t, err)
	require.NotEmpty(t, gitTestOutput(t, repo, "branch", "--list", "feature/theirs"))
}

// Git stopped early leaves a locked entry that names no branch yet.
func TestCreateWorktreeCleanupRemovesBranchlessInitializingEntry(t *testing.T) {
	repo := initWorktreeTestRepo(t)
	path := filepath.Join(t.TempDir(), "early")
	gitTestOutput(t, repo, "branch", "early")
	gitTestOutput(t, repo, "worktree", "add", "--detach", path)
	gitTestOutput(t, repo, "worktree", "lock", "--reason", "initializing", path)
	plan := createWorktreePlan{repoRoot: repo, branch: "early", base: gitTestOutput(t, repo, "rev-parse", "HEAD"), worktreePath: path}
	ctx := withToolEnv(context.Background(), os.Environ())

	// Any other failure leaves a lock alone.
	require.NoError(t, plan.cleanupFailedCheckout(ctx, false))
	require.DirExists(t, path)
	gitTestOutput(t, repo, "branch", "-f", "early")
	require.NoError(t, plan.cleanupFailedCheckout(ctx, true))
	require.NoDirExists(t, path)
}

// Rollback cannot delete a branch whose ref is locked; the model must be told,
// even when the codemode program had already been stopped by its timeout.
func TestCodemodeReportsWorktreeLeftovers(t *testing.T) {
	repo, started := slowCheckoutRepo(t)
	gitTestOutput(t, repo, "config", "filter.slow.smudge", "touch "+shellQuoteForTest(filepath.Join(repo, ".git", "refs", "heads", "stuck.lock"))+"; echo x > "+shellQuoteForTest(started)+"; exec sleep 60")
	go func() { _, _ = os.ReadFile(started) }()
	tool := &CodemodeTool{CWD: repo, Env: os.Environ(), Interpreter: codemodePython(t)}
	worktrees := newCreateWorktreeTestTool(t, repo, t.TempDir())
	result := runCodemodeAgent(t, tool, "import zut\nzut.tools.create_worktree(branch='stuck')", 5, nil, worktrees)
	require.True(t, result.IsError)
	require.Contains(t, codemodeOutput(t, result), `left behind branch "stuck"`)
}
