package session

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/provider/providermocks"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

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
			buf := &lockedBuffer{}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			c := NewControllerWithOptions(ctx, Deps{Logger: slog.New(slog.NewTextHandler(buf, nil))}, Options{ID: "s-test"})
			t.Cleanup(func() { cancel(); <-c.Done() })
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

			var line string
			for l := range strings.Lines(buf.String()) {
				if strings.Contains(l, "turn failed") {
					line = l
				}
			}
			for _, want := range tc.want {
				require.Contains(t, line, want)
			}
			require.NotContains(t, buf.String(), secret)
		})
	}
}
