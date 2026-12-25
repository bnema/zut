package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/agent/session/sessionmocks"
)

const launchFlags = "--api-key k --base-url http://x --insecure"

// ownedBy returns a handle whose launch key belongs to owner.
func ownedBy(t *testing.T, owner string) session.Handle {
	m := newMockLaunchKeyOwner(t)
	m.EXPECT().OwnsLaunchKey("openai").Return(owner == "openai").Once()
	return struct {
		*sessionmocks.MockHandle
		*mockLaunchKeyOwner
	}{sessionmocks.NewMockHandle(t), m}
}

func TestClearArgsKeepsLaunchKeyWithItsProvider(t *testing.T) {
	const current = "--provider openai"
	for name, tc := range map[string]struct {
		args, owner, want string
	}{
		"switched":           {launchFlags + " --no-mcp", "mylab", "--no-mcp " + current},
		"same provider":      {launchFlags + " --provider openai", "openai", launchFlags + " " + current},
		"after terminator":   {"--insecure -- --api-key k --insecure", "mylab", current + " -- --api-key k --insecure"},
		"value looks a flag": {"--system-prompt -- --api-key k", "mylab", "--system-prompt -- " + current},
		"value is dropped":   {"--api-key -- --no-mcp", "mylab", "--no-mcp " + current},
		// Handles that do not know the owner.
		"unknown, other named":      {"--provider mylab " + launchFlags, "", current},
		"unknown, last named":       {"--provider mylab --provider OpenAI " + launchFlags, "", launchFlags + " " + current},
		"unknown, none named":       {launchFlags, "", launchFlags + " " + current},
		"unknown, after terminator": {launchFlags + " -- --provider mylab", "", launchFlags + " " + current + " -- --provider mylab"},
	} {
		t.Run(name, func(t *testing.T) {
			var h session.Handle
			if tc.owner != "" {
				h = ownedBy(t, tc.owner)
			}
			got := clearArgs(strings.Fields(tc.args), session.Info{Provider: "openai"}, h)
			require.Equal(t, tc.want, strings.Join(got, " "))
		})
	}
}

// A fork, side chats included, asks the parent who owns the key.
func TestForkDropsLaunchKeyOfAnotherProvider(t *testing.T) {
	path := filepath.Join(t.TempDir(), "parent.jsonl")
	require.NoError(t, os.WriteFile(path, nil, 0o600))
	d := New(nil)
	h := struct {
		*sessionmocks.MockHandle
		*mockLaunchKeyOwner
	}{sessionmocks.NewMockHandle(t), newMockLaunchKeyOwner(t)}
	h.MockHandle.EXPECT().Info().Return(session.Info{ID: "s1", Provider: "openai", SessionPath: path})
	h.mockLaunchKeyOwner.EXPECT().OwnsLaunchKey("openai").Return(false).Once()
	d.reg["s1"] = &entry{id: "s1", h: h, parentPath: normParentPath(path), spec: session.CreateSpec{Args: strings.Fields(launchFlags)}}

	spec, err := d.forkSpec(session.CreateSpec{Fork: &session.ForkSpec{ParentPath: path}, NoAdvisor: true})
	require.NoError(t, err)
	require.Equal(t, []string{"--provider", "openai"}, spec.Args)
}

// Reasoning turned off in the session is not brought back by the launch flag.
func TestClearArgsDropsLaunchReasoningTurnedOff(t *testing.T) {
	got := clearArgs(strings.Fields("--reasoning high --no-mcp"), session.Info{Provider: "openai", Model: "m"}, nil)
	require.Equal(t, "--no-mcp --provider openai --model m", strings.Join(got, " "))
}
