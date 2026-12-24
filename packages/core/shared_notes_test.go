package core

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/provider/providermocks"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// notesSource is a SharedNotes hook over a growing list of notes. Its cursor is
// the number of notes read.
type notesSource struct {
	notes   []string
	cursors []string
}

func (s *notesSource) read(_ context.Context, cursor string) (string, string) {
	s.cursors = append(s.cursors, cursor)
	read := 0
	if cursor != "" {
		_, _ = fmt.Sscan(cursor, &read)
	}
	if read >= len(s.notes) {
		return "", cursor
	}
	return "[Project notes]\n" + strings.Join(s.notes[read:], "\n"), fmt.Sprint(len(s.notes))
}

func notesAgent(notes ...string) (*Agent, *notesSource) {
	a := NewAgent(&compactLifecycleClient{}, "test-model", "system", Registry{})
	source := &notesSource{notes: notes}
	a.SharedNotes = source.read
	return a, source
}

func notesRows(messages []provider.Message) (rows []string) {
	for _, m := range messages {
		if isSharedNotesMessage(m) {
			rows = append(rows, m.Meta[sharedNotesCursorMeta]+"|"+strings.TrimPrefix(internalContextText(m), "[Project notes]\n"))
		}
	}
	return rows
}

func TestSharedNotesAreAppendedOnce(t *testing.T) {
	a, source := notesAgent()
	var appended []provider.Message
	a.OnMessageAppended = func(m provider.Message) { appended = append(appended, m) }
	a.appendSharedNotes(context.Background())
	require.Empty(t, a.Messages())

	source.notes = []string{"one"}
	a.appendSharedNotes(context.Background())
	a.appendSharedNotes(context.Background())
	source.notes = append(source.notes, "two")
	a.appendSharedNotes(context.Background())
	require.Equal(t, []string{"1|one", "2|two"}, notesRows(a.Messages()))
	require.Equal(t, []string{"", "", "1", "1"}, source.cursors)
	require.Equal(t, a.Messages(), appended)
}

func TestSharedNotesAreBounded(t *testing.T) {
	a, source := notesAgent(strings.Repeat("x", 2*maxTurnContextBytes))
	a.appendSharedNotes(context.Background())
	require.LessOrEqual(t, len(internalContextText(a.Messages()[0])), maxTurnContextBytes)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	source.notes = append(source.notes, "cancelled")
	a.appendSharedNotes(ctx)
	require.Len(t, a.Messages(), 1)
	a.appendSharedNotes(context.Background())
	require.Equal(t, "2|cancelled", notesRows(a.Messages())[1])
}

// Notes, parallel work and the host snapshot each keep their own change check.
func TestSharedNotesAndOtherContextsAreCheckedApart(t *testing.T) {
	a, source := notesAgent("one")
	a.RestoreMessages([]provider.Message{userRow("task")})
	key := "k1"
	a.SharedContext = func(context.Context) (string, string) { return "parallel " + key, key }
	host := "worktrees"
	step := func() {
		a.appendDynamicContext(host, "")
		a.appendSharedContext(context.Background())
		a.appendSharedNotes(context.Background())
	}
	count := func() (snapshots, work, notes int) {
		for _, m := range a.Messages() {
			switch {
			case isSharedNotesMessage(m):
				notes++
			case isSharedContextMessage(m):
				work++
			case isHostContextSnapshot(m):
				snapshots++
			}
		}
		return
	}
	requireCount := func(wantSnapshots, wantWork, wantNotes int) {
		t.Helper()
		snapshots, work, notes := count()
		require.Equal(t, []int{wantSnapshots, wantWork, wantNotes}, []int{snapshots, work, notes})
	}
	step()
	step()
	requireCount(1, 1, 1)
	source.notes = append(source.notes, "two")
	step()
	requireCount(1, 1, 2)
	key = "k2"
	step()
	requireCount(1, 2, 2)
	host = "new worktrees"
	step()
	requireCount(2, 2, 2)
}

// The first host snapshot still precedes the task when notes came first.
func TestSharedNotesDoNotCountAsHostSnapshot(t *testing.T) {
	a, _ := notesAgent("one")
	a.RestoreMessages([]provider.Message{userRow("task")})
	a.appendSharedNotes(context.Background())
	a.appendDynamicContext("host", "")
	require.True(t, isHostContextSnapshot(a.Messages()[0]))
}

