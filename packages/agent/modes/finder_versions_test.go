package modes

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/mattn/go-runewidth"
	"github.com/stretchr/testify/require"

	"github.com/bnema/zut/packages/agent/internal/sessionpins"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/tui"
)

func finderVersionMessage(role provider.Role, text string, at time.Time) provider.Message {
	m := jumpTextMsg(role, text)
	m.Time = at
	return m
}

func finderVersionParent(t *testing.T, root, cwd string, base time.Time) string {
	t.Helper()
	s, err := core.NewSession(root, cwd, "p", "m", "v")
	require.NoError(t, err)
	for _, m := range []provider.Message{
		finderVersionMessage(provider.RoleUser, "shared question", base.Add(time.Second)),
		finderVersionMessage(provider.RoleAssistant, "shared answer", base.Add(2*time.Second)),
		finderVersionMessage(provider.RoleUser, "shared old", base.Add(3*time.Second)),
		finderVersionMessage(provider.RoleAssistant, "unique answer", base.Add(4*time.Second)),
	} {
		require.NoError(t, s.AppendMessage(m))
	}
	path := s.Path
	require.NoError(t, s.Close())
	return path
}

func finderVersionBranch(t *testing.T, parent, root, cwd string, base time.Time) string {
	t.Helper()
	path, err := core.BranchSessionHidden(parent, root, cwd, "v", 2)
	require.NoError(t, err)
	s, _, err := core.OpenSession(path)
	require.NoError(t, err)
	require.NoError(t, s.AppendMessage(finderVersionMessage(provider.RoleUser, "shared new", base.Add(5*time.Second))))
	require.NoError(t, s.Close())
	return path
}

func TestFinderGroupedResultsFromRealIndex(t *testing.T) {
	root, cwd := t.TempDir(), t.TempDir()
	base := time.Unix(1_700_002_000, 0)
	parent := finderVersionParent(t, root, cwd, base)
	branch := finderVersionBranch(t, parent, root, cwd, base)
	src := &finderSessionSource{index: newFinderTestIndex(t, root), now: time.Now}

	res, err := src.Search(context.Background(), finderQuery{})
	require.NoError(t, err)
	require.Len(t, res.Items, 1)
	require.Equal(t, branch, res.Items[0].Key)
	require.Equal(t, []string{parent}, res.Items[0].Versions)
	require.False(t, res.Items[0].Older)

	messages := &finderMessageSource{index: src.index}
	res, err = messages.Search(context.Background(), finderQuery{Text: "unique"})
	require.NoError(t, err)
	require.Len(t, res.Items, 1)
	require.Equal(t, parent, res.Items[0].Key)
	require.True(t, res.Items[0].Older)
	require.Equal(t, "older version", res.Items[0].row(tui.NerdGlyphs()).Tag)

	res, err = messages.Search(context.Background(), finderQuery{Text: "shared"})
	require.NoError(t, err)
	// Files written in one clock tick tie on mtime: compare without order.
	older := map[string]bool{}
	for _, item := range res.Items {
		older[item.Key] = item.Older
	}
	require.Len(t, res.Items, 2)
	require.Equal(t, map[string]bool{branch: false, parent: true}, older)
}

func TestFinderOlderNoteStaysVisibleWithLongTitle(t *testing.T) {
	item := finderItem{
		Key: "old", Label: "zut · " + strings.Repeat("long title ", 8),
		Detail: "2w ago", Older: true, Pinned: true, PinReason: "resume soon",
	}
	for _, width := range []int{20, 40, 60, 100} {
		row := item.row(tui.NerdGlyphs())
		line := stripANSIBytes(renderPickerRow(tui.Dark, row, false, pickerListColumns([]pickerRow{row}), width))
		require.Equal(t, width, runewidth.StringWidth(line))
		require.Contains(t, line, "older version", "width %d: %q", width, line)
		if width >= 60 {
			require.Contains(t, line, "resume", "width %d: %q", width, line)
		}
	}
}

