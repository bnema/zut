package subagents

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
)

func TestResidentManagerSpawnsJournaledInProcessChild(t *testing.T) {
	run := make(chan string, 1)
	manager := NewResidentManager(t.TempDir(), func(ResidentChildSpec, *ResidentJournal) (ResidentRuntime, error) {
		return ResidentTurnRunner(func(_ context.Context, prompt string) error { run <- prompt; return nil }), nil
	})
	defer manager.Close(context.Background())

	child, err := manager.Spawn(context.Background(), ResidentChildSpec{ID: "child-manager", SessionID: "child-session", Provider: "openai", Model: "gpt-5"}, "inspect this")
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	if child == nil {
		t.Fatal("Spawn returned nil child")
	}
	select {
	case got := <-run:
		if got != "inspect this" {
			t.Fatalf("runner prompt = %q", got)
		}
	case <-time.After(time.Second):
		t.Fatal("resident runner did not execute accepted task")
	}
	deadline := time.Now().Add(time.Second)
	for {
		result, readErr := manager.Result("child-manager")
		if readErr == nil {
			if result.State != ResidentIdle || result.TurnID == "" {
				t.Fatalf("result = %#v", result)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("result projection was not written: %v", readErr)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestResidentManagerCompletedAnswerCanResume(t *testing.T) {
	manager := NewResidentManager(t.TempDir(), func(_ ResidentChildSpec, journal *ResidentJournal) (ResidentRuntime, error) {
		return ResidentTurnRunner(func(context.Context, string) error {
			return journal.RecordAgentEvent(core.EvUsage{Cumulative: provider.Usage{InputTokens: 100}})
		}), nil
	})
	t.Cleanup(func() { _ = manager.Close(context.Background()) })
	spec := ResidentChildSpec{ID: "completed-child", SessionID: "completed-session", InitialTurnID: "turn-1", Provider: "openai", Model: "gpt-5"}
	completion, cancelWait := manager.WatchCompletion(spec.ID, spec.InitialTurnID)
	defer cancelWait()
	if _, err := manager.Spawn(context.Background(), spec, "review"); err != nil {
		t.Fatal(err)
	}
	result := <-completion
	if result.Err != nil {
		t.Fatalf("initial completion error = %v", result.Err)
	}
	snapshot, ok := manager.SnapshotFor(spec.ID)
	if !ok || snapshot.State != ResidentIdle {
		t.Fatalf("terminal snapshot = %#v, found=%t", snapshot, ok)
	}
	if err := manager.Resume(context.Background(), spec.ID, "continue"); err != nil {
		t.Fatalf("resume error = %v", err)
	}
}

// resumeWithTurn lets a caller subscribe to the exact follow-up turn before it
// can complete.
func TestResidentManagerResumeWithTurnNamesTheAcceptedTurn(t *testing.T) {
	manager := NewResidentManager(t.TempDir(), func(_ ResidentChildSpec, _ *ResidentJournal) (ResidentRuntime, error) {
		return ResidentTurnRunner(func(context.Context, string) error { return nil }), nil
	})
	t.Cleanup(func() { _ = manager.Close(context.Background()) })
	initial, cancelInitial := manager.WatchCompletion("turn-child", "initial-turn")
	defer cancelInitial()
	if _, err := manager.Spawn(context.Background(), ResidentChildSpec{ID: "turn-child", InitialTurnID: "initial-turn", SessionID: "child-session", Provider: "openai", Model: "gpt-5"}, "start"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-initial:
	case <-time.After(time.Second):
		t.Fatal("initial turn did not complete")
	}
	followUp, cancelFollowUp := manager.WatchCompletion("turn-child", "follow-up-turn")
	defer cancelFollowUp()
	if err := manager.resumeWithTurn(context.Background(), "turn-child", "continue", "follow-up-turn"); err != nil {
		t.Fatalf("resumeWithTurn: %v", err)
	}
	select {
	case completion := <-followUp:
		if completion.TurnID != "follow-up-turn" {
			t.Fatalf("completion turn ID = %q", completion.TurnID)
		}
		if completion.Err != nil {
			t.Fatalf("completion error = %v", completion.Err)
		}
	case <-time.After(time.Second):
		t.Fatal("no completion for the caller-owned turn")
	}
}

// A blank or whitespace caller turn ID falls back to a generated unique ID, so
// the completion is still addressable and the journal stays replayable.
func TestResidentManagerResumeWithTurnGeneratesIDForBlank(t *testing.T) {
	completions := make(chan ResidentCompletion, 4)
	manager := NewResidentManager(t.TempDir(), func(_ ResidentChildSpec, _ *ResidentJournal) (ResidentRuntime, error) {
		return ResidentTurnRunner(func(context.Context, string) error { return nil }), nil
	})
	t.Cleanup(func() { _ = manager.Close(context.Background()) })
	initial, cancelInitial := manager.WatchCompletion("blank-turn-child", "initial-turn")
	defer cancelInitial()
	if _, err := manager.Spawn(context.Background(), ResidentChildSpec{ID: "blank-turn-child", InitialTurnID: "initial-turn", SessionID: "child-session", Provider: "openai", Model: "gpt-5"}, "start"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-initial:
	case <-time.After(5 * time.Second):
		t.Fatal("initial turn did not complete")
	}
	manager.SetCompletionObserver(func(completion ResidentCompletion) bool { completions <- completion; return true })
	if err := manager.resumeWithTurn(context.Background(), "blank-turn-child", "continue", "  "); err != nil {
		t.Fatalf("resumeWithTurn: %v", err)
	}
	select {
	case completion := <-completions:
		if completion.TurnID == "" || strings.TrimSpace(completion.TurnID) == "" {
			t.Fatalf("completion turn ID = %q, want a generated non-blank ID", completion.TurnID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no completion for the blank caller turn ID")
	}
}

func TestResidentManagerCompletionCarriesFinalSummary(t *testing.T) {
	completed := make(chan ResidentCompletion, 1)
	manager := NewResidentManager(t.TempDir(), func(_ ResidentChildSpec, journal *ResidentJournal) (ResidentRuntime, error) {
		return ResidentTurnRunner(func(context.Context, string) error {
			return journal.RecordAgentEvent(core.EvAssistantMessage{Message: provider.Message{Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: "the actual child answer"}}}})
		}), nil
	})
	manager.SetCompletionObserver(func(completion ResidentCompletion) bool { completed <- completion; return true })
	t.Cleanup(func() { _ = manager.Close(context.Background()) })
	if _, err := manager.Spawn(context.Background(), ResidentChildSpec{ID: "summary-child", SessionID: "child-session", Provider: "openai", Model: "gpt-5"}, "task"); err != nil {
		t.Fatal(err)
	}
	select {
	case completion := <-completed:
		if completion.TurnID == "" {
			t.Fatal("completion turn ID is empty")
		}
		if completion.Summary != "the actual child answer" {
			t.Fatalf("completion summary = %q", completion.Summary)
		}
	case <-time.After(time.Second):
		t.Fatal("resident child did not complete")
	}
}

func TestResidentManagerReportsQueuedTurnsWhenFinalResultCannotPersist(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	completed := make(chan ResidentCompletion, 2)
	var journal *ResidentJournal
	manager := NewResidentManager(t.TempDir(), func(_ ResidentChildSpec, childJournal *ResidentJournal) (ResidentRuntime, error) {
		journal = childJournal
		return ResidentTurnRunner(func(context.Context, string) error {
			close(started)
			<-release
			return nil
		}), nil
	})
	manager.SetCompletionObserver(func(completion ResidentCompletion) bool { completed <- completion; return true })
	t.Cleanup(func() { _ = manager.Close(context.Background()) })

	if _, err := manager.Spawn(context.Background(), ResidentChildSpec{ID: "persistence-failure-child", SessionID: "child-session", Provider: "openai", Model: "gpt-5"}, "initial task"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("resident child did not start")
	}
	if err := manager.Resume(context.Background(), "persistence-failure-child", "queued follow-up"); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if err := journal.Close(); err != nil {
		t.Fatalf("Close journal: %v", err)
	}
	close(release)

	seen := make(map[string]ResidentCompletion, 2)
	for range 2 {
		select {
		case completion := <-completed:
			seen[completion.Task] = completion
		case <-time.After(time.Second):
			t.Fatalf("terminal completions = %#v, want initial and queued turns", seen)
		}
	}
	for _, task := range []string{"initial task", "queued follow-up"} {
		completion, ok := seen[task]
		if !ok || completion.TurnID == "" || completion.Err == nil || !strings.Contains(completion.Err.Error(), "persist resident child terminal state") {
			t.Fatalf("completion for %q = %#v", task, completion)
		}
	}
}

func TestResidentManagerReportsAcceptedInterruptedTurn(t *testing.T) {
	started := make(chan struct{})
	completed := make(chan ResidentCompletion, 1)
	manager := NewResidentManager(t.TempDir(), func(ResidentChildSpec, *ResidentJournal) (ResidentRuntime, error) {
		return ResidentTurnRunner(func(ctx context.Context, _ string) error {
			close(started)
			<-ctx.Done()
			return ctx.Err()
		}), nil
	})
	manager.SetCompletionObserver(func(completion ResidentCompletion) bool { completed <- completion; return true })
	t.Cleanup(func() { _ = manager.Close(context.Background()) })

	child, err := manager.Spawn(context.Background(), ResidentChildSpec{ID: "interrupted-child", SessionID: "child-session", Provider: "openai", Model: "gpt-5"}, "task")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("resident child did not start")
	}
	if err := child.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case completion := <-completed:
		if completion.ChildID != "interrupted-child" || completion.TurnID == "" || !errors.Is(completion.Err, context.Canceled) {
			t.Fatalf("completion = %#v", completion)
		}
	case <-time.After(time.Second):
		t.Fatal("interrupted turn did not report completion")
	}
}

func TestResidentManagerLiveReturnsChildSnapshot(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	manager := NewResidentManager(t.TempDir(), func(ResidentChildSpec, *ResidentJournal) (ResidentRuntime, error) {
		return ResidentTurnRunner(func(context.Context, string) error {
			close(started)
			<-release
			return nil
		}), nil
	})
	defer manager.Close(context.Background())
	defer close(release)
	_, err := manager.Spawn(context.Background(), ResidentChildSpec{ID: "live-manager", SessionID: "child-session", Provider: "openai", Model: "gpt-5"}, "task")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("resident child did not start")
	}
	live, ok := manager.Live("live-manager")
	if !ok || live.TurnID == "" || live.State != ResidentRunning {
		t.Fatalf("Live = (%#v, %t)", live, ok)
	}
	if _, ok := manager.Live("missing"); ok {
		t.Fatal("Live returned missing child")
	}
}

func TestResidentManagerHistoryObserverSkipsTransientStreamEvents(t *testing.T) {
	started := make(chan struct{})
	publishedDelta := make(chan struct{})
	persist := make(chan struct{})
	release := make(chan struct{})
	historyUpdates := make(chan string, 1)
	manager := NewResidentManager(t.TempDir(), func(_ ResidentChildSpec, journal *ResidentJournal) (ResidentRuntime, error) {
		return ResidentTurnRunner(func(context.Context, string) error {
			close(started)
			if err := journal.RecordAgentEvent(core.EvTextDelta{Delta: "streaming"}); err != nil {
				return err
			}
			close(publishedDelta)
			<-persist
			if err := journal.RecordAgentEvent(core.EvAssistantMessage{Message: provider.Message{Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: "finalized"}}}}); err != nil {
				return err
			}
			<-release
			return nil
		}), nil
	})
	manager.SetHistoryUpdateObserver(func(childID string) { historyUpdates <- childID })
	t.Cleanup(func() {
		close(release)
		if err := manager.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	if _, err := manager.Spawn(context.Background(), ResidentChildSpec{ID: "history-observer", SessionID: "child-session", Provider: "openai", Model: "gpt-5"}, "task"); err != nil {
		t.Fatal(err)
	}
	<-started
	<-publishedDelta
	select {
	case got := <-historyUpdates:
		t.Fatalf("transient stream event requested history reload for %q", got)
	default:
	}
	close(persist)
	select {
	case got := <-historyUpdates:
		if got != "history-observer" {
			t.Fatalf("history update child = %q", got)
		}
	case <-time.After(time.Second):
		t.Fatal("finalized event did not request history reload")
	}
}

func TestResidentManagerActivityObserverTracksRunningChildrenWithoutPolling(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	activity := make(chan bool, 2)
	manager := NewResidentManager(t.TempDir(), func(ResidentChildSpec, *ResidentJournal) (ResidentRuntime, error) {
		return ResidentTurnRunner(func(context.Context, string) error {
			close(started)
			<-release
			return nil
		}), nil
	})
	manager.SetActivityObserver(func(active bool) { activity <- active })
	t.Cleanup(func() {
		if err := manager.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	select {
	case got := <-activity:
		if got {
			t.Fatal("new manager reported active resident")
		}
	default:
		t.Fatal("activity observer did not receive its initial state")
	}
	if _, err := manager.Spawn(context.Background(), ResidentChildSpec{ID: "activity-observer", SessionID: "child-session", Provider: "openai", Model: "gpt-5"}, "task"); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-activity:
		if !got {
			t.Fatal("spawn marked resident activity inactive")
		}
	case <-time.After(time.Second):
		t.Fatal("spawn did not report resident activity")
	}
	<-started
	close(release)
	select {
	case got := <-activity:
		if got {
			t.Fatal("completed resident remained active")
		}
	case <-time.After(time.Second):
		t.Fatal("completion did not clear resident activity")
	}
}

func TestResidentManagerRecordsFactoryFailureAfterAcceptance(t *testing.T) {
	root := t.TempDir()
	manager := NewResidentManager(root, func(ResidentChildSpec, *ResidentJournal) (ResidentRuntime, error) {
		return nil, errors.New("synthetic factory failure")
	})
	spec := ResidentChildSpec{ID: "factory-failure", SessionID: "child-session", Provider: "openai", Model: "gpt-5"}
	if _, err := manager.Spawn(context.Background(), spec, "task"); err == nil {
		t.Fatal("Spawn succeeded")
	}
	metadata, err := ReadResidentMetadata(filepath.Join(root, spec.ID, residentMetadataName))
	if err != nil {
		t.Fatal(err)
	}
	if metadata.State != ResidentFailed {
		t.Fatalf("state = %q, want failed", metadata.State)
	}
}

func TestResidentManagerReconcileIgnoresLegacyAgentsContainer(t *testing.T) {
	root := t.TempDir()
	legacyChild := filepath.Join(root, "agents", "old-child")
	if err := os.MkdirAll(legacyChild, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacyChild, "events.jsonl"), []byte("legacy\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	manager := NewResidentManager(root, func(ResidentChildSpec, *ResidentJournal) (ResidentRuntime, error) {
		return nil, nil
	})
	if errs := manager.Reconcile(); len(errs) != 0 {
		t.Fatalf("Reconcile errors = %v", errs)
	}
	if snapshots := manager.Snapshot(); len(snapshots) != 0 {
		t.Fatalf("Reconcile recovered legacy child: %#v", snapshots)
	}
}

func TestResidentManagerResumeRebuildsStoppedChild(t *testing.T) {
	runs := make(chan string, 2)
	manager := NewResidentManager(t.TempDir(), func(ResidentChildSpec, *ResidentJournal) (ResidentRuntime, error) {
		return ResidentTurnRunner(func(ctx context.Context, prompt string) error {
			runs <- prompt
			if prompt == "initial" {
				<-ctx.Done()
				return ctx.Err()
			}
			return nil
		}), nil
	})
	defer manager.Close(context.Background())
	spec := ResidentChildSpec{ID: "stopped-child", SessionID: "child-session", Provider: "openai", Model: "gpt-5", Required: true}
	if _, err := manager.Spawn(context.Background(), spec, "initial"); err != nil {
		t.Fatal(err)
	}
	if got := <-runs; got != "initial" {
		t.Fatalf("initial prompt = %q", got)
	}
	if err := manager.Stop(context.Background(), spec.ID); err != nil {
		t.Fatal(err)
	}
	if err := manager.Resume(context.Background(), spec.ID, "follow up"); err != nil {
		t.Fatalf("Resume stopped child: %v", err)
	}
	if got := <-runs; got != "follow up" {
		t.Fatalf("follow-up prompt = %q", got)
	}
	deadline := time.Now().Add(time.Second)
	for len(manager.UnmetRequired()) != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("required child remained unmet: %#v", manager.UnmetRequired())
		}
		time.Sleep(time.Millisecond)
	}
}

