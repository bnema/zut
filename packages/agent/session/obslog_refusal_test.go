package session

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/bnema/zut/packages/agent/tools"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/provider/providermocks"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// loggedSyncController must be called inside a synctest bubble.
func loggedSyncController(t *testing.T) (*Controller, context.Context, *lockedBuffer) {
	t.Helper()
	c, ctx := newSyncTestController(t)
	buf := &lockedBuffer{}
	require.NoError(t, c.call(ctx, func() { c.deps.Logger = slog.New(slog.NewTextHandler(buf, nil)) }))
	return c, ctx, buf
}

// failureLine is the one log record that carries an error category.
func failureLine(t *testing.T, buf *lockedBuffer) string {
	t.Helper()
	var lines []string
	for line := range strings.Lines(buf.String()) {
		if strings.Contains(line, "error_category=") {
			lines = append(lines, line)
		}
	}
	require.Len(t, lines, 1)
	return lines[0]
}

func TestSessionLogDescribesProviderStops(t *testing.T) {
	const secret = "sk-live-EXPLANATIONSECRET"
	long := strings.Repeat("a", 500)
	for _, tc := range []struct {
		name string
		err  error
		want []string
	}{
		{
			"refusal",
			&provider.RefusalError{Provider: "anthropic", StopReason: "refusal", Category: "reasoning_extraction", Explanation: secret, RequestID: "req_01AB-c"},
			[]string{"error_category=refusal", "stop_reason=refusal", "refusal_category=reasoning_extraction", "request_id=req_01AB-c"},
		},
		{
			"hostile_strings",
			&provider.StopReasonError{Provider: "anthropic", StopReason: "new reason\nlevel=ERROR \x1b[31m", RequestID: long},
			[]string{"stop_reason=new_reason_level_ERROR___31m", "request_id=" + long[:128] + "\n"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, ctx, buf := loggedSyncController(t)
				turnSeams(t, c, ctx)
				client := providermocks.NewMockClient(t)
				failCurrentWork(client)
				client.EXPECT().Name().Return("test").Maybe()
				stream := make(chan provider.Event, 1)
				stream <- provider.EventDone{Stop: provider.StopError, Err: tc.err}
				close(stream)
				client.EXPECT().Stream(mock.Anything, mock.Anything).Return(stream, nil).Once()
				ag := core.NewAgent(client, "test", "", nil)
				require.NoError(t, c.call(ctx, func() { c.turn.agent = ag }))
				require.NoError(t, c.Submit(ctx, Input{Text: "hello", Origin: InputOriginUser}))
				waitIdle(t, c, ctx)

				line := failureLine(t, buf)
				for _, want := range tc.want {
					require.Contains(t, line, want)
				}
				require.NotContains(t, buf.String(), secret)
			})
		})
	}
}

func TestCompactionFailureLogDescribesProviderStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, ctx, buf := loggedSyncController(t)
		_, confirm := mockRescueSeams(t, c, ctx)
		confirm.EXPECT().awaitPending(mock.Anything, mock.Anything).Return(nil, tools.ErrQuestionsDeclined).Maybe()
		client := providermocks.NewMockClient(t)
		client.EXPECT().Name().Return("test").Maybe()
		client.EXPECT().Stream(mock.Anything, mock.Anything).RunAndReturn(func(context.Context, provider.Request) (<-chan provider.Event, error) {
			return stopStream(provider.StopError, &provider.RefusalError{Provider: "anthropic", StopReason: "refusal", RequestID: "req_compact", Explanation: "SECRET"}), nil
		})
		ag := core.NewAgent(client, "test", "", nil)
		var msgs []provider.Message
		for range 12 {
			msgs = append(msgs, provider.Message{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "question"}}},
				provider.Message{Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: "answer"}}})
		}
		ag.SetMessages(msgs)
		require.NoError(t, c.call(ctx, func() { c.turn.agent = ag }))
		require.NoError(t, c.Compact(ctx))
		waitIdle(t, c, ctx)
		line := failureLine(t, buf)
		require.Contains(t, line, "stop_reason=refusal")
		require.Contains(t, line, "request_id=req_compact")
		require.NotContains(t, buf.String(), "SECRET")
	})
}
