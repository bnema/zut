package agent

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/bnema/zut/packages/agent/config"
	"github.com/bnema/zut/packages/agent/daemonclient"
	"github.com/bnema/zut/packages/agent/daemonproto"
	"github.com/bnema/zut/packages/agent/modes/telegram"
	"github.com/bnema/zut/packages/agent/session"
	"github.com/stretchr/testify/require"
)

// requireStoredKey fails when the key stored for otherlab changed.
func requireStoredKey(t *testing.T) {
	t.Helper()
	creds, err := AuthStoreFor().Load()
	require.NoError(t, err)
	require.Equal(t, "stored-other-key", creds.AdditionalAPIKeyCreds["otherlab"].APIKey)
}

// telegramStub is a Bot API that reports each getMe, one per bot session.
func telegramStub(t *testing.T) (string, <-chan struct{}) {
	t.Helper()
	started := make(chan struct{}, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/botT/getMe":
			started <- struct{}{}
			_, _ = io.WriteString(w, `{"ok":true,"result":{"id":99,"is_bot":true,"username":"zutbot"}}`)
		case "/botT/getUpdates":
			_, _ = io.Copy(io.Discard, r.Body)
			<-r.Context().Done()
		default:
			_, _ = io.WriteString(w, `{"ok":true,"result":true}`)
		}
	}))
	t.Cleanup(server.Close)
	return server.URL, started
}

// attached returns the resolved session id and the Authorization of one turn.
func turnOn(t *testing.T, c *daemonclient.Client, id session.ID, auths ...<-chan string) (session.Info, []string) {
	t.Helper()
	ctx := factoryTestCtx(t)
	_, err := c.Attach(ctx, id, 0, true)
	require.NoError(t, err)
	port := c.Port(id, true)
	snap, err := port.Snapshot(ctx)
	require.NoError(t, err)
	events, err := port.Subscribe(ctx, snap.Seq)
	require.NoError(t, err)
	require.NoError(t, port.Submit(ctx, session.Input{Text: "hi"}))
	require.Equal(t, "ok", waitAssistantText(t, ctx, events))
	got := make([]string, len(auths))
	for i, ch := range auths {
		select {
		case got[i] = <-ch:
		default:
		}
	}
	return snap.Info, got
}

func TestRecreatedBotSessionKeepsItsSelection(t *testing.T) {
	for name, tc := range map[string]struct {
		provider, model string
		flags           []string
		switched        bool
		wantAuth        string
	}{
		"launch key":    {provider: "mylab", model: "chosen", flags: []string{"--api-key", "launch-key"}, wantAuth: "Bearer launch-key"},
		"ollama url":    {provider: "ollama", model: "llama3", flags: []string{"--base-url", ""}},
		"no launch key": {provider: "mylab", model: "chosen", wantAuth: "Bearer stored-lab-key"},
		"switched":      {provider: "mylab", model: "chosen", flags: []string{"--api-key", "launch-key"}, switched: true, wantAuth: "Bearer stored-other-key"},
	} {
		t.Run(name, func(t *testing.T) {
			home := sessionAssemblyEnv(t)
			preserveProviderCatalog(t)
			labURL, labAuths := bearerServer(t)
			otherURL, otherAuths := bearerServer(t)
			tgURL, started := telegramStub(t)
			writeCatalogFile(t, UserModelsPath(), `{"providers":{
				"mylab":{"baseUrl":"`+labURL+`","api":"openai","models":[{"id":"first"},{"id":"chosen"}]},
				"otherlab":{"baseUrl":"`+otherURL+`","api":"openai","models":[{"id":"o"}]}}}`)
			require.NoError(t, AuthStoreFor().SetAPIKey("mylab", "stored-lab-key"))
			require.NoError(t, AuthStoreFor().SetAPIKey("otherlab", "stored-other-key"))
			require.NoError(t, config.Save(config.Config{Provider: tc.provider, Model: tc.model}))
			require.NoError(t, telegram.SaveConfig(home, telegram.Config{BotToken: "T", AllowedUserID: 7, APIBase: tgURL}))
			flags := append([]string{"--no-ext", "--no-mcp"}, tc.flags...)
			if tc.provider == "ollama" {
				flags[len(flags)-1] = labURL
			}

			socket := daemonTestSocket(t)
			td := startFactoryDaemon(t, home, socket)
			c := dialTestDaemon(t, td.socket)
			ctx := factoryTestCtx(t)
			t.Setenv("ZUT_DAEMON_SOCKET", socket)
			bot, err := dialBotDaemon(ctx, "test", false)
			require.NoError(t, err)
			t.Cleanup(bot.close)
			var first, next daemonproto.BotStatusData
			spec := daemonproto.BotSpec{Kind: "telegram", CWD: t.TempDir(), Env: []string{}, Args: flags}
			require.NoError(t, bot.call(ctx, daemonproto.BotStartRequest{Type: "bot_start", Spec: spec}, &first))
			recvSignal(t, started)

			_, err = c.Attach(ctx, session.ID(first.Session), 0, true)
			require.NoError(t, err)
			wantProvider, wantModel, auths := tc.provider, tc.model, labAuths
			if tc.switched {
				require.NoError(t, c.Port(session.ID(first.Session), true).SetModel(ctx, "otherlab", "o"))
				wantProvider, wantModel, auths = "otherlab", "o", otherAuths
			}
			// The saved default moves on, then the session ends under the bot.
			require.NoError(t, config.Save(config.Config{Provider: "otherlab", Model: "o"}))
			require.NoError(t, c.Close(ctx, session.ID(first.Session), "test"))
			recvSignal(t, started)
			require.NoError(t, bot.call(ctx, daemonproto.BotStatusRequest{Type: "bot_status", Kind: "telegram"}, &next))
			require.NotEqual(t, first.Session, next.Session)

			info, got := turnOn(t, c, session.ID(next.Session), auths)
			require.Equal(t, wantProvider+"/"+wantModel, info.Provider+"/"+info.Model)
			if tc.wantAuth != "" {
				require.Equal(t, tc.wantAuth, got[0])
			}
			requireStoredKey(t)
		})
	}
}

