package core

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/provider/providermocks"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// sharedSource is a SharedContext hook whose answer the test changes.
type sharedSource struct{ text, key string }

func (s *sharedSource) context(context.Context) (string, string) { return s.text, s.key }

func sharedAgent() (*Agent, *sharedSource) {
	a := NewAgent(&compactLifecycleClient{}, "test-model", "system", Registry{})
	source := &sharedSource{}
	a.SharedContext = source.context
	return a, source
}

func sharedRows(messages []provider.Message) (rows []string) {
	for _, m := range messages {
		if isSharedContextMessage(m) {
			rows = append(rows, m.Meta[sharedContextKeyMeta]+"|"+internalContextText(m))
		}
	}
	return rows
}

func TestSharedContextFollowsItsKey(t *testing.T) {
	a, source := sharedAgent()
	step := func(text, key string, want ...string) {
		t.Helper()
		source.text, source.key = text, key
		a.appendSharedContext(context.Background())
		require.Equal(t, want, sharedRows(a.Messages()))
	}
	gone := "|" + noSharedContextText
	step("", "k0")
	step("one", "", "|one")
	step("one changed", "", "|one")
	step("", "", "|one")
	step("two", "k2", "|one", "k2|two")
	step("two changed", "k2", "|one", "k2|two")
	step("", "ignored", "|one", "k2|two", gone)
	step("", "", "|one", "k2|two", gone)
	step("three", "k3", "|one", "k2|two", gone, "k3|three")
	step("two", "k2", "|one", "k2|two", gone, "k3|three", "k2|two")
}

func TestSharedContextFirstBlockNeedsNoKey(t *testing.T) {
	a, source := sharedAgent()
	source.text = "one"
	var appended []provider.Message
	a.OnMessageAppended = func(m provider.Message) { appended = append(appended, m) }
	a.appendSharedContext(context.Background())
	require.Equal(t, a.Messages(), appended)
	require.Equal(t, []string{"|one"}, sharedRows(appended))
}

func TestSharedContextIsBoundedAndSkipsCancelledLookup(t *testing.T) {
	a, source := sharedAgent()
	source.text, source.key = strings.Repeat("x", 2*maxTurnContextBytes), "k"
	a.appendSharedContext(context.Background())
	require.LessOrEqual(t, len(internalContextText(a.Messages()[0])), maxTurnContextBytes)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	source.text = ""
	a.appendSharedContext(ctx)
	require.Len(t, a.Messages(), 1)
}

// Neither block makes the other look changed.
func TestSharedAndHostContextAreCheckedApart(t *testing.T) {
	a, source := sharedAgent()
	a.RestoreMessages([]provider.Message{{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "task"}}}})
	snapshots := func() (out []string) {
		for _, m := range a.Messages() {
			if isHostContextSnapshot(m) {
				out = append(out, internalContextText(m))
			}
		}
		return out
	}
	step := func(host, key string) {
		source.text, source.key = "parallel "+key, key
		a.appendDynamicContext(host, "")
		a.appendSharedContext(context.Background())
	}
	step("worktrees", "k1")
	step("worktrees", "k1")
	step("worktrees", "k2")
	require.Equal(t, []string{"worktrees"}, snapshots())
	require.Len(t, sharedRows(a.Messages()), 2)
	step("new worktrees", "k2")
	require.Equal(t, []string{"worktrees", "new worktrees"}, snapshots())
	require.Len(t, sharedRows(a.Messages()), 2)
}

// The first host snapshot still precedes the task when a shared block came
// first.
func TestSharedContextDoesNotCountAsHostSnapshot(t *testing.T) {
	a, source := sharedAgent()
	a.RestoreMessages([]provider.Message{{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "task"}}}})
	source.text = "parallel"
	a.appendSharedContext(context.Background())
	a.appendDynamicContext("host", "")
	require.True(t, isHostContextSnapshot(a.Messages()[0]))
}

func TestSharedContextWaitsForServerToolResume(t *testing.T) {
	a, source := sharedAgent()
	a.SetServerAdvisor(&provider.NativeAdvisor{Model: "advisor"})
	a.RestoreMessages([]provider.Message{
		{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "task"}}},
		{Role: provider.RoleAssistant, Content: []provider.Content{provider.ServerToolBlock{Provider: "anthropic", Kind: provider.ServerToolKindUse, ID: "srv-1"}}},
	})
	source.text, source.key = "stale", "k1"
	a.appendSharedContext(context.Background())
	require.Empty(t, sharedRows(a.Messages()))
	a.RestoreMessages(append(a.Messages(), provider.Message{Role: provider.RoleAssistant, Content: []provider.Content{
		provider.ServerToolBlock{Provider: "anthropic", Kind: provider.ServerToolKindAdvisorResult, ID: "srv-1"},
	}}))
	source.text, source.key = "current", "k2"
	a.appendSharedContext(context.Background())
	require.Equal(t, []string{"k2|current"}, sharedRows(a.Messages()))
}