func TestResidentManagerPreparesWorkspaceBeforeAcceptance(t *testing.T) {
	root := t.TempDir()
	prepared := false
	manager := NewResidentManagerWithWorkspace(root, 0, func(_ context.Context, req WorkspaceRequest) (WorkspaceHandle, error) {
		prepared = true
		if req.AgentID != "workspace-child" || req.StateDir != filepath.Join(root, "workspace-child") {
			t.Fatalf("workspace request = %#v", req)
		}
		return SharedWorkspace{Root: req.RepositoryRoot}.Prepare(context.Background(), req)
	}, func(spec ResidentChildSpec, _ *ResidentJournal) (ResidentRuntime, error) {
		if !prepared || spec.Workspace != "/repo" {
			t.Fatalf("factory spec = %#v, prepared=%t", spec, prepared)
		}
		return ResidentTurnRunner(func(context.Context, string) error { return nil }), nil
	})
	defer manager.Close(context.Background())
	if _, err := manager.Spawn(context.Background(), ResidentChildSpec{ID: "workspace-child", SessionID: "child-session", Provider: "openai", Model: "gpt-5", RepositoryRoot: "/repo"}, "task"); err != nil {
		t.Fatal(err)
	}
}

func TestResidentManagerRejectsWorkspaceOutsideAllowedRootsBeforeAcceptance(t *testing.T) {
	prepared := false
	manager := newResidentManager(t.TempDir(), SubagentPolicy{AllowedRoots: []string{t.TempDir()}}, func(context.Context, WorkspaceRequest) (WorkspaceHandle, error) {
		prepared = true
		return nil, nil
	}, func(ResidentChildSpec, *ResidentJournal) (ResidentRuntime, error) {
		return ResidentTurnRunner(func(context.Context, string) error { return nil }), nil
	})
	outside := t.TempDir()
	if _, err := manager.Spawn(context.Background(), ResidentChildSpec{ID: "outside-root", SessionID: "child-session", Provider: "openai", Model: "gpt-5", RepositoryRoot: outside}, "task"); err == nil {
		t.Fatal("Spawn succeeded outside allowed roots")
	}
	if prepared {
		t.Fatal("workspace preparation ran outside allowed roots")
	}
}