func recvSignal(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-factoryTestCtx(t).Done():
		t.Fatal("no bot session started")
	}
}

// A placeholder selection does not become the successor's explicit choice.
func TestClearKeepsUnsettledSelection(t *testing.T) {
	for name, saved := range map[string]config.Config{
		"unknown saved provider": {Provider: "gone", Model: "g"},
		"nothing chosen":         {},
	} {
		t.Run(name, func(t *testing.T) {
			home := sessionAssemblyEnv(t)
			require.NoError(t, config.Save(saved))
			td := startFactoryDaemon(t, home, daemonTestSocket(t))
			c := dialTestDaemon(t, td.socket)
			ctx := factoryTestCtx(t)
			first, err := c.Create(ctx, session.CreateSpec{CWD: t.TempDir(), Env: []string{}, Args: []string{"--no-ext", "--no-mcp"}})
			require.NoError(t, err)
			_, err = c.Attach(ctx, session.ID(first.ID), 0, true)
			require.NoError(t, err)

			next, err := c.Clear(ctx, session.ID(first.ID))
			require.NoError(t, err)
			if saved.Provider != "" {
				require.Equal(t, "gone/g", next.Provider+"/"+next.Model)
				return
			}
			// A login after the clear still decides the provider.
			require.NoError(t, AuthStoreFor().SetAPIKey("deepseek", "stored-deepseek-key"))
			snap, err := c.Port(session.ID(next.ID), true).Snapshot(ctx)
			require.NoError(t, err)
			require.Equal(t, "deepseek/"+defaultModelForProvider("deepseek"), snap.Info.Provider+"/"+snap.Info.Model)
		})
	}
}

// The launch key of a placeholder selection does not follow the saved default
// to another provider.
func TestClearOfUnsettledSelectionKeepsLaunchKeyFromNewDefault(t *testing.T) {
	home := sessionAssemblyEnv(t)
	preserveProviderCatalog(t)
	otherURL, otherAuths := bearerServer(t)
	writeCatalogFile(t, UserModelsPath(), `{"providers":{"otherlab":{"baseUrl":"`+otherURL+`","api":"openai","models":[{"id":"o"}]}}}`)
	require.NoError(t, AuthStoreFor().SetAPIKey("otherlab", "stored-other-key"))
	require.NoError(t, config.Save(config.Config{Provider: "gone", Model: "g"}))
	td := startFactoryDaemon(t, home, daemonTestSocket(t))
	c := dialTestDaemon(t, td.socket)
	ctx := factoryTestCtx(t)
	first, err := c.Create(ctx, session.CreateSpec{CWD: t.TempDir(), Env: []string{}, Args: []string{"--no-ext", "--no-mcp", "--api-key", "launch-key"}})
	require.NoError(t, err)
	_, err = c.Attach(ctx, session.ID(first.ID), 0, true)
	require.NoError(t, err)

	require.NoError(t, config.Save(config.Config{Provider: "otherlab", Model: "o"}))
	next, err := c.Clear(ctx, session.ID(first.ID))
	require.NoError(t, err)
	info, got := turnOn(t, c, session.ID(next.ID), otherAuths)
	require.Equal(t, "otherlab/o", info.Provider+"/"+info.Model)
	require.Equal(t, "Bearer stored-other-key", got[0])
	requireStoredKey(t)
}

// A chosen provider that disappeared is not a placeholder: /clear reports it
// instead of going back to the launch flags.
func TestClearReportsRemovedProvider(t *testing.T) {
	home := sessionAssemblyEnv(t)
	preserveProviderCatalog(t)
	writeCatalogFile(t, UserModelsPath(), `{"providers":{"mylab":{"baseUrl":"http://127.0.0.1:1/v1","api":"openai","models":[{"id":"m"}]}}}`)
	require.NoError(t, AuthStoreFor().SetAPIKey("mylab", "stored-lab-key"))
	td := startFactoryDaemon(t, home, daemonTestSocket(t))
	c := dialTestDaemon(t, td.socket)
	ctx := factoryTestCtx(t)
	first, err := c.Create(ctx, session.CreateSpec{CWD: t.TempDir(), Env: []string{},
		Args: []string{"--no-ext", "--no-mcp", "--provider", "openai", "--model", "gpt-5", "--api-key", "launch-key"}})
	require.NoError(t, err)
	_, err = c.Attach(ctx, session.ID(first.ID), 0, true)
	require.NoError(t, err)
	require.NoError(t, c.Port(session.ID(first.ID), true).SetModel(ctx, "mylab", "m"))

	writeCatalogFile(t, UserModelsPath(), `{"providers":{}}`)
	// Another session makes the daemon read the change.
	_, err = c.Create(ctx, session.CreateSpec{CWD: t.TempDir(), Env: []string{}, Args: []string{"--no-ext", "--no-mcp", "--provider", "openai", "--model", "gpt-5"}})
	require.NoError(t, err)
	_, err = c.Clear(ctx, session.ID(first.ID))
	require.ErrorContains(t, err, `unknown provider "mylab"`)
}
