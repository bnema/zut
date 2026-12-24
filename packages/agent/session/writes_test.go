package session

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/bnema/zut/packages/agent/subagents"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func toolResult(id string, isError bool, paths ...string) core.EvToolResult {
	return core.EvToolResult{ID: id, Result: core.ToolResult{IsError: isError, Context: provider.ToolContext{Mutates: paths}}}
}

func writesController(t *testing.T, deps Deps) (*Controller, context.Context) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	c := NewController(ctx, deps)
	t.Cleanup(func() { cancel(); <-c.Done() })
	return c, ctx
}

func TestSessionWritesAreRecorded(t *testing.T) {
	cwd := t.TempDir()
	first, second := filepath.Join(cwd, "a.go"), filepath.Join(cwd, "sub", "b.go")
	for _, tc := range []struct {
		name  string
		event core.EvToolResult
		want  []string
	}{
		{"write", toolResult("call", false, first), []string{first}},
		{"error result with files", toolResult("call", true, first, second), []string{first, second}},
		{"relative path", toolResult("call", false, filepath.Join("sub", "b.go")), []string{second}},
		{"result without files", toolResult("call", false), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := newMockDirectoryLocal(t)
			c, _ := writesController(t, Deps{Directory: dir, CWD: cwd})
			if tc.want != nil {
				dir.EXPECT().RecordWrites(c.id, "", tc.want).Once()
			}
			c.recordToolWrites(cwd, tc.event)
		})
	}
}

func TestSessionWritesWithoutDirectory(t *testing.T) {
	c, _ := writesController(t, Deps{})
	c.recordToolWrites("", toolResult("call", false, "/a.go"))
}

func TestCodemodeWritesAreRecordedOnce(t *testing.T) {
	dir := newMockDirectoryLocal(t)
	c, _ := writesController(t, Deps{Directory: dir})
	path := filepath.Join(t.TempDir(), "a.go")
	dir.EXPECT().RecordWrites(c.id, "", []string{path}).Once()
	for _, ev := range []core.AgentEvent{
		core.EvToolCall{ID: "outer", Name: "codemode"},
		core.EvNestedToolStarted{ParentID: "outer", ID: "nested", Name: "write"},
		core.EvNestedToolResult{ParentID: "outer", ID: "nested", Name: "write"},
		toolResult("outer", false, path),
	} {
		c.recordToolWrites("", ev)
	}
}

func TestChildWritesDoNotWaitForTheActor(t *testing.T) {
	m := newMockResidentHostLocal(t)
	m.EXPECT().Revision().Return(0).Maybe()
	m.EXPECT().Snapshot().Return(nil).Maybe()
	m.EXPECT().SetAcceptedObserver(mock.Anything)
	m.EXPECT().SetCompletionObserver(mock.Anything)
	m.EXPECT().SetUpdateObserver(mock.Anything)
	var writes func(string, []string)
	removed := false
	m.EXPECT().SetWriteObserver(mock.Anything).Run(func(f func(string, []string)) {
		if f == nil {
			removed = true
			return
		}
		writes = f
	})
	dir := newMockDirectoryLocal(t)
	c, ctx := writesController(t, Deps{Directory: dir, ResidentManager: m, CWD: t.TempDir()})
	path := filepath.Join(t.TempDir(), "a.go")
	dir.EXPECT().RecordWrites(c.id, "child", []string{path}).Once()

	entered, release := make(chan struct{}), make(chan struct{})
	require.NoError(t, c.post(ctx, func() { close(entered); <-release }))
	<-entered
	// Returns while the actor is blocked. A relative path has no base here:
	// the manager owns the child's workspace.
	writes("child", []string{path, "relative.go"})
	close(release)

	require.NoError(t, c.Close(ctx, "test"))
	<-c.Done()
	require.True(t, removed)
}

func TestSpawnTitleReachesResidentSummary(t *testing.T) {
	m := newMockResidentHostLocal(t)
	m.EXPECT().Revision().Return(0).Maybe()
	var accepted func(subagents.ResidentChildSpec, string, string)
	m.EXPECT().SetAcceptedObserver(mock.Anything).Run(func(f func(subagents.ResidentChildSpec, string, string)) { accepted = f })
	m.EXPECT().SetCompletionObserver(mock.Anything)
	m.EXPECT().SetUpdateObserver(mock.Anything)
	m.EXPECT().SetWriteObserver(mock.Anything)
	m.EXPECT().Snapshot().Return([]subagents.ResidentSnapshot{
		{ID: "child", State: subagents.ResidentRunning},
		{ID: "recovered", State: subagents.ResidentRunning},
	})
	c, ctx := writesController(t, Deps{ResidentManager: m})
	events, err := c.Subscribe(ctx, 0)
	require.NoError(t, err)
	accepted(subagents.ResidentChildSpec{ID: "child", Title: "Add the spinner"}, "turn", "Work only in the worktree")
	var rows []ResidentSummary
	for len(rows) != 2 || rows[0].Title == "" {
		select {
		case ev := <-events:
			if info, ok := ev.Data.(InfoEvent); ok {
				rows = info.Info.Residents
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	require.Equal(t, "Add the spinner", rows[0].Title)
	require.Empty(t, rows[1].Title)
}