func TestSharedNotesWaitForServerToolResume(t *testing.T) {
	a, source := notesAgent("one")
	a.SetServerAdvisor(&provider.NativeAdvisor{Model: "advisor"})
	a.RestoreMessages([]provider.Message{userRow("task"), {Role: provider.RoleAssistant, Content: []provider.Content{
		provider.ServerToolBlock{Provider: "anthropic", Kind: provider.ServerToolKindUse, ID: "srv-1"},
	}}})
	a.appendSharedNotes(context.Background())
	require.Empty(t, source.cursors)
	require.Len(t, a.Messages(), 2)
}

func TestCompactDropsSharedNotesAndStartsOver(t *testing.T) {
	a, source := notesAgent("SECRET-NOTE")
	client := a.Client.(*compactLifecycleClient)
	a.RestoreMessages([]provider.Message{userRow("first")})
	a.appendSharedNotes(context.Background())
	a.RestoreMessages(append(a.Messages(), userRow("second")))

	// The serialised request leaves the block out, and it is not kept.
	_, err := a.Compact(context.Background(), 1, nil)
	require.NoError(t, err)
	for _, m := range client.req.Messages {
		for _, content := range m.Content {
			require.NotContains(t, content.(provider.TextBlock).Text, "SECRET-NOTE")
		}
	}
	require.Empty(t, notesRows(a.Messages()))

	a.appendSharedNotes(context.Background())
	a.appendSharedNotes(context.Background())
	require.Equal(t, []string{"1|SECRET-NOTE"}, notesRows(a.Messages()))
	require.Equal(t, []string{"", "", "1"}, source.cursors)
}

// The cached request cannot drop the block, so it says to leave it out.
func TestCachedCompactionSkipsSharedNotes(t *testing.T) {
	client := providermocks.NewMockClient(t)
	client.EXPECT().Name().Return("test").Maybe()
	var requests []provider.Request
	client.EXPECT().Stream(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req provider.Request) (<-chan provider.Event, error) {
		requests = append(requests, req)
		text := "done"
		if len(requests) > 1 {
			text = strings.Join(compactionHeadings, "\n(none)\n") + "\n(none)\n" + cachedSummaryEnd
		}
		events := make(chan provider.Event, 3)
		events <- provider.EventTextDelta{Delta: text}
		events <- provider.EventUsage{Usage: provider.Usage{CacheReadTokens: 100}}
		events <- provider.EventDone{Stop: provider.StopEnd, Message: provider.Message{Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: text}}}}
		close(events)
		return events, nil
	})
	a := NewAgent(client, "test", "system", Registry{})
	source := &notesSource{notes: []string{"one"}}
	a.SharedNotes = source.read
	require.NoError(t, a.Prompt(context.Background(), "task", nil, nil))

	_, err := a.Compact(context.Background(), 1, nil)
	require.NoError(t, err)
	require.Len(t, requests, 2, "the cached request was accepted")
	sent := requests[1].Messages
	require.True(t, reflect.DeepEqual(requests[0].Messages, sent[:len(requests[0].Messages)]))
	prompt := textFromMessage(sent[len(sent)-1])
	require.Contains(t, prompt, sharedContextSummaryNote)
	require.Contains(t, prompt, `"[Project notes]"`)
	require.Empty(t, notesRows(a.Messages()))
}

func TestResumedTranscriptKeepsSharedNotesCursor(t *testing.T) {
	session, err := NewSession(t.TempDir(), "/workspace", "test", "test-model", "test")
	require.NoError(t, err)
	a, _ := notesAgent("one")
	a.OnMessageAppended = func(m provider.Message) { require.NoError(t, session.AppendMessage(m)) }
	a.OnTranscriptCompacted = func(m []provider.Message) { require.NoError(t, session.AppendCompaction(m)) }
	require.NoError(t, a.Prompt(context.Background(), "task", nil, nil))
	path := session.Path
	require.NoError(t, session.Close())

	opened, messages, err := OpenSession(path)
	require.NoError(t, err)
	defer opened.Close()
	require.Equal(t, []string{"1|one"}, notesRows(messages))
	resumed, source := notesAgent("one")
	resumed.RestoreMessages(messages)
	resumed.appendSharedNotes(context.Background())
	require.Equal(t, []string{"1"}, source.cursors)
	require.Len(t, resumed.Messages(), len(messages))
}