func TestFinderLiveVersionsDoNotAddOrMarkAncestor(t *testing.T) {
	m := newFinderModel("/work", &finderSessionSource{})
	act := m.Open(0)
	raw := []finderItem{{Key: "/s/branch.jsonl", Label: "branch", Versions: []string{"/s/parent.jsonl"}}}
	require.True(t, m.ApplyResults(act.Gen, act.TabID, finderResults{Items: raw}, nil))
	m.SetLive([]finderItem{
		{Key: "/s/./parent.jsonl", Live: true, LiveID: "parent"},
		{Key: "/s/unrelated.jsonl", Live: true, LiveID: "other"},
	})
	require.Equal(t, []string{"/s/unrelated.jsonl", "/s/branch.jsonl"}, finderKeys(m.items))
	require.False(t, m.items[1].Live, "live parent does not make the branch live")
	require.Equal(t, "other", m.items[0].LiveID)

	m.SetLive([]finderItem{
		{Key: "/s/branch.jsonl", Live: true, LiveID: "branch"},
		{Key: "/s/parent.jsonl", Live: true, LiveID: "parent"},
	})
	require.Len(t, m.items, 1)
	require.True(t, m.items[0].Live)
	require.Equal(t, "branch", m.items[0].LiveID)
}

func TestFinderCursorFollowsVersionAndExactKeyWins(t *testing.T) {
	m := openFinderWithItems(t, finderItem{Key: "/s/parent.jsonl"}, finderItem{Key: "/s/other.jsonl"})
	m.cursor = 0
	act := finderRunes(m, "next")
	require.True(t, m.ApplyResults(act.Gen, act.TabID, finderResults{Items: []finderItem{
		{Key: "/s/other.jsonl"},
		{Key: "/s/branch.jsonl", Versions: []string{"/s/./parent.jsonl"}},
		{Key: "/s/old.jsonl", Older: true, Versions: []string{"/s/parent.jsonl"}},
	}}, nil))
	require.Equal(t, "/s/branch.jsonl", m.items[m.cursor].Key)

	// An exact match wins even when another row lists the same version.
	m.cursor = 0
	act = finderRunes(m, "exact")
	require.True(t, m.ApplyResults(act.Gen, act.TabID, finderResults{Items: []finderItem{
		{Key: "/s/branch.jsonl", Versions: []string{"/s/other.jsonl"}},
		{Key: "/s/other.jsonl"},
	}}, nil))
	require.Equal(t, "/s/other.jsonl", m.items[m.cursor].Key)

	m.SetLive(nil)
	require.Equal(t, "/s/other.jsonl", m.items[m.cursor].Key, "exact key survives a live refresh")
}

func TestFinderPinHelperPrefersKeyThenEarliestVersion(t *testing.T) {
	now := time.Now()
	pins := map[string]sessionpins.Pin{
		sessionpins.Key("/s/parent"): {Reason: "parent", PinnedAt: now.Add(-time.Hour)},
		sessionpins.Key("/s/older"):  {Reason: "older", PinnedAt: now.Add(-2 * time.Hour)},
	}
	versions := []string{"/s/parent", "/s/older"}
	pin, ok := finderPin("/s/branch", versions, pins)
	require.True(t, ok)
	require.Equal(t, "older", pin.Reason)

	pins[sessionpins.Key("/s/branch")] = sessionpins.Pin{Reason: "current", PinnedAt: now}
	pin, ok = finderPin("/s/branch", versions, pins)
	require.True(t, ok)
	require.Equal(t, "current", pin.Reason)

	// Older rows have no versions.
	_, ok = finderPin("/s/unpinned", nil, pins)
	require.False(t, ok)
	pin, ok = finderPin("/s/parent", nil, pins)
	require.True(t, ok)
	require.Equal(t, "parent", pin.Reason, "older rows use their own pin")
}

