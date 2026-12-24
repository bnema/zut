package core

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/provider/providermocks"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestGenerateCurrentWork(t *testing.T) {
	client := providermocks.NewMockClient(t)
	var request provider.Request
	client.EXPECT().Stream(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req provider.Request) (<-chan provider.Event, error) {
		request = req
		events := make(chan provider.Event, 2)
		events <- provider.EventTextDelta{Delta: "\"Now: fixing\nthe " + strings.Repeat("é", 100) + "\""}
		events <- provider.EventDone{}
		close(events)
		return events, nil
	}).Once()

	line, err := GenerateCurrentWork(context.Background(), client, "m", CurrentWorkInput{
		Goal:       strings.Repeat("g", 5000),
		LastAnswer: strings.Repeat("a", 5000) + "shall I fix it?",
		Message:    strings.Repeat("m", 9000),
	})
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(line, "fixing the é"), line)
	require.Equal(t, CurrentWorkMaxChars, utf8.RuneCountInString(line))

	require.Empty(t, request.Tools)
	require.Empty(t, request.Reasoning)
	require.Equal(t, currentWorkMaxOutputTokens, request.MaxTokens)
	var sent CurrentWorkInput
	require.NoError(t, json.Unmarshal([]byte(textFromMessage(request.Messages[0])), &sent))
	require.Len(t, sent.Goal, currentWorkGoalMaxChars)
	require.Len(t, sent.LastAnswer, currentWorkAnswerMaxChars)
	require.True(t, strings.HasSuffix(sent.LastAnswer, "shall I fix it?"), "the end of the answer is kept")
	require.Len(t, sent.Message, currentWorkMessageMaxChars)
}

// An answer past the byte cap is an error, not a cut line, and stops the
// stream.
func TestGenerateCurrentWorkRejectsALongAnswer(t *testing.T) {
	client := providermocks.NewMockClient(t)
	var streamCtx context.Context
	client.EXPECT().Stream(mock.Anything, mock.Anything).RunAndReturn(func(ctx context.Context, _ provider.Request) (<-chan provider.Event, error) {
		streamCtx = ctx
		events := make(chan provider.Event, 2)
		events <- provider.EventTextDelta{Delta: strings.Repeat("x", currentWorkMaxStreamBytes+1)}
		events <- provider.EventDone{}
		close(events)
		return events, nil
	}).Once()

	line, err := GenerateCurrentWork(context.Background(), client, "m", CurrentWorkInput{Message: "go"})
	require.ErrorIs(t, err, errStreamTextLimit)
	require.Empty(t, line)
	require.Error(t, streamCtx.Err())
}