func TestResidentManagerCapturesSuccessfulWorktreeBeforeCleanup(t *testing.T) {
	root := t.TempDir()
	workspace := &testResidentWorkspace{dir: "/isolated", mode: WorkspaceWorktree, capture: WorkspaceCapture{Patch: []byte("patch"), ChangedFiles: []string{"changed.go"}}}
	manager := NewResidentManagerWithWorkspace(root, 0, func(context.Context, WorkspaceRequest) (WorkspaceHandle, error) {
		return workspace, nil
	}, func(ResidentChildSpec, *ResidentJournal) (ResidentRuntime, error) {
		return ResidentTurnRunner(func(context.Context, string) error { return nil }), nil
	})
	defer manager.Close(context.Background())
	if _, err := manager.Spawn(context.Background(), ResidentChildSpec{ID: "capture-child", SessionID: "child-session", Provider: "openai", Model: "gpt-5", RepositoryRoot: "/repo", WorkspaceMode: WorkspaceWorktree}, "task"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	for manager.Snapshot()[0].State != ResidentIdle {
		if time.Now().After(deadline) {
			t.Fatal("turn did not finish")
		}
		time.Sleep(time.Millisecond)
	}
	if workspace.Cleaned() {
		t.Fatal("idle child worktree was removed before explicit close")
	}
	result, err := manager.Result("capture-child")
	if err != nil {
		t.Fatal(err)
	}
	if result.PatchRef != PatchRef("capture-child") || len(result.ChangedFiles) != 1 || result.ChangedFiles[0] != "changed.go" {
		t.Fatalf("result = %#v", result)
	}
	patch, err := os.ReadFile(filepath.Join(root, "capture-child", residentPatchName))
	if err != nil || string(patch) != "patch" {
		t.Fatalf("patch = %q, err=%v", patch, err)
	}
	if err := manager.Stop(context.Background(), "capture-child"); err != nil {
		t.Fatal(err)
	}
	if !workspace.Cleaned() {
		t.Fatal("successful worktree was not cleaned on stop")
	}
}

func TestResidentManagerCapturesFailedWorktreePatch(t *testing.T) {
	root := t.TempDir()
	workspace := &testResidentWorkspace{dir: "/isolated", mode: WorkspaceWorktree, capture: WorkspaceCapture{Patch: []byte("partial patch"), ChangedFiles: []string{"changed.go"}}}
	manager := NewResidentManagerWithWorkspace(root, 0, func(context.Context, WorkspaceRequest) (WorkspaceHandle, error) {
		return workspace, nil
	}, func(ResidentChildSpec, *ResidentJournal) (ResidentRuntime, error) {
		return ResidentTurnRunner(func(context.Context, string) error { return errors.New("turn failed") }), nil
	})
	defer manager.Close(context.Background())
	if _, err := manager.Spawn(context.Background(), ResidentChildSpec{ID: "failed-capture", SessionID: "child-session", Provider: "openai", Model: "gpt-5", RepositoryRoot: "/repo", WorkspaceMode: WorkspaceWorktree}, "task"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	for {
		state := manager.Snapshot()[0].State
		if state != ResidentRunning && state != ResidentQueued {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("turn did not finish")
		}
		time.Sleep(time.Millisecond)
	}
	// A non-canceled failure still captures partial work, but the turn
	// stays failed: capture never converts failure to success.
	if !workspace.Captured() {
		t.Fatal("failed worktree was not captured")
	}
	snapshot := manager.Snapshot()[0]
	if snapshot.State != ResidentFailed {
		t.Fatalf("snapshot state = %q, want failed", snapshot.State)
	}
	result, err := manager.Result("failed-capture")
	if err != nil {
		t.Fatal(err)
	}
	if result.PatchRef != PatchRef("failed-capture") || len(result.ChangedFiles) != 1 || result.ChangedFiles[0] != "changed.go" {
		t.Fatalf("result = %#v", result)
	}
	if result.Handoff != "" {
		t.Fatalf("new failure result carries handoff %q, want empty", result.Handoff)
	}
}

func TestResidentManagerRetainsFailedWorktree(t *testing.T) {
	workspace := &testResidentWorkspace{dir: "/isolated", mode: WorkspaceWorktree}
	manager := NewResidentManagerWithWorkspace(t.TempDir(), 0, func(context.Context, WorkspaceRequest) (WorkspaceHandle, error) { return workspace, nil }, func(ResidentChildSpec, *ResidentJournal) (ResidentRuntime, error) {
		return ResidentTurnRunner(func(context.Context, string) error { return errors.New("turn failed") }), nil
	})
	defer manager.Close(context.Background())
	// The completion report is emitted after capture and the terminal state
	// transition, so it is the event that ends the turn. Polling Snapshot
	// raced the queued->running transition and could exit before the turn ran.
	completed := make(chan ResidentCompletion, 1)
	manager.SetCompletionObserver(func(completion ResidentCompletion) bool {
		completed <- completion
		return true
	})
	if _, err := manager.Spawn(context.Background(), ResidentChildSpec{ID: "failed-worktree", SessionID: "child-session", Provider: "openai", Model: "gpt-5", RepositoryRoot: "/repo", WorkspaceMode: WorkspaceWorktree}, "task"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-completed:
	case <-time.After(5 * time.Second):
		t.Fatal("turn did not finish")
	}
	if state := manager.Snapshot()[0].State; state != ResidentFailed {
		t.Fatalf("state = %q, want failed", state)
	}
	// Non-canceled failures capture partial work for recovery, but the
	// worktree is retained (never cleaned) until an explicit stop or close.
	if !workspace.Captured() || workspace.Cleaned() {
		t.Fatalf("failed worktree captured=%t cleaned=%t", workspace.Captured(), workspace.Cleaned())
	}
}

func TestResidentManagerCapturesRealWorktreePatch(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is required")
	}
	root, repo := t.TempDir(), initTestRepo(t)
	manager := NewResidentManager(root, func(spec ResidentChildSpec, _ *ResidentJournal) (ResidentRuntime, error) {
		return ResidentTurnRunner(func(context.Context, string) error {
			return os.WriteFile(filepath.Join(spec.Workspace, "README.md"), []byte("resident change\n"), 0o600)
		}), nil
	})
	defer manager.Close(context.Background())
	child, err := manager.Spawn(context.Background(), ResidentChildSpec{ID: "git-worktree", SessionID: "child-session", Provider: "openai", Model: "gpt-5", RepositoryRoot: repo, WorkspaceMode: WorkspaceWorktree, WorkspaceBase: "HEAD", WorkspaceCapture: CapturePatch}, "task")
	if err != nil {
		t.Fatal(err)
	}
	// Creating and diffing a real Git worktree can exceed a second on Windows,
	// especially under filesystem scanning. Keep a bounded wait while allowing
	// the actual asynchronous work to complete.
	deadline := time.Now().Add(5 * time.Second)
	for child.State() != ResidentIdle {
		if time.Now().After(deadline) {
			t.Fatal("worktree turn did not finish")
		}
		time.Sleep(time.Millisecond)
	}
	result, err := manager.Result("git-worktree")
	if err != nil {
		t.Fatal(err)
	}
	if result.PatchRef != PatchRef("git-worktree") || len(result.ChangedFiles) != 1 || result.ChangedFiles[0] != "README.md" {
		t.Fatalf("result = %#v", result)
	}
	patch, err := os.ReadFile(filepath.Join(root, "git-worktree", residentPatchName))
	if err != nil || !strings.Contains(string(patch), "resident change") {
		t.Fatalf("patch = %q, err=%v", patch, err)
	}
	if err := manager.Stop(context.Background(), "git-worktree"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(child.workspace.Dir()); !os.IsNotExist(err) {
		t.Fatalf("worktree remains after stop: %v", err)
	}
}

// testResidentWorkspace flags are atomic because Capture/Cleanup run on
// the resident child's goroutine while tests read them after polling
// manager state (no happens-before edge the race detector can see).
type testResidentWorkspace struct {
	dir     string
	mode    WorkspaceMode
	capture WorkspaceCapture

	captured atomic.Bool
	cleaned  atomic.Bool
}

func (w *testResidentWorkspace) Captured() bool { return w.captured.Load() }
func (w *testResidentWorkspace) Cleaned() bool  { return w.cleaned.Load() }

func (w *testResidentWorkspace) Dir() string            { return w.dir }
func (w *testResidentWorkspace) RepositoryRoot() string { return "/repo" }
func (w *testResidentWorkspace) Mode() WorkspaceMode    { return w.mode }
func (w *testResidentWorkspace) Capture(context.Context) (WorkspaceCapture, error) {
	w.captured.Store(true)
	return w.capture, nil
}
func (w *testResidentWorkspace) Cleanup(context.Context) error { w.cleaned.Store(true); return nil }

func TestResidentManagerRejectsDuplicateBeforeSecondJournalAcceptance(t *testing.T) {
	root := t.TempDir()
	manager := NewResidentManager(root, func(ResidentChildSpec, *ResidentJournal) (ResidentRuntime, error) {
		return ResidentTurnRunner(func(context.Context, string) error { return nil }), nil
	})
	defer manager.Close(context.Background())
	spec := ResidentChildSpec{ID: "duplicate", SessionID: "child-session", Provider: "openai", Model: "gpt-5"}
	if _, err := manager.Spawn(context.Background(), spec, "first"); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Spawn(context.Background(), spec, "second"); err == nil {
		t.Fatal("duplicate Spawn succeeded")
	}
	records, err := ReadResidentJournal(filepath.Join(root, spec.ID, residentTranscriptName))
	if err != nil {
		t.Fatal(err)
	}
	accepted := 0
	for _, record := range records {
		if record.Type == residentRecordAccepted {
			accepted++
			if record.Prompt != "first" {
				t.Fatalf("accepted prompt = %q, want first", record.Prompt)
			}
		}
	}
	if accepted != 1 {
		t.Fatalf("records = %#v, want one accepted spawn", records)
	}
}

func TestResidentManagerReconcileSkipsIncompatibleJournal(t *testing.T) {
	root := t.TempDir()
	journal, err := OpenResidentJournal(root, "legacy-version")
	if err != nil {
		t.Fatal(err)
	}
	spec := ResidentChildSpec{ID: "legacy-version", SessionID: "child-session", Provider: "openai", Model: "gpt-5"}
	if err := journal.Accept(spec, "review"); err != nil {
		t.Fatal(err)
	}
	if err := journal.Close(); err != nil {
		t.Fatal(err)
	}
	transcript := filepath.Join(root, spec.ID, residentTranscriptName)
	data, err := os.ReadFile(transcript)
	if err != nil {
		t.Fatal(err)
	}
	legacy := strings.Replace(string(data), `"version":3`, `"version":1`, 1)
	if legacy == string(data) {
		t.Fatal("accepted record has no journal version")
	}
	if err := os.WriteFile(transcript, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	manager := NewResidentManager(root, nil)
	t.Cleanup(func() { _ = manager.Close(context.Background()) })
	for range 2 {
		if errs := manager.Reconcile(); len(errs) != 0 {
			t.Fatalf("Reconcile errors = %v", errs)
		}
	}
	if _, err := os.Stat(filepath.Join(root, spec.ID, residentQuarantineName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("incompatible journal marker: %v", err)
	}
	if _, err := ReconcileResidentJournal(filepath.Dir(transcript)); !errors.Is(err, ErrIncompatibleResidentJournal) {
		t.Fatalf("explicit reconciliation error = %v, want incompatible version", err)
	}
	if snapshots := manager.Snapshot(); len(snapshots) != 0 {
		t.Fatalf("snapshots = %#v", snapshots)
	}
	unchanged, err := os.ReadFile(transcript)
	if err != nil {
		t.Fatal(err)
	}
	if string(unchanged) != legacy {
		t.Fatal("Reconcile modified incompatible journal")
	}

	valid, err := OpenResidentJournal(root, "valid")
	if err != nil {
		t.Fatal(err)
	}
	spec.ID = "valid"
	if err := valid.Accept(spec, "keep discoverable"); err != nil {
		t.Fatal(err)
	}
	if err := valid.Close(); err != nil {
		t.Fatal(err)
	}
	corrupt, err := OpenResidentJournal(root, "corrupt")
	if err != nil {
		t.Fatal(err)
	}
	if err := corrupt.Close(); err != nil {
		t.Fatal(err)
	}
	for attempt := range 2 {
		errs := manager.Reconcile()
		if attempt == 0 {
			if len(errs) != 1 || !errors.Is(errs[0], ErrCorruptResidentJournal) {
				t.Fatalf("first Reconcile errors = %v, want corruption", errs)
			}
		} else if len(errs) != 0 {
			t.Fatalf("second Reconcile errors = %v", errs)
		}
		if snapshots := manager.Snapshot(); len(snapshots) != 1 || snapshots[0].ID != "valid" {
			t.Fatalf("snapshots = %#v, want valid sibling only", snapshots)
		}
	}
}

func TestResidentManagerReconcileMakesInterruptedJournalDiscoverableWithoutReplay(t *testing.T) {
	root := t.TempDir()
	journal, err := OpenResidentJournal(root, "recovered")
	if err != nil {
		t.Fatal(err)
	}
	spec := ResidentChildSpec{ID: "recovered", ParentSessionID: "parent-session", SessionID: "child-session", InitialTurnID: "turn-1", Provider: "openai", Model: "gpt-5", Required: true}
	if err := journal.Accept(spec, "do not replay"); err != nil {
		t.Fatal(err)
	}
	if err := journal.RecordTurnStarted(spec, spec.InitialTurnID); err != nil {
		t.Fatal(err)
	}
	if err := journal.Close(); err != nil {
		t.Fatal(err)
	}
	runs := 0
	manager := NewResidentManager(root, func(ResidentChildSpec, *ResidentJournal) (ResidentRuntime, error) {
		runs++
		return ResidentTurnRunner(func(context.Context, string) error { return nil }), nil
	})
	if errs := manager.Reconcile(); len(errs) != 0 {
		t.Fatalf("Reconcile errors = %v", errs)
	}
	if runs != 0 {
		t.Fatalf("factory ran %d times during reconciliation", runs)
	}
	snapshots := manager.Snapshot()
	if len(snapshots) != 1 || snapshots[0].State != ResidentInterrupted || !snapshots[0].Required || snapshots[0].ParentSessionID != spec.ParentSessionID {
		t.Fatalf("snapshots = %#v", snapshots)
	}
	if _, err := manager.Spawn(context.Background(), spec, "overwrite"); err == nil {
		t.Fatal("Spawn overwrote recovered journal")
	}
}

func TestResidentManagerReconcileDoesNotMutateForeignProcessJournal(t *testing.T) {
	if os.Getenv("ZUT_RESIDENT_MANAGER_HELPER") == "1" {
		root := os.Getenv("ZUT_RESIDENT_MANAGER_ROOT")
		journal, err := OpenResidentJournal(root, "foreign-process")
		if err != nil {
			t.Fatal(err)
		}
		spec := ResidentChildSpec{ID: "foreign-process", ParentSessionID: "foreign-parent", SessionID: "child-session", InitialTurnID: "turn-1", Provider: "openai", Model: "gpt-5"}
		if err := journal.Accept(spec, "active task"); err != nil {
			t.Fatal(err)
		}
		if err := journal.RecordTurnStarted(spec, spec.InitialTurnID); err != nil {
			t.Fatal(err)
		}
		if err := journal.appendSync(residentRecord{Version: residentJournalVersion, Type: residentRecordToolCall, Time: time.Now().UTC(), ToolID: "call-1", ToolName: "bash", ToolArgs: json.RawMessage(`{"command":"pwd"}`)}); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintln(os.Stdout, "ready")
		if _, err := bufio.NewReader(os.Stdin).ReadString('\n'); err != nil {
			t.Fatal(err)
		}
		if err := journal.appendSync(residentRecord{Version: residentJournalVersion, Type: residentRecordToolResult, Time: time.Now().UTC(), ToolID: "call-1", ToolResult: json.RawMessage(`{"Content":[{"text":"ok"}],"IsError":false}`)}); err != nil {
			t.Fatal(err)
		}
		if err := journal.RecordTurnFinished(spec, spec.InitialTurnID, nil); err != nil {
			t.Fatal(err)
		}
		if err := journal.Close(); err != nil {
			t.Fatal(err)
		}
		return
	}

	root := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestResidentManagerReconcileDoesNotMutateForeignProcessJournal$")
	defer func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
	}()
	cmd.Env = append(os.Environ(), "ZUT_RESIDENT_MANAGER_HELPER=1", "ZUT_RESIDENT_MANAGER_ROOT="+root)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ready, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	if ready != "ready\n" {
		t.Fatalf("helper readiness = %q", ready)
	}
	transcript := filepath.Join(root, "foreign-process", residentTranscriptName)
	before, err := os.ReadFile(transcript)
	if err != nil {
		t.Fatal(err)
	}

	observer := NewResidentManager(root, func(ResidentChildSpec, *ResidentJournal) (ResidentRuntime, error) {
		return ResidentTurnRunner(func(context.Context, string) error { return nil }), nil
	})
	if errs := observer.Reconcile(); len(errs) != 0 {
		t.Fatalf("Reconcile errors = %v", errs)
	}
	after, err := os.ReadFile(transcript)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Fatal("foreign reconciliation modified the transcript")
	}
	snapshot, ok := observer.SnapshotFor("foreign-process")
	if !ok || !snapshot.OwnedElsewhere || snapshot.State != ResidentRunning || snapshot.ParentSessionID != "foreign-parent" {
		t.Fatalf("foreign snapshot = %#v, found=%v", snapshot, ok)
	}
	if err := observer.Resume(context.Background(), "foreign-process", "follow up"); err == nil || !strings.Contains(err.Error(), "owned by another") {
		t.Fatalf("foreign Resume error = %v", err)
	}
	if _, err := observer.History("foreign-process", 1); err == nil || !strings.Contains(err.Error(), "owned by another") {
		t.Fatalf("foreign History error = %v", err)
	}
	if _, err := observer.HistoryPage("foreign-process", "", 1); err == nil || !strings.Contains(err.Error(), "owned by another") {
		t.Fatalf("foreign HistoryPage error = %v", err)
	}
	if _, err := observer.Result("foreign-process"); err == nil || !strings.Contains(err.Error(), "owned by another") {
		t.Fatalf("foreign Result error = %v", err)
	}
	if _, err := fmt.Fprintln(stdin); err != nil {
		t.Fatal(err)
	}
	if err := stdin.Close(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	if err := observer.Resume(context.Background(), "foreign-process", "follow up"); err != nil {
		t.Fatalf("Resume after owner exit: %v", err)
	}
	if err := observer.Stop(context.Background(), "foreign-process"); err != nil {
		t.Fatalf("Stop rebuilt child: %v", err)
	}
}

func TestResidentManagerExplicitlyResumesRecoveredChildWithoutReplayingTask(t *testing.T) {
	root := t.TempDir()
	journal, err := OpenResidentJournal(root, "resume-recovered")
	if err != nil {
		t.Fatal(err)
	}
	spec := ResidentChildSpec{ID: "resume-recovered", SessionID: "child-session", InitialTurnID: "old-turn", Provider: "openai", Model: "gpt-5"}
	if err := journal.Accept(spec, "old task must not replay"); err != nil {
		t.Fatal(err)
	}
	if err := journal.RecordTurnStarted(spec, spec.InitialTurnID); err != nil {
		t.Fatal(err)
	}
	if err := journal.Close(); err != nil {
		t.Fatal(err)
	}
	runs := make(chan string, 1)
	manager := NewResidentManager(root, func(got ResidentChildSpec, _ *ResidentJournal) (ResidentRuntime, error) {
		if got.SessionID != spec.SessionID {
			t.Fatalf("session = %q, want %q", got.SessionID, spec.SessionID)
		}
		return ResidentTurnRunner(func(_ context.Context, prompt string) error { runs <- prompt; return nil }), nil
	})
	defer manager.Close(context.Background())
	if errs := manager.Reconcile(); len(errs) != 0 {
		t.Fatalf("Reconcile = %v", errs)
	}
	if err := manager.Resume(context.Background(), spec.ID, "new explicit prompt"); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-runs:
		if got != "new explicit prompt" {
			t.Fatalf("runner prompt = %q", got)
		}
	case <-time.After(time.Second):
		t.Fatal("explicit resume did not run")
	}
}

func TestResidentManagerExplicitResumeReusesInterruptedWorktree(t *testing.T) {
	root := t.TempDir()
	journal, err := OpenResidentJournal(root, "resume-worktree")
	if err != nil {
		t.Fatal(err)
	}
	spec := ResidentChildSpec{ID: "resume-worktree", SessionID: "child-session", InitialTurnID: "old-turn", Provider: "openai", Model: "gpt-5", RepositoryRoot: "/repo", Workspace: "/prior-worktree", WorkspaceMode: WorkspaceWorktree}
	if err := journal.Accept(spec, "old task"); err != nil {
		t.Fatal(err)
	}
	if err := journal.RecordTurnStarted(spec, spec.InitialTurnID); err != nil {
		t.Fatal(err)
	}
	if err := journal.Close(); err != nil {
		t.Fatal(err)
	}
	workspace := &testResidentWorkspace{dir: "/prior-worktree", mode: WorkspaceWorktree}
	manager := NewResidentManagerWithWorkspace(root, 0, func(_ context.Context, req WorkspaceRequest) (WorkspaceHandle, error) {
		if req.ExistingPath != "/prior-worktree" {
			t.Fatalf("resume workspace request = %#v", req)
		}
		return workspace, nil
	}, func(ResidentChildSpec, *ResidentJournal) (ResidentRuntime, error) {
		return ResidentTurnRunner(func(context.Context, string) error { return nil }), nil
	})
	defer manager.Close(context.Background())
	if errs := manager.Reconcile(); len(errs) != 0 {
		t.Fatal(errs)
	}
	if err := manager.Resume(context.Background(), spec.ID, "resume"); err != nil {
		t.Fatal(err)
	}
}

func TestResidentManagerAppliesPositiveQueueTimeoutDurably(t *testing.T) {
	started := make(chan string, 2)
	release := make(chan struct{})
	manager := NewResidentManagerWithPolicy(t.TempDir(), SubagentPolicy{MaxConcurrent: 1, QueueTimeout: 20 * time.Millisecond}, func(spec ResidentChildSpec, _ *ResidentJournal) (ResidentRuntime, error) {
		return ResidentTurnRunner(func(_ context.Context, _ string) error {
			started <- spec.ID
			if spec.ID == "first" {
				<-release
			}
			return nil
		}), nil
	})
	defer manager.Close(context.Background())
	if _, err := manager.Spawn(context.Background(), ResidentChildSpec{ID: "first", SessionID: "first", Provider: "openai", Model: "gpt-5"}, "first"); err != nil {
		t.Fatalf("Spawn(first): %v", err)
	}
	select {
	case got := <-started:
		if got != "first" {
			t.Fatalf("first runner = %q, want first", got)
		}
	case <-time.After(time.Second):
		t.Fatal("first runner did not start")
	}
	if _, err := manager.Spawn(context.Background(), ResidentChildSpec{ID: "second", SessionID: "second", Provider: "openai", Model: "gpt-5"}, "second"); err != nil {
		t.Fatalf("Spawn(second): %v", err)
	}
	deadline := time.Now().Add(time.Second)
	for {
		result, err := manager.Result("second")
		if err == nil && result.State == ResidentFailed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("queued child did not record timeout: result=%#v err=%v", result, err)
		}
		time.Sleep(time.Millisecond)
	}
	select {
	case got := <-started:
		t.Fatalf("timed out child ran as %q", got)
	default:
	}
	close(release)
}

func TestResidentManagerNotifiesAcceptedObserverForFollowUps(t *testing.T) {
	manager := NewResidentManager(t.TempDir(), func(ResidentChildSpec, *ResidentJournal) (ResidentRuntime, error) {
		return ResidentTurnRunner(func(context.Context, string) error { return nil }), nil
	})
	defer manager.Close(context.Background())
	accepted := make(chan string, 2)
	manager.SetAcceptedObserver(func(_ ResidentChildSpec, _ string, prompt string) { accepted <- prompt })
	spec := ResidentChildSpec{ID: "observer", SessionID: "session", Provider: "openai", Model: "gpt-5"}
	if _, err := manager.Spawn(context.Background(), spec, "initial"); err != nil {
		t.Fatal(err)
	}
	if got := <-accepted; got != "initial" {
		t.Fatalf("initial observer prompt = %q", got)
	}
	if err := manager.Resume(context.Background(), spec.ID, "follow up"); err != nil {
		t.Fatal(err)
	}
	if got := <-accepted; got != "follow up" {
		t.Fatalf("follow-up observer prompt = %q", got)
	}
}

func TestResidentManagerReconcileReplacesStaleRecoveredSnapshots(t *testing.T) {
	root := t.TempDir()
	journal, err := OpenResidentJournal(root, "stale")
	if err != nil {
		t.Fatal(err)
	}
	spec := ResidentChildSpec{ID: "stale", SessionID: "child-session", Provider: "openai", Model: "gpt-5"}
	if err := journal.Accept(spec, "task"); err != nil {
		t.Fatal(err)
	}
	if err := journal.Close(); err != nil {
		t.Fatal(err)
	}
	manager := NewResidentManager(root, func(ResidentChildSpec, *ResidentJournal) (ResidentRuntime, error) { return nil, nil })
	if errs := manager.Reconcile(); len(errs) != 0 || len(manager.Snapshot()) != 1 {
		t.Fatalf("first Reconcile = %v, snapshots=%#v", errs, manager.Snapshot())
	}
	if err := os.RemoveAll(filepath.Join(root, "stale")); err != nil {
		t.Fatal(err)
	}
	if errs := manager.Reconcile(); len(errs) != 0 || len(manager.Snapshot()) != 0 {
		t.Fatalf("second Reconcile = %v, snapshots=%#v", errs, manager.Snapshot())
	}
}

func TestResidentManagerLimitsConcurrentTurnsGlobally(t *testing.T) {
	started := make(chan string, DefaultResidentConcurrency+1)
	release := make(chan struct{})
	manager := NewResidentManager(t.TempDir(), func(ResidentChildSpec, *ResidentJournal) (ResidentRuntime, error) {
		return ResidentTurnRunner(func(ctx context.Context, prompt string) error {
			started <- prompt
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}), nil
	})
	defer manager.Close(context.Background())

	for i := 0; i < DefaultResidentConcurrency+1; i++ {
		spec := ResidentChildSpec{ID: fmt.Sprintf("child-%d", i), SessionID: fmt.Sprintf("session-%d", i), Provider: "openai", Model: "gpt-5"}
		if _, err := manager.Spawn(context.Background(), spec, spec.ID); err != nil {
			t.Fatalf("Spawn(%d): %v", i, err)
		}
	}
	for i := 0; i < DefaultResidentConcurrency; i++ {
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("did not fill the default six slots")
		}
	}
	select {
	case extra := <-started:
		t.Fatalf("seventh turn started before a slot released: %q", extra)
	default:
	}
	close(release)
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("queued seventh turn did not start after a slot released")
	}
}

