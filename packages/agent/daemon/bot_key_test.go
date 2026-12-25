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

// A recreated bot session keeps the provider and model of the one that ended,
// its session flags, and the launch key only with its owner.
func TestBotRestartKeepsSelectionAndLaunchKeyOwner(t *testing.T) {
	const selected = " --provider mylab --model m"
	for name, tc := range map[string]struct {
		args, restart, again string
	}{
		"key":           {args: "--api-key k", restart: "--api-key k" + selected},
		"endpoint":      {args: "--base-url u -- hi", restart: "--base-url u" + selected + " -- hi"},
		"no launch key": {args: "--model x -- --api-key k", restart: selected[1:] + " -- --api-key k"},
		"session flags": {args: "-c --no-mcp --session s.jsonl -r", restart: "-c --no-mcp --session s.jsonl -r" + selected},
		// A /model switch drops the key for good, also on the next restart.
		"switched": {args: "--api-key k --insecure --base-url u --no-mcp", restart: "--no-mcp --provider other --model o", again: "--no-mcp --provider mylab --model m"},
	} {
		t.Run(name, func(t *testing.T) {
			sessions := []*testSession{newTestSession(t, "s1"), newTestSession(t, "s2"), newTestSession(t, "s3")}
			f := newMockBotFactory(t)
			f.EXPECT().CheckBot("telegram").Return(nil)
			f.EXPECT().BotIdentity(mock.Anything).Return("", 0).Maybe()
			created := make(chan []string, len(sessions))
			capture := func(_ context.Context, spec session.CreateSpec) { created <- spec.Args }

			// The first session ends on mylab/m, or after a switch.
			infos := []session.Info{{Provider: "mylab", Model: "m"}, {Provider: "mylab", Model: "m"}}
			want := []string{tc.args, tc.restart}
			owner := []string{"mylab", "mylab"}
			if tc.again != "" {
				infos[0] = session.Info{Provider: "other", Model: "o"}
				owner[1] = "other"
				want = append(want, tc.again)
			}
			for i, s := range sessions[:len(want)] {
				keys := newMockLaunchKeyOwner(t)
				if i < len(infos) {
					keys.EXPECT().OwnsLaunchKey(infos[i].Provider).Return(infos[i].Provider == owner[i]).Maybe()
				}
				f.EXPECT().Create(mock.Anything, mock.Anything).Run(capture).Return(struct {
					*sessionmocks.MockHandle
					*mockLaunchKeyOwner
				}{s.h, keys}, nil).Once()
				if i == len(want)-1 {
					f.EXPECT().RunBot(mock.Anything, "telegram", mock.Anything).RunAndReturn(func(ctx context.Context, _ string, _ session.Port) error {
						<-ctx.Done()
						return nil
					}).Maybe()
					continue
				}
				f.EXPECT().RunBot(mock.Anything, "telegram", mock.Anything).RunAndReturn(func(context.Context, string, session.Port) error {
					s.set(func(info *session.Info) { info.Provider, info.Model = infos[i].Provider, infos[i].Model })
					s.once.Do(func() { close(s.done) }) // It ends under the bot.
					return session.ErrClosed
				}).Once()
			}

			r := startDaemon(t, f, t.TempDir(), Options{})
			spec := daemonproto.BotSpec{Kind: "telegram", CWD: "/w", Args: strings.Fields(tc.args)}
			require.NoError(t, dial(t, r.sock).call(t, daemonproto.BotStartRequest{Type: "bot_start", Spec: spec}, nil))

			for _, args := range want {
				require.Equal(t, args, strings.Join(recv(t, created), " "))
			}
		})
	}
}

// A placeholder selection is not made explicit: the launch flags stay.
func TestSuccessorArgsKeepUnsettledSelection(t *testing.T) {
	const args = "--api-key k --model x --reasoning low"
	reporter := newMockSelectionReporter(t)
	reporter.EXPECT().SelectionSettled().Return(false)
	h := struct {
		*sessionmocks.MockHandle
		*mockSelectionReporter
	}{sessionmocks.NewMockHandle(t), reporter}
	info := session.Info{Provider: "gone", Model: "m"}

	require.Equal(t, args, strings.Join(clearArgs(strings.Fields("-c "+args), info, h), " "))
	require.Equal(t, "-c "+args, strings.Join(successorArgs(strings.Fields("-c "+args), info, h), " "))
}
