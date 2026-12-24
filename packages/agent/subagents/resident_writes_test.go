package subagents

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
)

func TestResidentManagerReportsChildWrites(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is required")
	}
	repo, root := initTestRepo(t), t.TempDir()
	factory := func(_ ResidentChildSpec, journal *ResidentJournal) (ResidentRuntime, error) {
		return ResidentTurnRunner(func(_ context.Context, prompt string) error {
			for _, event := range []core.AgentEvent{
				core.EvToolCall{ID: prompt, Name: "write"},
				core.EvToolResult{ID: prompt, Result: core.ToolResult{IsError: true, Context: provider.ToolContext{Mutates: []string{prompt + ".go"}}}},
				core.EvToolCall{ID: prompt + "-read", Name: "read"},
				core.EvToolResult{ID: prompt + "-read"},
			} {
				if err := journal.RecordAgentEvent(event); err != nil {
					return err
				}
			}
			return nil
		}), nil
	}
	type write struct {
		child string
		paths []string
	}
	writes := make(chan write, 4)
	observe := func(m *ResidentManager) {
		m.SetWriteObserver(func(childID string, paths []string) {
			// Get takes the manager lock and setWriteObserver the child lock, so
			// this deadlocks if the observer runs under either.
			if child := m.Get(childID); child != nil {
				_ = child.State()
				child.setWriteObserver(func(paths []string) { m.notifyWrites(childID, paths) })
			}
			writes <- write{childID, paths}
		})
	}
	// run waits for one turn and returns the write it reported.
	run := func(m *ResidentManager, turnID string, start func() error) write {
		t.Helper()
		done, cancel := m.WatchCompletion("child", turnID)
		defer cancel()
		if err := start(); err != nil {
			t.Fatal(err)
		}
		if completion := <-done; completion.Err != nil {
			t.Fatal(completion.Err)
		}
		if len(writes) != 1 {
			t.Fatalf("writes = %d, want 1", len(writes))
		}
		return <-writes
	}
	check := func(got write, workspace, name string) {
		t.Helper()
		if got.child != "child" || len(got.paths) != 1 || got.paths[0] != filepath.Join(workspace, name) {
			t.Fatalf("write = %#v, want %s in %s", got, name, workspace)
		}
	}

	first := NewResidentManager(root, factory)
	observe(first)
	var workspace string
	got := run(first, "one", func() error {
		child, err := first.Spawn(t.Context(), ResidentChildSpec{ID: "child", SessionID: "session", Provider: "openai", Model: "test",
			InitialTurnID: "one", RepositoryRoot: repo, WorkspaceMode: WorkspaceWorktree}, "one")
		if err == nil {
			workspace = child.spec.Workspace
		}
		return err
	})
	if workspace == repo || workspace == "" {
		t.Fatalf("workspace = %q, want an isolated worktree", workspace)
	}
	check(got, workspace, "one.go")
	if err := first.Close(context.Background()); err != nil {
		t.Fatal(err)
	}

	// A journal without a title, as older hosts wrote it, still loads.
	transcript, err := os.ReadFile(filepath.Join(root, "child", residentTranscriptName))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(transcript), `"title"`) {
		t.Fatalf("untitled spec persisted a title: %s", transcript)
	}
	second := NewResidentManager(root, factory)
	t.Cleanup(func() { _ = second.Close(context.Background()) })
	if errs := second.Reconcile(); len(errs) != 0 {
		t.Fatal(errs)
	}
	observe(second)
	got = run(second, "two", func() error { return second.resumeWithTurn(t.Context(), "child", "two", "two") })
	resumed := second.Get("child").spec
	if resumed.Title != "" {
		t.Fatalf("title = %q", resumed.Title)
	}
	check(got, resumed.Workspace, "two.go")
}