func TestResidentManagerQuarantinesOrphanToolResult(t *testing.T) {
	root := t.TempDir()
	journal, err := OpenResidentJournal(root, "orphan")
	if err != nil {
		t.Fatal(err)
	}
	spec := ResidentChildSpec{ID: "orphan", SessionID: "session", Provider: "openai", Model: "gpt-5"}
	if err := journal.Accept(spec, "review"); err != nil {
		t.Fatal(err)
	}
	if err := journal.appendSync(residentRecord{Version: residentJournalVersion, Type: residentRecordToolResult, ToolID: "missing", ToolResult: json.RawMessage(`{}`)}); err != nil {
		t.Fatal(err)
	}
	if err := journal.Close(); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, spec.ID)
	before, err := os.ReadFile(filepath.Join(dir, residentTranscriptName))
	if err != nil {
		t.Fatal(err)
	}
	manager := NewResidentManager(root, nil)
	t.Cleanup(func() { _ = manager.Close(context.Background()) })
	errs := manager.Reconcile()
	var quarantine *ResidentQuarantineError
	if len(errs) != 1 || !errors.Is(errs[0], ErrCorruptResidentJournal) || !errors.As(errs[0], &quarantine) || !strings.Contains(errs[0].Error(), "orphan tool result") {
		t.Fatalf("first Reconcile = %v", errs)
	}
	markerPath := filepath.Join(dir, residentQuarantineName)
	data, err := os.ReadFile(markerPath)
	if err != nil {
		t.Fatal(err)
	}
	var marker struct {
		Version int
		Time    time.Time
		Error   string
	}
	if err := json.Unmarshal(data, &marker); err != nil {
		t.Fatal(err)
	}
	if marker.Version != 1 || marker.Time.IsZero() || !strings.Contains(marker.Error, "orphan tool result") {
		t.Fatalf("marker = %+v", marker)
	}
	info, err := os.Stat(markerPath)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("marker mode = %v", info.Mode())
	}
	if errs := manager.Reconcile(); len(errs) != 0 {
		t.Fatalf("second Reconcile = %v", errs)
	}
	if _, ok := manager.SnapshotFor(spec.ID); ok {
		t.Fatal("quarantined child in snapshots")
	}
	if _, err := OpenResidentJournal(root, spec.ID); !errors.Is(err, ErrQuarantinedResidentJournal) {
		t.Fatalf("open = %v", err)
	}
	if err := manager.Resume(context.Background(), spec.ID, "retry"); err == nil {
		t.Fatal("resumed quarantined child")
	}
	after, err := os.ReadFile(filepath.Join(dir, residentTranscriptName))
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("quarantine changed transcript")
	}
}