func TestCompactDropsSharedContextAndSendsAFreshOne(t *testing.T) {
	a, source := sharedAgent()
	client := a.Client.(*compactLifecycleClient)
	source.text, source.key = "SHARED-BLOCK", "k1"
	a.RestoreMessages([]provider.Message{{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "first"}}}})
	a.appendDynamicContext("host", "")
	a.appendSharedContext(context.Background())
	a.RestoreMessages(append(a.Messages(), provider.Message{Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: "answer"}}}))

	_, err := a.Compact(context.Background(), 1, nil)
	require.NoError(t, err)
	for _, m := range client.req.Messages {
		require.NotContains(t, m.Content[len(m.Content)-1].(provider.TextBlock).Text, "SHARED-BLOCK")
	}
	require.Empty(t, sharedRows(a.Messages()))
	require.True(t, isHostContextSnapshot(a.Messages()[0]), "the host snapshot stays")

	// Same key as before compaction: the block is sent again, once.
	a.appendSharedContext(context.Background())
	a.appendSharedContext(context.Background())
	require.Equal(t, []string{"k1|SHARED-BLOCK"}, sharedRows(a.Messages()))
}

func TestResumedTranscriptKeepsSharedContextKey(t *testing.T) {
	session, err := NewSession(t.TempDir(), "/workspace", "test", "test-model", "test")
	require.NoError(t, err)
	a, source := sharedAgent()
	a.OnMessageAppended = func(m provider.Message) { require.NoError(t, session.AppendMessage(m)) }
	a.OnTranscriptCompacted = func(m []provider.Message) { require.NoError(t, session.AppendCompaction(m)) }
	source.text = "other projects only"
	require.NoError(t, a.Prompt(context.Background(), "task", nil, nil))
	path := session.Path
	require.NoError(t, session.Close())

	opened, messages, err := OpenSession(path)
	require.NoError(t, err)
	defer opened.Close()
	require.Equal(t, []string{"|other projects only"}, sharedRows(messages))
	resumed, again := sharedAgent()
	resumed.RestoreMessages(messages)
	again.text = "other projects changed"
	resumed.appendSharedContext(context.Background())
	require.Len(t, resumed.Messages(), len(messages))
}

// The cached summary request cannot drop the block, so it says to skip it.
func TestCachedCompactionSkipsSharedContext(t *testing.T) {
	a, source := sharedAgent()
	require.NotContains(t, a.cachedCompactionText(1), sharedContextSummaryNote)
	source.text = "parallel"
	a.appendSharedContext(context.Background())
	require.Contains(t, a.cachedCompactionText(1), sharedContextSummaryNote)
	require.Contains(t, a.cachedCompactionText(1), cachedCompactionPrompt(1))
}

// Over the steps of a turn, a stable key adds one block after the task and
// leaves each request a prefix of the next; a change goes after tool results.
func TestSharedContextAcrossToolSteps(t *testing.T) {
	client := providermocks.NewMockClient(t)
	client.EXPECT().Name().Return("test").Maybe()
	var requests []provider.Request
	client.EXPECT().Stream(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req provider.Request) (<-chan provider.Event, error) {
		requests = append(requests, req)
		n := len(requests)
		message := provider.Message{Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: "done"}}}
		stop := provider.StopEnd
		if n < 5 {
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
	calls := 0
	a.SharedContext = func(context.Context) (string, string) {
		calls++
		if calls < 4 {
			// Only the text moves, as for a change in another project.
			return "parallel " + strings.Repeat("!", calls), "k1"
		}
		return "conflict", "k2"
	}
	require.NoError(t, a.Prompt(context.Background(), "task", nil, nil))
	require.Len(t, requests, 5)
	require.Equal(t, 5, calls, "computed before every model call")
	for i := 1; i < len(requests); i++ {
		previous := requests[i-1].Messages
		require.True(t, reflect.DeepEqual(previous, requests[i].Messages[:len(previous)]), "request %d rewrote its prefix", i+1)
	}
	require.Equal(t, []string{"k1|parallel !", "k2|conflict"}, sharedRows(a.Messages()))
	messages := a.Messages()
	require.True(t, isSharedContextMessage(messages[1]), "the block follows the task")
	for i, m := range messages {
		if m.Role == provider.RoleTool {
			require.Equal(t, provider.RoleAssistant, messages[i-1].Role, "block between a call and its result")
		}
	}
	require.NotContains(t, SerializeAdvisorMessages(messages, ""), "conflict")
}
