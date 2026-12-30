package core

import (
	"context"
	"errors"
	"testing"

	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/provider/providermocks"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestCompactShortensATranscriptTooLongToSummarize(t *testing.T) {
	client := providermocks.NewMockClient(t)
	client.EXPECT().Name().Return("anthropic").Maybe()
	var sizes []int
	client.EXPECT().Stream(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req provider.Request) (<-chan provider.Event, error) {
		sizes = append(sizes, len(req.Messages[0].Content[0].(provider.TextBlock).Text))
		if len(sizes) == 1 {
			return nil, errors.New("anthropic: http 400: prompt is too long: 1200000 tokens > 1000000 maximum")
		}
		events := make(chan provider.Event, 2)
		events <- provider.EventTextDelta{Delta: "summary"}
		events <- provider.EventDone{Stop: provider.StopEnd}
		close(events)
		return events, nil
	})
	agent := NewAgent(client, "model", "", nil)
	for range 100 {
		agent.AppendUserContext("some earlier work, long enough to be worth cutting in half", nil)
	}

	_, err := agent.Compact(context.Background(), 0, nil)

	require.NoError(t, err)
	require.Len(t, sizes, 2)
	require.Less(t, sizes[1], sizes[0]*3/4)
}

func TestContextOverflowIsNotRetried(t *testing.T) {
	agent := &Agent{MaxRetries: 3}
	// The token count holds "500", which reads as a server error.
	require.False(t, agent.canRetryError(errors.New("anthropic invalid_request_error: prompt is too long: 1000500 tokens > 1000000 maximum"), 0))
}