func TestResidentManagerDoesNotQuarantineIOFailure(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "unreadable")
	// A directory in place of the transcript reliably fails even when run as root.
	if err := os.MkdirAll(filepath.Join(dir, residentTranscriptName), 0o700); err != nil {
		t.Fatal(err)
	}
	manager := NewResidentManager(root, nil)
	t.Cleanup(func() { _ = manager.Close(context.Background()) })
	for range 2 {
		errs := manager.Reconcile()
		if len(errs) != 1 || errors.Is(errs[0], ErrCorruptResidentJournal) {
			t.Fatalf("Reconcile = %v", errs)
		}
		if _, err := os.Stat(filepath.Join(dir, residentQuarantineName)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("I/O failure marker: %v", err)
		}
	}
}

func TestResidentMissingLeaseLeavesJournalUntouched(t *testing.T) {
	root := t.TempDir()
	id := oldResidentForPrune(t, root)
	path := filepath.Join(root, id, residentLeaseName)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	m := NewResidentManager(root, nil)
	errs := m.Reconcile()
	if len(errs) != 1 || !strings.Contains(errs[0].Error(), "missing owner.lock; journal left untouched") {
		t.Fatalf("reconcile: %v", errs)
	}
	_, historyErr := m.History(id, 1)
	_, resultErr := m.Result(id)
	for _, err := range []error{historyErr, resultErr} {
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected missing lease: %v", err)
		}
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("lease recreated: %v", err)
	}
}