func TestFinderSetPinCommandUpdatesFamily(t *testing.T) {
	root, cwd := t.TempDir(), t.TempDir()
	base := time.Unix(1_700_002_100, 0)
	parent := finderVersionParent(t, root, cwd, base)
	branch := finderVersionBranch(t, parent, root, cwd, base)
	i := newFinderActionInteractive(t, root, "")
	openSettledFinder(t, i, "", 1)
	require.Equal(t, branch, i.finder.items[0].Key)
	ctx := context.Background()
	store := testPinStore(t, root)
	_, err := store.Set(ctx, parent, "parent reason")
	require.NoError(t, err)

	// Refresh so the parent pin is visible through the main row's Versions.
	i.mu.Lock()
	act := i.finder.Refresh()
	i.mu.Unlock()
	i.dispatchFinderSearch(ctx, act, 0)
	driveFinderLoop(t, i, func() bool { return !i.finder.loading })
	require.True(t, i.finder.items[0].Pinned)
	require.Equal(t, "parent reason", i.finder.items[0].PinReason)

	i.finderSetPin(ctx, i.finder.items[0], false, "")
	require.Empty(t, i.statusErr)
	require.Empty(t, loadTestPins(t, root))
	driveFinderLoop(t, i, func() bool { return !i.finder.loading })

	i.finderSetPin(ctx, i.finder.items[0], true, "branch reason")
	require.Empty(t, i.statusErr)
	pins := loadTestPins(t, root)
	require.Contains(t, pins, branch)
	require.NotContains(t, pins, parent)
	require.Equal(t, "branch reason", pins[branch].Reason)
}

func TestFinderUnpinWorksWithDeletedVersion(t *testing.T) {
	root, cwd := t.TempDir(), t.TempDir()
	base := time.Unix(1_700_002_200, 0)
	parent := finderVersionParent(t, root, cwd, base)
	branch := finderVersionBranch(t, parent, root, cwd, base)
	i := newFinderActionInteractive(t, root, "")
	store := testPinStore(t, root)
	ctx := context.Background()
	_, err := store.Set(ctx, parent, "parent")
	require.NoError(t, err)
	_, err = store.Set(ctx, branch, "branch")
	require.NoError(t, err)
	require.NoError(t, os.Remove(parent))

	i.finderSetPin(ctx, finderItem{Key: branch, Versions: []string{parent}}, false, "")
	require.Empty(t, i.statusErr)
	require.Empty(t, loadTestPins(t, root), "the deleted parent does not block unpinning")
}

func TestFinderSetPinUpdatesEveryVersion(t *testing.T) {
	m := openFinderWithItems(t, finderItem{Key: "/s/branch", Versions: []string{"/s/parent", "/s/old"}})
	m.pins = map[string]sessionpins.Pin{
		sessionpins.Key("/s/parent"): {Reason: "parent"},
		sessionpins.Key("/s/old"):    {Reason: "old"},
	}
	item := m.items[m.cursor]
	m.SetItemPin(item, false, "")
	require.Empty(t, m.pins)
	require.False(t, m.items[m.cursor].Pinned)
	require.Equal(t, []string{"/s/parent", "/s/old"}, m.items[m.cursor].Versions)

	m.SetItemPin(item, true, "new reason")
	require.Contains(t, m.pins, sessionpins.Key("/s/branch"))
	require.NotContains(t, m.pins, sessionpins.Key("/s/parent"))
	require.NotContains(t, m.pins, sessionpins.Key("/s/old"))
	require.Equal(t, "new reason", m.pins[sessionpins.Key("/s/branch")].Reason)
}

func TestFinderUnpinDropsUnreadableVersionPin(t *testing.T) {
	root, cwd := t.TempDir(), t.TempDir()
	base := time.Unix(1_700_002_300, 0)
	parent := finderVersionParent(t, root, cwd, base)
	branch := finderVersionBranch(t, parent, root, cwd, base)
	i := newFinderActionInteractive(t, root, "")
	ctx := context.Background()
	_, err := testPinStore(t, root).Set(ctx, parent, "parent")
	require.NoError(t, err)
	f, err := os.OpenFile(parent, os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = f.WriteString("{broken\n")
	require.NoError(t, err)
	require.NoError(t, f.Close())
	_, err = core.ManagedSessionMeta(ctx, root, parent)
	require.Error(t, err)

	i.finderSetPin(ctx, finderItem{Key: branch, Versions: []string{parent}}, false, "")
	require.Empty(t, i.statusErr)
	require.Contains(t, i.statusOK, "unpinned session")
	require.Empty(t, loadTestPins(t, root))

	// /pin on the other version drops it too.
	_, err = testPinStore(t, root).Set(ctx, parent, "parent")
	require.NoError(t, err)
	i.portInfo.SessionPath = branch
	i.runPinCommand(ctx, "")
	require.Empty(t, i.statusErr)
	require.Equal(t, "session unpinned", i.statusOK)
	require.Empty(t, loadTestPins(t, root))
}
