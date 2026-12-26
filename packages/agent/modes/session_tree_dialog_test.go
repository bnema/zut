package modes

import (
	"context"
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/agent/session/sessiontest"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/tui"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestSessionTreeAsyncLoadOpensImmediatelyAndListsOldestFirst(t *testing.T) {
	d := newSessionTreeDialog()
	started := make(chan struct{})
	release := make(chan struct{})
	d.loadFamily = func(context.Context, string, string, string) ([]sessionTreeItem, error) {
		close(started)
		<-release
		return []sessionTreeItem{{label: "oldest"}, {label: "newest"}}, nil
	}

	events := d.OpenSessionFamilyAsync(context.Background(), "root", "cwd", "current", nil)
	if !d.Active() || !d.loading {
		t.Fatal("tree was not visible and loading immediately")
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("background tree loader did not start")
	}
	if len(d.items) != 0 {
		t.Fatalf("tree showed items before the loader released them: %#v", d.items)
	}

	close(release)
	if err := applySessionTreeLoads(d, events); err != nil {
		t.Fatalf("apply background tree load: %v", err)
	}
	if d.loading {
		t.Fatal("tree remained loading after its terminal event")
	}
	if got := []string{d.item(0).label, d.item(1).label}; !reflect.DeepEqual(got, []string{"oldest", "newest"}) {
		t.Fatalf("display order = %v, want oldest to newest like the chat", got)
	}
}

func TestSessionTreeAsyncLoadCancelsWhenClosed(t *testing.T) {
	d := newSessionTreeDialog()
	started := make(chan struct{})
	d.loadFamily = func(ctx context.Context, _, _, _ string) ([]sessionTreeItem, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	}

	events := d.OpenSessionFamilyAsync(context.Background(), "root", "cwd", "current", nil)
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("background tree loader did not start")
	}
	select {
	case event := <-events:
		if event.kind != sessionTreeLoadStarted {
			t.Fatalf("first load event = %v, want started", event.kind)
		}
		if err := d.ApplyLoad(event); err != nil {
			t.Fatalf("apply startup event: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("tree loader did not announce startup")
	}
	d.Close()
	if d.Active() {
		t.Fatal("Close left the tree active")
	}
	select {
	case _, ok := <-events:
		if ok {
			t.Fatal("canceled tree loader emitted an event")
		}
	case <-time.After(time.Second):
		t.Fatal("canceled tree loader did not stop")
	}
}

func TestSessionTreeTargetCarriesEffectiveBoundaryAndDraft(t *testing.T) {
	msgs := []provider.Message{
		treeTestMessage(provider.RoleUser, provider.TextBlock{Text: "first"}),
		treeTestMessage(provider.RoleAssistant, provider.TextBlock{Text: "answer"}),
		treeTestMessage(provider.RoleUser,
			provider.TextBlock{Text: "line one"},
			provider.ImageBlock{MimeType: "image/png", Data: []byte{1, 2}},
			provider.TextBlock{Text: "line two"}),
	}

	d := newSessionTreeDialog()
	if !d.OpenMessages(msgs) {
		t.Fatal("OpenMessages returned false")
	}
	d.cursor = 2
	act := d.HandleKey(tui.Key{Kind: tui.KeyEnter})
	if !act.Select {
		t.Fatal("enter did not select a target")
	}
	got := act.Target
	if got.SourcePath != "" || got.EffectiveIndex != 2 || got.SelectionBoundary != 2 {
		t.Fatalf("target indices/path = %+v", got)
	}
	if got.Role != provider.RoleUser || got.Boundary != sessionTreeMessageBoundary {
		t.Fatalf("target role/boundary = %+v", got)
	}
	if got.UserDraft != "line one\nline two" {
		t.Fatalf("user draft = %q", got.UserDraft)
	}
	// The scalar fields remain usable by the current integration layer.
	if act.MessageIdx != 2 || act.Role != provider.RoleUser || act.Prompt != got.UserDraft {
		t.Fatalf("legacy action fields = %+v", act)
	}
}

func TestSessionTreeRetainsPreCompactionMessagesAndHidesToolRows(t *testing.T) {
	root := t.TempDir()
	cwd := "/workspace/tree-history"
	session, err := core.NewSession(root, cwd, "test", "model", "test")
	if err != nil {
		t.Fatal(err)
	}
	for _, message := range []provider.Message{
		treeTestMessage(provider.RoleUser, provider.TextBlock{Text: "old prompt"}),
		treeTestMessage(provider.RoleAssistant, provider.TextBlock{Text: "old answer"}),
		{Role: provider.RoleAssistant, Content: []provider.Content{provider.ToolCallBlock{ID: "call-1", Name: "bash"}}},
		{Role: provider.RoleTool, Content: []provider.Content{provider.ToolResultBlock{CallID: "call-1", Content: []provider.Content{provider.TextBlock{Text: "tool output"}}}}},
		treeTestMessage(provider.RoleAssistant, provider.TextBlock{Text: "old final"}),
	} {
		if err := session.AppendMessage(message); err != nil {
			t.Fatal(err)
		}
	}
	if err := session.AppendCompaction([]provider.Message{
		{
			Role:    provider.RoleUser,
			Meta:    map[string]string{"compaction": "true"},
			Content: []provider.Content{provider.TextBlock{Text: "summary"}},
		},
		treeTestMessage(provider.RoleAssistant, provider.TextBlock{Text: "old final"}),
	}); err != nil {
		t.Fatal(err)
	}
	if err := session.AppendMessage(treeTestMessage(provider.RoleAssistant, provider.TextBlock{Text: "new answer"})); err != nil {
		t.Fatal(err)
	}
	if err := session.AppendMessage(provider.Message{
		Role:    provider.RoleUser,
		Meta:    map[string]string{shellEscapeMetaKey: "true"},
		Content: []provider.Content{provider.TextBlock{Text: "shell output"}},
	}); err != nil {
		t.Fatal(err)
	}
	path := session.Path
	if err := session.Close(); err != nil {
		t.Fatal(err)
	}

	d := newSessionTreeDialog()
	if !d.OpenSessionFamily(root, cwd, path) {
		t.Fatal("OpenSessionFamily returned false")
	}
	var oldPrompt, newAnswer *sessionTreeItem
	oldFinalRows := 0
	for idx := range d.items {
		item := &d.items[idx]
		if strings.Contains(item.label, "old prompt") {
			oldPrompt = item
		}
		if strings.Contains(item.label, "new answer") {
			newAnswer = item
		}
		if strings.Contains(item.label, "old final") {
			oldFinalRows++
		}
		if strings.Contains(item.label, "tool") || strings.Contains(item.label, "result") || strings.Contains(item.label, "summary") || strings.Contains(item.label, "shell output") {
			t.Fatalf("internal/tool row leaked into fork picker: %q", item.label)
		}
	}
	if oldPrompt == nil || !oldPrompt.target.Historical {
		t.Fatalf("old pre-compaction prompt target = %+v, want historical target", oldPrompt)
	}
	if newAnswer == nil || newAnswer.target.Historical {
		t.Fatalf("current answer target = %+v, want effective target", newAnswer)
	}
	if oldFinalRows != 1 {
		t.Fatalf("preserved compaction-tail row rendered %d times, want once", oldFinalRows)
	}
}

func TestSessionTreeOpensWithExtensionStateRows(t *testing.T) {
	root := t.TempDir()
	cwd := "/workspace/tree-extension-state"
	session, err := core.NewSession(root, cwd, "test", "model", "test")
	if err != nil {
		t.Fatal(err)
	}
	if err := session.AppendMessage(treeTestMessage(provider.RoleUser, provider.TextBlock{Text: "prompt"})); err != nil {
		t.Fatal(err)
	}
	if err := session.AppendExtensionState("tasked-phases", json.RawMessage(`{"version":1}`)); err != nil {
		t.Fatal(err)
	}
	if err := session.AppendMessage(treeTestMessage(provider.RoleAssistant, provider.TextBlock{Text: "answer"})); err != nil {
		t.Fatal(err)
	}
	path := session.Path
	if err := session.Close(); err != nil {
		t.Fatal(err)
	}

	d := newSessionTreeDialog()
	if !d.OpenSessionFamily(root, cwd, path) {
		t.Fatal("OpenSessionFamily returned false for a session with extension state")
	}
}

func TestSessionTreeHistoricalSelectionCreatesBranchFromOldSegment(t *testing.T) {
	root := t.TempDir()
	cwd := "/workspace/tree-history-branch"
	sess, err := core.NewSession(root, cwd, "test", "model", "test")
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.AppendMessage(treeTestMessage(provider.RoleUser, provider.TextBlock{Text: "old prompt"})); err != nil {
		t.Fatal(err)
	}
	if err := sess.AppendMessage(treeTestMessage(provider.RoleAssistant, provider.TextBlock{Text: "old answer"})); err != nil {
		t.Fatal(err)
	}
	if err := sess.AppendCompaction([]provider.Message{{
		Role:    provider.RoleUser,
		Meta:    map[string]string{"compaction": "true"},
		Content: []provider.Content{provider.TextBlock{Text: "summary"}},
	}}); err != nil {
		t.Fatal(err)
	}
	if err := sess.AppendMessage(treeTestMessage(provider.RoleAssistant, provider.TextBlock{Text: "new answer"})); err != nil {
		t.Fatal(err)
	}
	path := sess.Path
	if err := sess.Close(); err != nil {
		t.Fatal(err)
	}

	d := newSessionTreeDialog()
	if !d.OpenSessionFamily(root, cwd, path) {
		t.Fatal("OpenSessionFamily returned false")
	}
	var target sessionTreeTarget
	found := false
	for _, item := range d.items {
		if strings.Contains(item.label, "old answer") {
			target = item.target
			found = true
			break
		}
	}
	if !found || !target.Historical {
		t.Fatalf("old target = %+v, found=%v", target, found)
	}

	// Historical rows ask the daemon to fork the selected historical era;
	// the daemon retains ownership of branch policy and materialization.
	i, _, client, _ := newTreePortInteractiveAt(t, root, cwd, path)
	nextPort := sessiontest.NewPort(t)
	var createdSpec session.CreateSpec
	client.EXPECT().Create(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, spec session.CreateSpec) (session.Info, error) {
		createdSpec = spec
		return session.Info{ID: "branch"}, nil
	}).Once()
	client.EXPECT().Attach(mock.Anything, session.ID("branch")).Return(nextPort, nil).Once()
	nextPort.MockStatePort.EXPECT().Snapshot(mock.Anything).Return(session.Snapshot{Info: session.Info{ID: "branch", CWD: cwd, Run: session.RunStateIdle}}, nil).Once()
	nextPort.MockStatePort.EXPECT().Subscribe(mock.Anything, mock.Anything).Return(make(chan session.Event), nil).Once()
	i.applySessionTreeTarget(target, 1)
	awaitSessionSwitch(t, i)
	if createdSpec.ResumePath != "" || createdSpec.Fork == nil {
		t.Fatalf("historical selection spec = %+v, want daemon fork", createdSpec)
	}
	fork := createdSpec.Fork
	if fork.ParentPath != path || !fork.Hidden || fork.HistorySegment == nil || *fork.HistorySegment != target.HistorySegment || fork.UpToMessage != 2 {
		t.Fatalf("historical fork = %+v, want old segment through answer", fork)
	}

}

func TestSessionTreeUsesCurrentFamilyAndNoRootFallback(t *testing.T) {
	root := t.TempDir()
	cwd := "/workspace/current-family"
	first := newTreeTestSession(t, root, cwd, []provider.Message{
		treeTestMessage(provider.RoleUser, provider.TextBlock{Text: "unrelated root"}),
	})
	unrelatedFile, err := os.OpenFile(first, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := unrelatedFile.WriteString("{unrelated corruption}\n"); err != nil {
		_ = unrelatedFile.Close()
		t.Fatal(err)
	}
	if err := unrelatedFile.Close(); err != nil {
		t.Fatal(err)
	}
	current := newTreeTestSession(t, root, cwd, []provider.Message{
		treeTestMessage(provider.RoleUser, provider.TextBlock{Text: "current root"}),
	})

	d := newSessionTreeDialog()
	if !d.OpenSessionFamily(root, cwd, current) {
		t.Fatal("OpenSessionFamily returned false")
	}
	for _, item := range d.items {
		if item.path != current {
			t.Fatalf("item from unrelated family: %+v (first root %q)", item, first)
		}
	}
	if !d.Active() {
		t.Fatal("dialog is not active")
	}
	oldItems := append([]sessionTreeItem(nil), d.items...)
	if d.OpenSessionFamily(root, cwd, t.TempDir()+"/not-a-session.jsonl") {
		t.Fatal("missing current path selected a forest root")
	}
	if !d.Active() || len(d.items) != len(oldItems) || d.items[0].path != oldItems[0].path {
		t.Fatal("failed open changed the active dialog")
	}
}

func TestSessionTreeShowsEmptyAndDetachedBoundaries(t *testing.T) {
	root := t.TempDir()
	cwd := "/workspace/stale-compaction"
	parent := newTreeTestSession(t, root, cwd, []provider.Message{
		treeTestMessage(provider.RoleUser, provider.TextBlock{Text: "one"}),
		treeTestMessage(provider.RoleAssistant, provider.TextBlock{Text: "two"}),
		treeTestMessage(provider.RoleUser, provider.TextBlock{Text: "three"}),
	})

	// Both children are created against the old effective parent. The first
	// has no post-fork rows; the second's fork point becomes stale after the
	// parent is compacted to one message.
	emptyChild, err := core.BranchSessionHidden(parent, root, cwd, "test", 1)
	if err != nil {
		t.Fatal(err)
	}
	staleChild, err := core.BranchSessionHidden(parent, root, cwd, "test", 3)
	if err != nil {
		t.Fatal(err)
	}
	parentSession, _, err := core.OpenSession(parent)
	if err != nil {
		t.Fatal(err)
	}
	if err := parentSession.AppendCompaction([]provider.Message{
		treeTestMessage(provider.RoleUser, provider.TextBlock{Text: "compacted"}),
	}); err != nil {
		t.Fatal(err)
	}
	if err := parentSession.Close(); err != nil {
		t.Fatal(err)
	}

	d := newSessionTreeDialog()
	if !d.OpenSessionFamily(root, cwd, parent) {
		t.Fatal("OpenSessionFamily returned false after compaction")
	}
	var empty, detached *sessionTreeItem
	staleMessageRows := 0
	for i := range d.items {
		item := &d.items[i]
		switch {
		case item.target.IsEmptyBoundary() && item.path == emptyChild:
			empty = item
		case item.target.IsDetachedBoundary() && item.path == staleChild:
			detached = item
		case item.path == staleChild && !item.target.IsBoundary():
			staleMessageRows++
		}
	}
	if empty == nil || detached == nil {
		t.Fatalf("boundaries missing from tree: empty=%v detached=%v items=%+v", empty != nil, detached != nil, d.items)
	}
	if staleMessageRows != 3 {
		t.Fatalf("detached branch rendered %d message rows, want its complete snapshot (3)", staleMessageRows)
	}
	if empty.target.SelectionBoundary != 1 || detached.target.SelectionBoundary != 3 {
		t.Fatalf("boundary indices = empty %+v detached %+v", empty.target, detached.target)
	}
	if !strings.Contains(strings.ToLower(empty.label), "empty") || !strings.Contains(strings.ToLower(detached.label), "detached") {
		t.Fatalf("boundary labels = %q / %q", empty.label, detached.label)
	}
}

func TestSessionTreePreflightIsAtomicOnMalformedFamilyMember(t *testing.T) {
	root := t.TempDir()
	cwd := "/workspace/atomic-tree"
	parent := newTreeTestSession(t, root, cwd, []provider.Message{
		treeTestMessage(provider.RoleUser, provider.TextBlock{Text: "parent"}),
	})
	child, err := core.BranchSessionHidden(parent, root, cwd, "test", 1)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(child, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("{not valid json}\n"); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	d := newSessionTreeDialog()
	if !d.OpenMessages([]provider.Message{treeTestMessage(provider.RoleUser, provider.TextBlock{Text: "keep"})}) {
		t.Fatal("failed to seed dialog")
	}
	before := append([]sessionTreeItem(nil), d.items...)
	if d.OpenSessionFamily(root, cwd, parent) {
		t.Fatal("malformed family member passed preflight")
	}
	if !d.Active() || len(d.items) != len(before) || d.items[0].label != before[0].label {
		t.Fatalf("preflight failure changed dialog: active=%v items=%+v", d.Active(), d.items)
	}
}

func TestSanitizeSessionTreeTextPreservesTextAfterNonOSCExit(t *testing.T) {
	input := "before\x1bM and \x1b(B after \x1b]0;window title\a tail"
	if got, want := sanitizeSessionTreeText(input), "beforeM and (B after tail"; got != want {
		t.Fatalf("sanitizeSessionTreeText = %q, want %q", got, want)
	}
}

func TestSessionTreeRenderAndPagingAreWidthAndHeightSafe(t *testing.T) {
	msgs := make([]provider.Message, 0, 20)
	for i := 0; i < 20; i++ {
		msgs = append(msgs, treeTestMessage(provider.RoleUser,
			provider.TextBlock{Text: strings.Repeat("界", 4) + " long row"}))
	}
	d := newSessionTreeDialog()
	d.MaxRows = 2
	if !d.OpenMessages(msgs) {
		t.Fatal("OpenMessages returned false")
	}
	if got := d.HandleKey(tui.Key{Kind: tui.KeyPageUp}); got.Select || d.cursor != 17 {
		t.Fatalf("page up cursor = %d, action=%+v", d.cursor, got)
	}
	for _, width := range []int{0, 1, 7, 17} {
		for _, line := range d.Render(tui.Theme{}, width) {
			if got := sessionTreeANSIWidth(line); got > width {
				t.Fatalf("width %d rendered %d cells: %q", width, got, line)
			}
		}
	}
	if d.viewTop < 0 || d.viewTop+d.MaxRows > len(d.items) {
		t.Fatalf("invalid viewport top=%d rows=%d items=%d", d.viewTop, d.MaxRows, len(d.items))
	}
}

// The checked-out session's context gauge comes from its snapshot, zero
// included, never from the session that was left.
func TestSessionTreeCheckoutRefreshesLastTurnUsageIncludingZero(t *testing.T) {
	root := t.TempDir()
	cwd := "/workspace/tree-usage"
	path := newTreeTestSession(t, root, cwd, []provider.Message{
		treeTestMessage(provider.RoleUser, provider.TextBlock{Text: "question"}),
		treeTestMessage(provider.RoleAssistant, provider.TextBlock{Text: "answer"}),
	})
	target := sessionTreeTarget{
		SourcePath:        path,
		EffectiveIndex:    1,
		SelectionBoundary: 2,
		Role:              provider.RoleAssistant,
	}
	for _, used := range []int{31, 0} {
		i, _, client, _ := newTreePortInteractiveAt(t, root, cwd, path)
		i.mu.Lock()
		i.lastCtxInput = 99
		i.mu.Unlock()
		nextPort := sessiontest.NewPort(t)
		client.EXPECT().Create(mock.Anything, mock.Anything).Return(session.Info{ID: "branch"}, nil).Once()
		client.EXPECT().Attach(mock.Anything, session.ID("branch")).Return(nextPort, nil).Once()
		nextPort.MockStatePort.EXPECT().Snapshot(mock.Anything).Return(session.Snapshot{Info: session.Info{ID: "branch", CWD: cwd, Run: session.RunStateIdle, ContextUsed: used}}, nil).Once()
		nextPort.MockStatePort.EXPECT().Subscribe(mock.Anything, mock.Anything).Return(make(chan session.Event), nil).Once()
		i.applySessionTreeTarget(target, 1)
		awaitSessionSwitch(t, i)
		if i.lastCtxInput != used {
			t.Fatalf("checked-out context usage = %d, want %d", i.lastCtxInput, used)
		}
	}
}

// newTreePortInteractiveAt attaches to an idle session already stored at path.
func newTreePortInteractiveAt(t *testing.T, root, cwd, path string) (*Interactive, *sessiontest.Port, *mockSessionClient, string) {
	t.Helper()
	port := sessiontest.NewPort(t)
	port.MockStatePort.EXPECT().Snapshot(mock.Anything).Return(session.Snapshot{
		Info: session.Info{ID: "original", CWD: cwd, SessionPath: path, Run: session.RunStateIdle},
		Seq:  1,
	}, nil).Once()
	port.MockStatePort.EXPECT().Subscribe(mock.Anything, uint64(1)).Return(make(chan session.Event), nil).Once()
	client := newMockSessionClient(t)
	i := NewInteractive(InteractiveConfig{Port: port, Client: client, SessionsRoot: root})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	i.runCtx = ctx
	require.NoError(t, i.attachPort(ctx))
	return i, port, client, path
}

// awaitSessionSwitch applies the pending switch result on the test goroutine.
func awaitSessionSwitch(t *testing.T, i *Interactive) {
	t.Helper()
	drainLoopCall(t, i)
	select {
	case res := <-i.sessionResults:
		require.NoError(t, res.err)
		i.applySessionResult(context.Background(), res)
	case <-time.After(5 * time.Second):
		t.Fatal("session switch did not complete")
	}
}

func TestSessionTreeEnterBranchesUnlessAtEnd(t *testing.T) {
	for _, tc := range []struct {
		name       string
		item       sessionTreeItem
		wantSelect bool
	}{
		{"current reply at the end", sessionTreeItem{role: provider.RoleAssistant, current: true, atEnd: true}, false},
		{"current reply before hidden messages", sessionTreeItem{role: provider.RoleAssistant, current: true}, true},
		{"empty current session", sessionTreeItem{current: true, atEnd: true, target: sessionTreeTarget{Boundary: sessionTreeEmptyBoundary}}, false},
		{"current user message is edited", sessionTreeItem{role: provider.RoleUser, current: true}, true},
		{"earlier reply", sessionTreeItem{role: provider.RoleAssistant}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newSessionTreeDialog()
			d.active = true
			d.items = []sessionTreeItem{tc.item}
			act := d.HandleKey(tui.Key{Kind: tui.KeyEnter})
			if act.Select != tc.wantSelect || act.Close == tc.wantSelect {
				t.Fatalf("action = %+v, want select %v", act, tc.wantSelect)
			}
			if d.Active() {
				t.Fatal("dialog still open after enter")
			}
		})
	}
}

func TestSessionTreeAtEndCountsHiddenMessages(t *testing.T) {
	user := treeTestMessage(provider.RoleUser, provider.TextBlock{Text: "question"})
	reply := treeTestMessage(provider.RoleAssistant, provider.TextBlock{Text: "reply"})
	shell := treeTestMessage(provider.RoleUser, provider.TextBlock{Text: "make output"})
	shell.Meta = map[string]string{shellEscapeMetaKey: "true"}
	for _, tc := range []struct {
		name string
		msgs []provider.Message
		want bool
	}{
		{"reply is last", []provider.Message{user, reply}, true},
		{"shell output follows the reply", []provider.Message{user, reply, shell}, false},
		{"user message is last", []provider.Message{user}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			items := buildSessionTreeItems("/s.jsonl", tc.msgs, 0, true)
			last := items[len(items)-1]
			if !last.current || last.atEnd != tc.want {
				t.Fatalf("last row current=%v atEnd=%v, want atEnd %v", last.current, last.atEnd, tc.want)
			}
		})
	}
	if items := buildSessionTreeItems("/s.jsonl", []provider.Message{user, reply}, 0, false); items[1].atEnd {
		t.Fatal("row of another session marked as the end of the current one")
	}
}

func treeTestMessage(role provider.Role, content ...provider.Content) provider.Message {
	return provider.Message{Role: role, Content: content, Time: time.Unix(1, 0)}
}

func newTreeTestSession(t *testing.T, root, cwd string, msgs []provider.Message) string {
	t.Helper()
	sess, err := core.NewSession(root, cwd, "test", "model", "test")
	if err != nil {
		t.Fatal(err)
	}
	for _, msg := range msgs {
		if err := sess.AppendMessage(msg); err != nil {
			_ = sess.Close()
			t.Fatal(err)
		}
	}
	if err := sess.Close(); err != nil {
		t.Fatal(err)
	}
	return sess.Path
}

func TestSessionTreePreviewEntriesShowOldestFirstAndKeepTheCursor(t *testing.T) {
	d := newSessionTreeDialog()
	d.active, d.loading, d.loadGeneration = true, true, 1
	entry := func(label string) sessionTreeLoadEvent {
		return sessionTreeLoadEvent{kind: sessionTreeLoadEntry, generation: 1, item: sessionTreeItem{label: label}}
	}
	labels := func() []string {
		var out []string
		for i := range d.items {
			out = append(out, d.item(i).label)
		}
		return out
	}
	require.NoError(t, d.ApplyLoad(entry("c")))
	require.NoError(t, d.ApplyLoad(entry("b")))
	require.Equal(t, []string{"b", "c"}, labels())
	require.Equal(t, 1, d.cursor, "the cursor starts on the newest row")

	d.HandleKey(tui.Key{Kind: tui.KeyUp})
	require.Equal(t, "b", d.item(d.cursor).label)
	require.NoError(t, d.ApplyLoad(entry("a")))
	require.Equal(t, []string{"a", "b", "c"}, labels())
	require.Equal(t, "b", d.item(d.cursor).label, "an older row loading above keeps the picked row")

	act := d.HandleKey(tui.Key{Kind: tui.KeyEnter})
	require.True(t, act.Select)

	// On the newest row, the finished family selects the current row.
	d.active, d.loading = true, true
	d.cursor = len(d.items) - 1
	full := []sessionTreeItem{{label: "x"}, {label: "y", current: true}, {label: "z"}}
	require.NoError(t, d.ApplyLoad(sessionTreeLoadEvent{kind: sessionTreeLoadFinished, generation: 1, items: full}))
	require.False(t, d.newestFirst)
	require.Equal(t, []string{"x", "y", "z"}, labels())
	require.Equal(t, 1, d.cursor)

	// A row picked during the preview stays picked.
	target := func(i int) sessionTreeTarget { return sessionTreeTarget{SourcePath: "s", EffectiveIndex: i} }
	d.items, d.newestFirst, d.active, d.loading = nil, false, true, true
	for _, i := range []int{3, 2} {
		require.NoError(t, d.ApplyLoad(sessionTreeLoadEvent{kind: sessionTreeLoadEntry, generation: 1, item: sessionTreeItem{label: "p", target: target(i)}}))
	}
	d.HandleKey(tui.Key{Kind: tui.KeyUp})
	require.Equal(t, target(2), d.item(d.cursor).target)
	family := []sessionTreeItem{{target: target(1)}, {target: target(2)}, {target: target(3), current: true}}
	require.NoError(t, d.ApplyLoad(sessionTreeLoadEvent{kind: sessionTreeLoadFinished, generation: 1, items: family}))
	require.Equal(t, 1, d.cursor, "the picked row survives the family replacing the preview")
}

func TestSessionTreeRowColorsMetadataApartFromText(t *testing.T) {
	th := tui.Dark
	when := time.Date(2026, 11, 24, 14, 32, 5, 0, time.Local)
	it := sessionTreeItem{role: provider.RoleAssistant, text: "the reply", when: when, current: true}
	row := renderSessionTreeRow(th, it, 80, false, true)
	require.Equal(t, "  zut  11-24 14:32:05  the reply  current", stripANSIBytes(row))
	require.Contains(t, row, th.FGColor(th.Assistant, "zut"))
	require.Contains(t, row, th.FGColor(th.DimColor(th.Muted, 40), "  11-24 14:32:05"))
	require.Contains(t, row, th.FGColor(th.FG, "the reply"))

	user := renderSessionTreeRow(th, sessionTreeItem{role: provider.RoleUser, text: "ask", when: when}, 80, false, true)
	require.Contains(t, user, th.FGColor(th.User, "you"))
	// An unknown time keeps the text column aligned.
	untimed := stripANSIBytes(renderSessionTreeRow(th, sessionTreeItem{role: provider.RoleUser, text: "ask"}, 80, false, true))
	require.Equal(t, strings.Index(stripANSIBytes(user), "ask"), strings.Index(untimed, "ask"))
	for _, w := range []int{0, 1, 5, 12, 30, 80} {
		for _, show := range []bool{true, false} {
			require.LessOrEqual(t, sessionTreeANSIWidth(renderSessionTreeRow(th, it, w, true, show)), max(w, 0))
			require.LessOrEqual(t, sessionTreeANSIWidth(renderSessionTreeRow(th, it, w, false, show)), max(w, 0))
		}
	}

	// The dialog drops the time on every row when one row would get too
	// little text, so the text column lines up.
	d := newSessionTreeDialog()
	d.activate([]sessionTreeItem{
		{role: provider.RoleUser, text: "ask", when: when},
		{role: provider.RoleAssistant, text: "reply", when: when, current: true, depth: 2},
	}, 1)
	wide := stripANSIBytes(strings.Join(d.Render(th, 80), "\n"))
	require.Contains(t, wide, "11-24 14:32:05")
	narrow := strings.Split(stripANSIBytes(strings.Join(d.Render(th, 32), "\n")), "\n")
	require.NotContains(t, strings.Join(narrow, "\n"), "14:32")
	var cols []int
	for _, l := range narrow {
		if i := strings.Index(l, "ask"); i >= 0 {
			cols = append(cols, i)
		}
		if i := strings.Index(l, "reply"); i >= 0 {
			cols = append(cols, i-4) // reply is indented two levels deeper
		}
	}
	require.Len(t, cols, 2)
	require.Equal(t, cols[0], cols[1])
}

// Forking at a pin-expanded prompt drafts what the user typed, not the
// preloaded skill bodies.
func TestCompleteUserDraftUsesRawPinnedPrompt(t *testing.T) {
	msg := provider.Message{
		Role:    provider.RoleUser,
		Content: []provider.Content{provider.TextBlock{Text: "<pinned skill bodies>\n\nreview this"}},
		Meta:    map[string]string{session.SkillPinsRawMetaKey: "review this"},
	}
	if got := completeUserDraft(msg); got != "review this" {
		t.Fatalf("draft = %q, want raw prompt", got)
	}
}

func TestCompactionTailIndicesSkipsRetainedContextHeader(t *testing.T) {
	text := func(role provider.Role, s string) provider.Message {
		return provider.Message{Role: role, Content: []provider.Content{provider.TextBlock{Text: s}}}
	}
	tail := text(provider.RoleAssistant, "kept answer")
	retained := text(provider.RoleDeveloper, "## Active rules")
	retained.Meta = map[string]string{"retained_context": "true"}
	internal := text(provider.RoleDeveloper, "clock")
	internal.Meta = map[string]string{"internal_context": "true"}
	summary := text(provider.RoleUser, "## Context Summary (compacted)\n\nsummary")
	summary.Meta = map[string]string{"compaction": "true"}
	// Compaction marks kept tail rows; the mark must not hide the duplicate.
	covered := tail
	covered.Meta = map[string]string{"retained_covered": "true"}
	segments := []core.SessionHistorySegment{
		{Messages: []provider.Message{text(provider.RoleUser, "old"), tail}},
		{Compacted: true, Messages: []provider.Message{internal, retained, summary, covered, text(provider.RoleUser, "new")}},
	}
	got := compactionTailIndices(segments, 1)
	if len(got) != 1 || !got[3] {
		t.Fatalf("skip = %v, want the duplicated tail at index 3", got)
	}
}

func TestCompactionTailIndicesMatchesTaggedAndRecoveredRows(t *testing.T) {
	summary := provider.Message{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "## Context Summary (compacted)\n\nsummary"}}, Meta: map[string]string{"compaction": "true"}}
	next := provider.Message{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "new"}}}
	cover := func(msg provider.Message) provider.Message {
		meta := map[string]string{core.RetainedCoveredMetaKey: "true"}
		for k, v := range msg.Meta {
			meta[k] = v
		}
		msg.Meta = meta
		return msg
	}
	tagged := provider.Message{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "/skill:tdd go"}}, Meta: core.WithInvokedSkills(nil, []core.RetainedSkill{{Name: "tdd", Path: "/tdd"}})}
	plain := provider.Message{Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: "kept answer"}}}
	for name, prior := range map[string]provider.Message{
		"tagged prompt kept by its first compaction": tagged,
		"row kept across consecutive compactions":    cover(plain),
	} {
		t.Run(name, func(t *testing.T) {
			segments := []core.SessionHistorySegment{
				{Compacted: true, Messages: []provider.Message{summary, prior}},
				{Compacted: true, Messages: []provider.Message{summary, cover(prior), next}},
			}
			if got := compactionTailIndices(segments, 1); len(got) != 1 || !got[1] {
				t.Fatalf("skip = %v, want the duplicated tail at index 1", got)
			}
		})
	}
}