func TestResidentScopeKeepsSpawnedHereAfterForeignLease(t *testing.T) {
	root := t.TempDir()
	started := make(chan struct{}, 1)
	manager := NewResidentManager(root, func(ResidentChildSpec, *ResidentJournal) (ResidentRuntime, error) {
		return ResidentTurnRunner(func(ctx context.Context, _ string) error {
			started <- struct{}{}
			<-ctx.Done()
			return ctx.Err()
		}), nil
	})
	defer manager.Close(context.Background())
	spec := ResidentChildSpec{ID: "handoff-child", SessionID: "child-session", ParentSessionID: "original-parent", Provider: "openai", Model: "gpt-5"}
	if _, err := manager.Spawn(context.Background(), spec, "initial"); err != nil {
		t.Fatal(err)
	}
	<-started
	if err := manager.Stop(context.Background(), spec.ID); err != nil {
		t.Fatal(err)
	}
	// Another host takes the lease before this manager reconciles.
	lease, err := acquireResidentLease(filepath.Join(root, spec.ID), false)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	if errs := manager.Reconcile(); len(errs) != 0 {
		t.Fatal(errs)
	}
	snapshot, ok := manager.ResolveScopedSnapshot([]string{"unrelated-session"}, spec.ID)
	if !ok || !snapshot.OwnedElsewhere {
		t.Fatalf("resolve after handoff = %#v, %v", snapshot, ok)
	}
	if got := manager.ScopedSnapshots([]string{"unrelated-session"}); len(got) != 1 || got[0].ID != spec.ID {
		t.Fatalf("scoped snapshots = %#v", got)
	}
}

func TestResolveScopedSnapshotRejectsAmbiguousPrefix(t *testing.T) {
	m := NewResidentManager(t.TempDir(), nil)
	for _, id := range []string{"resident-abcd", "resident-abef"} {
		m.recovered[id] = ResidentSnapshot{ID: id, ParentSessionID: "parent"}
	}
	if _, ok := m.ResolveScopedSnapshot([]string{"parent"}, "resident-ab"); ok {
		t.Fatal("ambiguous prefix resolved")
	}
}
