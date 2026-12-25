package core

import (
	"context"
	"testing"
	"time"

	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/provider/providermocks"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// A turn that gives up can leave the goroutine opening its stream behind. Under
// -race this fails if that goroutine reads the client SetClient replaces.
func TestSetClientAfterAbandonedStreamOpen(t *testing.T) {
	release, opened := make(chan struct{}), make(chan struct{}, 1)
	// Both answer: without the fix the goroutine may reach the new one.
	newClient := func() *providermocks.MockClient {
		client := providermocks.NewMockClient(t)
		client.EXPECT().Name().Return("test").Maybe()
		client.EXPECT().Stream(mock.Anything, mock.Anything).RunAndReturn(func(context.Context, provider.Request) (<-chan provider.Event, error) {
			<-release
			stream := make(chan provider.Event)
			close(stream)
			opened <- struct{}{}
			return stream, nil
		}).Maybe()
		return client
	}
	client := newClient()
	ag := NewAgent(client, "model", "", nil)
	ag.StreamIdleTimeout, ag.MaxIdleRetries = time.Nanosecond, 0

	require.ErrorIs(t, ag.Prompt(context.Background(), "hi", nil, func(AgentEvent) {}), ErrStreamIdleTimeout)
	ag.SetClient(newClient())
	close(release)
	<-opened
}
