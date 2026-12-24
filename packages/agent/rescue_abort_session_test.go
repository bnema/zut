package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/agent/session/sessionmocks"
	"github.com/bnema/zut/packages/agent/tools"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/provider/providermocks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// Esc while a rescue model is being built must leave the controller and the
// session assembly on the same agent, so later flushes neither repeat nor lose
// transcript messages.
func TestAbortDuringRescueBuildKeepsSessionConsistent(t *testing.T) {
	for _, compaction := range []bool{false, true} {
		t.Run(map[bool]string{false: "turn", true: "compaction"}[compaction], func(t *testing.T) {
			sessionAssemblyEnv(t)
			var fail atomic.Bool
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				// The current work side request is not a turn.
				if !strings.Contains(string(body), "You write the status line") {
					requests.Add(1)
				}
				if fail.Load() {
					http.Error(w, `{"error":{"message":"invalid key"}}`, http.StatusUnauthorized)
					return
				}
				w.Header().Set("content-type", "text/event-stream")
				data, _ := json.Marshal(map[string]any{
					"choices": []any{map[string]any{"index": 0, "delta": map[string]string{"content": "done"}, "finish_reason": "stop"}},
					"usage":   map[string]int{"prompt_tokens": 8, "completion_tokens": 2},
				})
				_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", data)
			}))
			t.Cleanup(server.Close)
			deps, cleanup := newTestSessionDeps(t, session.CreateSpec{CWD: t.TempDir(), Args: sessionAssemblyArgs(server),
				// The rescue build drops --api-key and reads the session env.
				Env: []string{"OPENAI_API_KEY=test-key"}})
			store := deps.SessionStore.(sessionFileStore)

			real := deps.AgentBuilder
			building, release := make(chan struct{}), make(chan struct{})
			builder := sessionmocks.NewMockAgentBuilder(t)
			builder.EXPECT().BuildAgent().RunAndReturn(real.BuildAgent)
			builder.EXPECT().BuildAgentFor(mock.Anything, mock.Anything).RunAndReturn(real.BuildAgentFor)
			builder.EXPECT().BuildAgentForRescue("openai", "gpt-5").RunAndReturn(func(p, m string) (*core.Agent, string, string, error) {
				ag, p, m, err := real.BuildAgentForRescue(p, m)
				if assert.NoError(t, err) {
					// The real rescue build drops --base-url. No Stream
					// expectation: a request fails the test instead of leaving
					// the machine.
					client := providermocks.NewMockClient(t)
					client.EXPECT().Name().Return("openai").Maybe()
					ag.Client = client
				}
				close(building)
				<-release
				return ag, p, m, err
			}).Once()
			deps.AgentBuilder = builder

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			c := session.NewController(ctx, deps)
			t.Cleanup(func() { cancel(); <-c.Done() })
			c.SetAttach(ctx, session.AttachStateAttached, "")
			events, err := c.Subscribe(ctx, 0)
			require.NoError(t, err)
			waitFor := func(match func(session.Event) bool) {
				t.Helper()
				for {
					select {
					case ev := <-events:
						if match(ev) {
							return
						}
					case <-ctx.Done():
						t.Fatal(ctx.Err())
					}
				}
			}
			// settle waits for the session state itself: idle events of earlier
			// work may still be buffered.
			settle := func() {
				t.Helper()
				for {
					snap, err := c.Snapshot(ctx)
					require.NoError(t, err)
					if snap.Info.Run == session.RunStateIdle {
						return
					}
					waitFor(func(session.Event) bool { return true })
				}
			}
			turn := func(text string) {
				t.Helper()
				require.NoError(t, c.Submit(ctx, session.Input{Text: text, Origin: session.InputOriginUser}))
				waitFor(func(ev session.Event) bool {
					e, ok := ev.Agent.(core.EvUserMessage)
					if !ok {
						return false
					}
					last, ok := e.Message.Content[len(e.Message.Content)-1].(provider.TextBlock)
					return ok && last.Text == text
				})
				settle()
			}
			for i := range 6 {
				turn(fmt.Sprintf("prompt %d", i))
			}

			fail.Store(true)
			if compaction {
				require.NoError(t, c.Compact(ctx))
			} else {
				require.NoError(t, c.Submit(ctx, session.Input{Text: "failing", Origin: session.InputOriginUser}))
			}
			waitFor(func(ev session.Event) bool {
				pending, ok := ev.Data.(session.PendingEvent)
				if ok {
					require.NoError(t, c.AnswerQuestion(ctx, pending.Pending.ID, []tools.QuestionAnswer{{Custom: "openai/gpt-5"}}))
				}
				return ok
			})
			recv := func(ch <-chan struct{}) {
				t.Helper()
				select {
				case <-ch:
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			recv(building)
			sent := requests.Load()
			require.NoError(t, c.Abort(ctx))
			close(release)
			settle()
			require.Equal(t, sent, requests.Load(), "no turn starts")
			adopted, err := c.Snapshot(ctx)
			require.NoError(t, err)
			require.Equal(t, transcript(adopted.Messages), transcript(store.a.liveAgent().Messages()), "controller and assembly agents differ")

			// A shell command flushes the session without a model request.
			_, err = c.RunShell(ctx, "true")
			require.NoError(t, err)
			require.Equal(t, sent, requests.Load())
			fail.Store(false)
			require.NoError(t, c.SetModel(ctx, "openai", "gpt-5"))
			turn("after")
			live, err := c.Snapshot(ctx)
			require.NoError(t, err)
			path := store.CurrentSessionPath()
			cancel()
			<-c.Done()
			cleanup()
			reopened, messages, err := core.OpenSession(path)
			require.NoError(t, err)
			require.NoError(t, reopened.Close())
			require.Equal(t, transcript(live.Messages), transcript(messages))
		})
	}
}

// transcript reduces messages to what a resume must preserve.
func transcript(messages []provider.Message) []string {
	out := []string{}
	for _, m := range messages {
		line := string(m.Role) + ":"
		for _, content := range m.Content {
			if b, ok := content.(provider.TextBlock); ok {
				line += " " + b.Text
			}
		}
		out = append(out, line)
	}
	return out
}
