package core

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/provider/providermocks"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestAgentRefusalEndsTheTurn(t *testing.T) {
	const tool = "event: content_block_start\ndata: {\"index\":1,\"content_block\":{\"type\":\"tool_use\",\"id\":\"t1\",\"name\":\"probe\"}}\n\n" +
		"event: content_block_stop\ndata: {\"index\":1}\n\n"
	const text = "event: content_block_start\ndata: {\"index\":0,\"content_block\":{\"type\":\"text\"}}\n\n" +
		"event: content_block_delta\ndata: {\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"partial\"}}\n\n"
	for name, content := range map[string]string{"empty": "", "partial_text": text, "complete_tool_use": text + tool} {
		t.Run(name, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				_, _ = io.WriteString(w, "event: message_start\ndata: {\"message\":{\"usage\":{\"input_tokens\":7}}}\n\n"+content+
					"event: message_delta\ndata: {\"delta\":{\"stop_reason\":\"refusal\",\"stop_details\":{\"type\":\"refusal\",\"explanation\":\"timeout 500, connection overloaded\"}}}\n\n"+
					"event: message_stop\ndata: {}\n\n")
			}))
			t.Cleanup(server.Close)
			// No Execute expectation: running the tool fails the test.
			probe := newMockTool(t)
			probe.EXPECT().Name().Return("probe").Maybe()
			probe.EXPECT().Description().Return("probe").Maybe()
			probe.EXPECT().Schema().Return(json.RawMessage(`{"type":"object"}`)).Maybe()
			a := NewAgent(provider.NewAnthropic("synthetic", server.URL), "claude-opus-5-6", "system", Registry{"probe": probe})
			a.MaxRetries = 3
			var appended []provider.Role
			a.OnMessageAppended = func(m provider.Message) { appended = append(appended, m.Role) }
			var usage, recoveries int

			err := a.Prompt(context.Background(), "hello", nil, func(ev AgentEvent) {
				switch ev.(type) {
				case EvUsage:
					usage++
				case EvTurnRecovery:
					recoveries++
				}
			})

			var refusal *provider.RefusalError
			require.ErrorAs(t, err, &refusal)
			require.Equal(t, int32(1), requests.Load())
			require.Zero(t, recoveries)
			require.Equal(t, 1, usage)
			require.Equal(t, 7, a.Cost().InputTokens)
			require.Len(t, a.Messages(), 1)
			require.NotContains(t, appended, provider.RoleAssistant)
		})
	}
}

// A provider that leaves content on a refused reply must not get it stored.
func TestAgentDropsRefusedContent(t *testing.T) {
	client := providermocks.NewMockClient(t)
	client.EXPECT().Name().Return("test").Maybe()
	stream := make(chan provider.Event, 1)
	stream <- provider.EventDone{Stop: provider.StopError, Err: &provider.RefusalError{Provider: "test", Explanation: "timeout 500"},
		Message: provider.Message{Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: "partial"}}}}
	close(stream)
	client.EXPECT().Stream(mock.Anything, mock.Anything).Return(stream, nil).Once()
	a := NewAgent(client, "model", "system", Registry{})
	a.MaxRetries = 3
	err := a.Prompt(context.Background(), "hello", nil, func(AgentEvent) {})
	var refusal *provider.RefusalError
	require.ErrorAs(t, err, &refusal)
	require.Len(t, a.Messages(), 1)
}

func TestRefusalIsNotRetryable(t *testing.T) {
	a := &Agent{MaxRetries: 3}
	err := &provider.RefusalError{Provider: "anthropic", Explanation: "timeout 500"}
	require.False(t, a.canRetryError(err, 0))
	require.Equal(t, RetryReasonClient, classifyRetryReason(err))
	// A refused cached compaction request still falls back to the serialized one.
	require.True(t, cachedCompactionFallback(err))
	unknown := &provider.StopReasonError{Provider: "anthropic", StopReason: "timeout", RequestID: "500"}
	require.False(t, a.canRetryError(unknown, 0))
}
