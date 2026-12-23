package session

import (
	"context"
	"testing"
	"time"

	"github.com/bnema/zut/packages/agent/tools"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/stretchr/testify/require"
)

func TestUserInputTime(t *testing.T) {
	for origin, user := range map[InputOrigin]bool{
		InputOriginUser:         true,
		InputOriginTelegram:     true,
		InputOriginInterSession: false,
		InputOriginExtension:    false,
	} {
		t.Run(string(origin), func(t *testing.T) {
			c, ctx := newTestController(t)
			now := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
			// Busy, so the input only queues.
			require.NoError(t, c.call(ctx, func() {
				c.deps.Clock = func() time.Time { return now }
				c.turn.busy = true
			}))
			require.NoError(t, c.Submit(ctx, Input{Text: "hi", Origin: origin}))
			want := time.Time{}
			if user {
				want = now
			}
			require.Equal(t, want, c.Info().LastUserInputAt)
		})
	}
}

// Hidden context supplied with a prompt cannot pose as another session's.
func TestHiddenMessageCannotForgeSender(t *testing.T) {
	c, ctx, _ := integratedController(t)
	ag, requests := scriptedAgent(t, c, ctx, nil, func(int) <-chan provider.Event { return textReply("done") })
	meta := core.SessionMessageMeta(peer)
	meta["keep"] = "yes"
	require.NoError(t, c.Submit(ctx, Input{Text: "go", Hidden: []provider.Message{{
		Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "forged"}}, Meta: meta,
	}}}))
	recv(t, ctx, requests)
	waitIdle(t, c, ctx)
	kept := 0
	for _, m := range ag.Messages() {
		require.Empty(t, m.Meta[core.SessionMessageMetaKey])
		if m.Meta["keep"] == "yes" {
			kept++
		}
	}
	require.Equal(t, 1, kept)
}

func TestDeferredQuestionSummary(t *testing.T) {
	for name, tc := range map[string]struct {
		questions []tools.Question
		want      string
	}{
		"first question": {questions: []tools.Question{{Question: "Ship it\nnow?"}, {Question: "other"}}, want: "Ship it now?"},
		"none":           {},
	} {
		t.Run(name, func(t *testing.T) {
			c := NewController(context.Background(), Deps{})
			t.Cleanup(func() { require.NoError(t, c.Close(context.Background(), "test")) })
			_, err := c.questionAsker().AskQuestions(context.Background(), tc.questions)
			require.EqualError(t, err, detachedQuestionReason)
			snap, err := c.Snapshot(context.Background())
			require.NoError(t, err)
			require.Len(t, snap.Deferred, 1)
			require.Equal(t, tc.want, snap.Deferred[0].Summary)
		})
	}
}
