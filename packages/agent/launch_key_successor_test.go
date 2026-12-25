package agent

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bnema/zut/packages/agent/config"
	"github.com/bnema/zut/packages/agent/daemonclient"
	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/stretchr/testify/require"
)

// bearerServer answers every request and reports the turns' Authorization.
func bearerServer(t *testing.T) (string, <-chan string) {
	t.Helper()
	auths := make(chan string, 16)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), "You write the status line") {
			auths <- r.Header.Get("Authorization")
		}
		w.Header().Set("content-type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(server.Close)
	return server.URL, auths
}

func TestSuccessorKeepsLaunchKeyWithItsProvider(t *testing.T) {
	for name, tc := range map[string]struct {
		resumed, switched, fork bool
	}{
		"clear, same provider":  {},
		"fork, same provider":   {fork: true},
		"clear after switch":    {switched: true},
		"fork after switch":     {switched: true, fork: true},
		"clear resumed session": {resumed: true},
		"fork resumed session":  {resumed: true, fork: true},
	} {
		t.Run(name, func(t *testing.T) {
			home := sessionAssemblyEnv(t)
			preserveProviderCatalog(t)
			launchURL, launchAuths := bearerServer(t)
			otherURL, otherAuths := bearerServer(t)
			writeCatalogFile(t, UserModelsPath(), `{"providers":{
				"mylab":{"baseUrl":"`+launchURL+`","api":"openai","models":[{"id":"m"}]},
				"otherlab":{"baseUrl":"`+otherURL+`","api":"openai","models":[{"id":"o"}]}}}`)
			require.NoError(t, config.Save(config.Config{Provider: "mylab", Model: "m"}))
			require.NoError(t, AuthStoreFor().SetAPIKey("otherlab", "stored-other-key"))

			args := []string{"--api-key", "launch-key", "--base-url", launchURL, "--insecure", "--no-ext", "--no-mcp"}
			spec := session.CreateSpec{CWD: t.TempDir(), Env: []string{}}
			if tc.resumed {
				sess, err := core.NewSession(home, spec.CWD, "otherlab", "o", "test")
				require.NoError(t, err)
				require.NoError(t, sess.AppendMessage(provider.Message{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "hello"}}}))
				require.NoError(t, sess.Close())
				spec.ResumePath = sess.Path
			} else {
				args = append(args, "--provider", "mylab", "--model", "m")
			}
			spec.Args = args

			td := startFactoryDaemon(t, home, daemonTestSocket(t))
			c := dialTestDaemon(t, td.socket)
			ctx := factoryTestCtx(t)
			first, err := c.Create(ctx, spec)
			require.NoError(t, err)
			_, err = c.Attach(ctx, session.ID(first.ID), 0, true)
			require.NoError(t, err)
			if tc.switched {
				require.NoError(t, c.Port(session.ID(first.ID), true).SetModel(ctx, "otherlab", "o"))
			}

			next := successor(t, c, first, tc.fork)
			wantProvider, wantAuth, auths := "mylab", "Bearer launch-key", launchAuths
			if tc.switched || tc.resumed {
				wantProvider, wantAuth, auths = "otherlab", "Bearer stored-other-key", otherAuths
			}
			require.Equal(t, wantProvider, next.Provider)
			creds, err := AuthStoreFor().Load()
			require.NoError(t, err)
			require.Equal(t, "stored-other-key", creds.AdditionalAPIKeyCreds["otherlab"].APIKey)

			port := c.Port(session.ID(next.ID), true)
			snap, err := port.Snapshot(ctx)
			require.NoError(t, err)
			events, err := port.Subscribe(ctx, snap.Seq)
			require.NoError(t, err)
			require.NoError(t, port.Submit(ctx, session.Input{Text: "hi"}))
			require.Equal(t, "ok", waitAssistantText(t, ctx, events))
			select {
			case got := <-auths:
				require.Equal(t, wantAuth, got)
			default:
				t.Fatalf("the turn did not reach %s's endpoint", wantProvider)
			}
		})
	}
}

func successor(t *testing.T, c *daemonclient.Client, parent session.Info, fork bool) session.Info {
	t.Helper()
	ctx := factoryTestCtx(t)
	if !fork {
		next, err := c.Clear(ctx, session.ID(parent.ID))
		require.NoError(t, err)
		return next
	}
	next, err := c.Create(ctx, session.CreateSpec{CWD: parent.CWD, Env: []string{}, Fork: &session.ForkSpec{ParentPath: parent.SessionPath}})
	require.NoError(t, err)
	return next
}