// Exports and side chats carry no notes, and they are not conversation.
func TestSharedNotesStayOutOfCopies(t *testing.T) {
	root := t.TempDir()
	parent, err := NewSession(root, "/work", "test", "model", "test")
	require.NoError(t, err)
	a, _ := notesAgent("SECRET-NOTE")
	a.OnMessageAppended = func(m provider.Message) { require.NoError(t, parent.AppendMessage(m)) }
	require.NoError(t, parent.AppendMessage(userRow("one")))
	a.appendSharedNotes(context.Background())
	require.NoError(t, parent.AppendMessage(userRow("two")))
	require.NoError(t, parent.Close())
	note := a.Messages()[0]
	require.True(t, IsSharedContextMessage(note))
	require.True(t, IsInternalContextMessage(note))
	require.NotContains(t, SerializeAdvisorMessages(a.Messages(), ""), "SECRET-NOTE")

	exported, err := ExportSession(parent.Path, filepath.Join(t.TempDir(), "out"))
	require.NoError(t, err)
	data, err := os.ReadFile(exported)
	require.NoError(t, err)
	require.NotContains(t, string(data), "SECRET-NOTE")

	side, err := BranchSessionChecked(WithoutSharedContext(t.Context()), parent.Path, root, "/work", "test", 3, false, nil, nil)
	require.NoError(t, err)
	snapshot, err := ReadSessionSnapshot(side)
	require.NoError(t, err)
	require.Empty(t, notesRows(snapshot.Messages))
	require.Len(t, snapshot.Messages, 2)
	require.Equal(t, 2, snapshot.Meta.ForkPoint)
}

// Over the steps of a turn, a note is added once and leaves each request a
// prefix of the next; a later one goes after the tool results.
func TestSharedNotesAcrossToolSteps(t *testing.T) {
	client := providermocks.NewMockClient(t)
	client.EXPECT().Name().Return("test").Maybe()
	source := &notesSource{notes: []string{"one"}}
	var requests []provider.Request
	client.EXPECT().Stream(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req provider.Request) (<-chan provider.Event, error) {
		requests = append(requests, req)
		n := len(requests)
		if n == 3 {
			source.notes = append(source.notes, "two")
		}
		message := provider.Message{Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: "done"}}}
		stop := provider.StopEnd
		if n < 4 {
			id := string(rune('a' + n))
			message.Content = []provider.Content{provider.ToolCallBlock{ID: id, Name: "echo", Arguments: json.RawMessage(`{"n":"` + id + `"}`)}}
			stop = provider.StopToolUse
		}
		events := make(chan provider.Event, 1)
		events <- provider.EventDone{Stop: stop, Message: message}
		close(events)
		return events, nil
	})
	tool := newMockTool(t)
	tool.EXPECT().Name().Return("echo").Maybe()
	tool.EXPECT().Description().Return("echo").Maybe()
	tool.EXPECT().Schema().Return(json.RawMessage(`{"type":"object"}`)).Maybe()
	tool.EXPECT().Execute(mock.Anything, mock.Anything, mock.Anything).Return(ToolResult{Content: []provider.Content{provider.TextBlock{Text: "ran"}}}, nil)
	a := NewAgent(client, "test", "system", NewRegistry(tool))
	a.SharedNotes = source.read
	require.NoError(t, a.Prompt(context.Background(), "task", nil, nil))

	require.Len(t, requests, 4)
	for i := 1; i < len(requests); i++ {
		previous := requests[i-1].Messages
		require.True(t, reflect.DeepEqual(previous, requests[i].Messages[:len(previous)]), "request %d rewrote its prefix", i+1)
	}
	require.Equal(t, []string{"1|one", "2|two"}, notesRows(a.Messages()))
	messages := a.Messages()
	require.True(t, isSharedNotesMessage(messages[1]), "the block follows the task")
	for i, m := range messages {
		if m.Role == provider.RoleTool {
			require.Equal(t, provider.RoleAssistant, messages[i-1].Role, "block between a call and its result")
		}
	}
}
