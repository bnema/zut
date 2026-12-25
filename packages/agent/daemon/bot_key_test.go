package daemon

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/bnema/zut/packages/agent/daemonproto"
	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/agent/session/sessionmocks"
)

// A recreated bot session gives the launch key to the provider the first one
// gave it to, whatever the saved default has become.
func TestBotRestartKeepsLaunchKeyOwner(t *testing.T) {
	for name, tc := range map[string]struct {
		args, restart string
		owns          bool
	}{
		"key":           {"--api-key k", "--provider mylab --api-key k", true},
		"endpoint":      {"--base-url u -- hi", "--provider mylab --base-url u -- hi", true},
		"insecure":      {"--insecure", "--provider mylab --insecure", true},
		"provider set":  {"--provider mylab --api-key k", "--provider mylab --api-key k", true},
		"no launch key": {"--model m -- --api-key k", "--model m -- --api-key k", true},
		"value only":    {"--system-prompt --api-key", "--system-prompt --api-key", true},
		"not the owner": {"--api-key k --insecure --base-url u --no-mcp -- --insecure", "--no-mcp -- --insecure", false},
	} {
		t.Run(name, func(t *testing.T) {
			first, next := newTestSession(t, "s1"), newTestSession(t, "s2")
			first.set(func(i *session.Info) { i.Provider = "mylab" })
			owner := newMockLaunchKeyOwner(t)
			owner.EXPECT().OwnsLaunchKey("mylab").Return(tc.owns).Maybe()

			f := newMockBotFactory(t)
			f.EXPECT().CheckBot("telegram").Return(nil)
			f.EXPECT().BotIdentity(mock.Anything).Return("", 0).Maybe()
			created := make(chan []string, 2)
			capture := func(_ context.Context, spec session.CreateSpec) { created <- spec.Args }
			f.EXPECT().Create(mock.Anything, mock.Anything).Run(capture).Return(struct {
				*sessionmocks.MockHandle
				*mockLaunchKeyOwner
			}{first.h, owner}, nil).Once()
			f.EXPECT().Create(mock.Anything, mock.Anything).Run(capture).Return(next.h, nil).Once()
			f.EXPECT().RunBot(mock.Anything, "telegram", mock.Anything).RunAndReturn(func(context.Context, string, session.Port) error {
				// A /model switch, then the session ends under the bot.
				first.set(func(i *session.Info) { i.Provider = "openai" })
				first.once.Do(func() { close(first.done) })
				return session.ErrClosed
			}).Once()
			f.EXPECT().RunBot(mock.Anything, "telegram", mock.Anything).RunAndReturn(func(ctx context.Context, _ string, _ session.Port) error {
				<-ctx.Done()
				return nil
			}).Maybe()

			r := startDaemon(t, f, t.TempDir(), Options{})
			spec := daemonproto.BotSpec{Kind: "telegram", CWD: "/w", Args: strings.Fields(tc.args)}
			require.NoError(t, dial(t, r.sock).call(t, daemonproto.BotStartRequest{Type: "bot_start", Spec: spec}, nil))

			require.Equal(t, tc.args, strings.Join(recv(t, created), " "))
			require.Equal(t, tc.restart, strings.Join(recv(t, created), " "))
		})
	}
}
