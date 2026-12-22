package modes

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/mattn/go-runewidth"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/bnema/zut/packages/agent/internal/sessionindex"
	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/agent/session/sessionmocks"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/tui"
)

func TestFinderOlderVersionRenameDeleteRefused(t *testing.T) {
	root, cwd := t.TempDir(), t.TempDir()
	base := time.Unix(1_700_003_000, 0)
	parent := finderVersionParent(t, root, cwd, base)
	branch := finderVersionBranch(t, parent, root, cwd, base)
	i := newFinderActionInteractive(t, root, "")
	openSettledFinder(t, i, "unique", 1)
	require.True(t, i.finder.items[0].Older)
	beforeParent, err := os.ReadFile(parent)
	require.NoError(t, err)
	beforeBranch, err := os.ReadFile(branch)
	require.NoError(t, err)

	i.finderRename(context.Background(), i.finder.items[0], "new title")
	require.Contains(t, i.statusErr, "older version")
	i.finderDelete(context.Background(), i.finder.items[0])
	require.Contains(t, i.statusErr, "older version")
	afterParent, err := os.ReadFile(parent)
	require.NoError(t, err)
	afterBranch, err := os.ReadFile(branch)
	require.NoError(t, err)
	require.Equal(t, beforeParent, afterParent)
	require.Equal(t, beforeBranch, afterBranch)
}

func TestFinderDeleteWholeFamily(t *testing.T) {
	root, cwd := t.TempDir(), t.TempDir()
	base := time.Unix(1_700_003_100, 0)
	parent := finderVersionParent(t, root, cwd, base)
	branch := finderVersionBranch(t, parent, root, cwd, base)
	branchSession, _, err := core.OpenSession(branch)
	require.NoError(t, err)
	require.NoError(t, branchSession.AppendMessage(finderVersionMessage(provider.RoleUser, "branch newest", base.Add(20*time.Second))))
	require.NoError(t, branchSession.Close())
	fork, err := core.BranchSession(parent, root, cwd, "v", 2)
	require.NoError(t, err)
	i := newFinderActionInteractive(t, root, "")
	openSettledFinder(t, i, "", 2)
	store := testPinStore(t, root)
	_, err = store.Set(context.Background(), parent, "parent")
	require.NoError(t, err)

	var item finderItem
	for _, candidate := range i.finder.items {
		if candidate.Key == branch {
			item = candidate
		}
	}
	require.NotEmpty(t, item.Key)
	i.finderDeleteNow(context.Background(), item)
	require.NoFileExists(t, parent)
	require.NoFileExists(t, branch)
	require.FileExists(t, fork, "voluntary fork is a separate session")
	require.Empty(t, loadTestPins(t, root))
	require.Contains(t, i.statusOK, "2 versions")
	driveFinderLoop(t, i, func() bool { return !i.finderUpdating && !i.finder.loading })
	require.Eventually(t, func() bool {
		res, queryErr := i.finderIndex.Query(context.Background(), sessionindex.Query{Text: "shared"})
		if queryErr != nil {
			return false
		}
		for _, match := range res.Sessions {
			if match.Doc.Path == parent || match.Doc.Path == branch {
				return false
			}
		}
		return true
	}, 5*time.Second, 10*time.Millisecond)
	res, err := i.finderIndex.Query(context.Background(), sessionindex.Query{Text: "shared"})
	require.NoError(t, err)
	for _, match := range res.Sessions {
		require.NotEqual(t, parent, match.Doc.Path)
		require.NotEqual(t, branch, match.Doc.Path)
	}
}

func TestFinderDeletePromptVersions(t *testing.T) {
	for _, tc := range []struct {
		versions int
		contains string
	}{
		{0, " delete label? y confirm · any key cancel"},
		{1, " delete label and its other version? y confirm · any key cancel"},
		{2, " delete label and its 2 other versions? y confirm · any key cancel"},
	} {
		require.Equal(t, tc.contains, strings.TrimRight(finderDeletePrompt("label", tc.versions, 120), " "))
		for _, width := range []int{20, 30, 40, 60, 120} {
			got := finderDeletePrompt(strings.Repeat("long label ", 10), tc.versions, width)
			require.Equal(t, width, runewidth.StringWidth(got))
			if width >= 40 {
				require.Contains(t, got, "y confirm · any key cancel")
			}
			if tc.versions > 0 && width >= 40 {
				require.Contains(t, got, "version")
			}
			if width == 120 && tc.versions == 0 {
				require.Contains(t, got, "? y confirm · any key cancel")
			}
		}
	}
}

func TestFinderDeleteRefusesLiveParentAndActiveParent(t *testing.T) {
	for _, tc := range []struct {
		name   string
		active bool
		live   bool
	}{
		{"live parent", false, true},
		{"active parent", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, cwd := t.TempDir(), t.TempDir()
			base := time.Unix(1_700_003_200, 0)
			parent := finderVersionParent(t, root, cwd, base)
			branch := finderVersionBranch(t, parent, root, cwd, base)
			current := ""
			if tc.active {
				current = parent
			}
			var client *mockSessionClient
			if tc.live {
				client = newMockSessionClient(t)
				client.EXPECT().List(mock.Anything).Return([]session.Info{{ID: "parent-live", SessionPath: parent}}, nil).Maybe()
			} else {
				client = newMockSessionClient(t)
				client.EXPECT().List(mock.Anything).Return(nil, nil).Maybe()
			}
			i := NewInteractive(InteractiveConfig{Theme: tui.Dark, Terminal: &alertTestTerminal{}, Port: sessionmocks.NewMockPort(t), Client: client, CWD: cwd, SessionsRoot: root})
			i.portInfo.SessionPath = current
			i.finderDelay, i.finderRetryDelay = 0, 0
			t.Cleanup(i.closeFinderIndex)
			t.Cleanup(i.closeFinder)
			openSettledFinder(t, i, "", 1)
			i.finderDelete(context.Background(), i.finder.items[0])
			driveFinderLoop(t, i, func() bool { return i.statusErr != "" })
			require.Contains(t, i.statusErr, "cannot delete")
			require.FileExists(t, parent)
			require.FileExists(t, branch)
		})
	}
}

func TestFinderDeleteRelistRefusesNewLiveVersion(t *testing.T) {
	root, cwd := t.TempDir(), t.TempDir()
	base := time.Unix(1_700_003_300, 0)
	parent := finderVersionParent(t, root, cwd, base)
	branch := finderVersionBranch(t, parent, root, cwd, base)
	client := newMockSessionClient(t)
	client.EXPECT().List(mock.Anything).Return(nil, nil).Once()
	i := NewInteractive(InteractiveConfig{Theme: tui.Dark, Terminal: &alertTestTerminal{}, Port: sessionmocks.NewMockPort(t), Client: client, CWD: cwd, SessionsRoot: root})
	i.finderDelay, i.finderRetryDelay = 0, 0
	t.Cleanup(i.closeFinderIndex)
	t.Cleanup(i.closeFinder)
	openSettledFinder(t, i, "", 1)
	client.EXPECT().List(mock.Anything).Return([]session.Info{{ID: "late", SessionPath: parent}}, nil).Once()
	i.finderDelete(context.Background(), i.finder.items[0])
	driveFinderLoop(t, i, func() bool { return i.statusErr != "" })
	require.Contains(t, i.statusErr, "another version")
	require.FileExists(t, parent)
	require.FileExists(t, branch)
}

func TestFinderDeleteRefusesWhenRowMissesNewBranch(t *testing.T) {
	root, cwd := t.TempDir(), t.TempDir()
	base := time.Unix(1_700_003_350, 0)
	parent := finderVersionParent(t, root, cwd, base)
	branch := finderVersionBranch(t, parent, root, cwd, base)
	i := newFinderActionInteractive(t, root, "")
	openSettledFinder(t, i, "", 1)
	item := i.finder.items[0]
	// A tree checkout after the row was built: the session in use.
	newest, err := core.BranchSessionHidden(branch, root, cwd, "v", 2)
	require.NoError(t, err)
	i.portInfo.SessionPath = newest

	i.finderDelete(context.Background(), item)
	driveFinderLoop(t, i, func() bool { return i.statusErr != "" && !i.finderUpdating && !i.finder.loading })
	require.Contains(t, i.statusErr, "newer version")
	for _, path := range []string{parent, branch, newest} {
		require.FileExists(t, path)
	}
	require.Len(t, i.finder.items[0].Versions, 2, "the refreshed row knows the new branch")
}

func TestFinderDeleteNamesUnreadableVersion(t *testing.T) {
	root, cwd := t.TempDir(), t.TempDir()
	base := time.Unix(1_700_003_355, 0)
	parent := finderVersionParent(t, root, cwd, base)
	branch := finderVersionBranch(t, parent, root, cwd, base)
	f, err := os.OpenFile(branch, os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = f.WriteString("{broken\n")
	require.NoError(t, err)
	require.NoError(t, f.Close())
	i := newFinderActionInteractive(t, root, "")
	openSettledFinder(t, i, "", 1)
	require.Equal(t, parent, i.finder.items[0].Key)

	i.finderDelete(context.Background(), i.finder.items[0])
	driveFinderLoop(t, i, func() bool { return i.statusErr != "" })
	require.Contains(t, i.statusErr, "cannot read another version")
	require.Contains(t, i.statusErr, friendlyPath(branch))
	require.FileExists(t, parent)
	require.FileExists(t, branch)
}

func TestFinderRenameRefusesLiveMainRowFromOlderVersion(t *testing.T) {
	root, cwd := t.TempDir(), t.TempDir()
	base := time.Unix(1_700_003_360, 0)
	parent := finderVersionParent(t, root, cwd, base)
	finderVersionBranch(t, parent, root, cwd, base)
	i := newFinderActionInteractive(t, root, parent)
	openSettledFinder(t, i, "", 1)
	item := i.finder.items[0]
	item.Live = true
	i.finderRename(context.Background(), item, "new title")
	require.Contains(t, i.statusErr, "running session")
}

func TestFinderRenameFollowsMovedRow(t *testing.T) {
	m := openFinderWithItems(t, finderItem{Key: "/s/parent.jsonl", Title: "old"})
	m.HandleKey(tui.Key{Kind: tui.KeyCtrlR})
	m.rename = []rune("typed title")
	m.items = []finderItem{{Key: "/s/other.jsonl"}, {Key: "/s/branch.jsonl", Versions: []string{"/s/parent.jsonl"}}}
	act := m.HandleKey(tui.Key{Kind: tui.KeyEnter})
	require.Equal(t, finderActionRename, act.Kind)
	require.Equal(t, "/s/branch.jsonl", act.Item.Key)
	require.Equal(t, "typed title", act.Title)

	m.HandleKey(tui.Key{Kind: tui.KeyCtrlR})
	m.items = []finderItem{{Key: "/s/unrelated.jsonl"}}
	require.Equal(t, finderActionNone, m.HandleKey(tui.Key{Kind: tui.KeyEnter}).Kind)
	require.Contains(t, m.err, "nothing was saved")
}

func TestFinderRemoveItemHidesOlderRows(t *testing.T) {
	rows := []finderItem{{Key: "main", Versions: []string{"old"}}, {Key: "old", Older: true}, {Key: "other"}}
	m := openFinderWithItems(t, rows...)
	m.RemoveItem("old", "main")
	require.Equal(t, []string{"other"}, finderKeys(m.items))
	require.Equal(t, []string{"other"}, finderKeys(m.applyOverlay(rows)), "stale results stay hidden")
}

func TestFinderDeleteSkipsMissingVersion(t *testing.T) {
	root, cwd := t.TempDir(), t.TempDir()
	base := time.Unix(1_700_003_400, 0)
	parent := finderVersionParent(t, root, cwd, base)
	branch := finderVersionBranch(t, parent, root, cwd, base)
	i := newFinderActionInteractive(t, root, "")
	store := testPinStore(t, root)
	_, err := store.Set(context.Background(), parent, "parent")
	require.NoError(t, err)
	require.NoError(t, os.Remove(parent))
	i.finderDeleteNow(context.Background(), finderItem{Key: branch, Versions: []string{parent}})
	require.NoFileExists(t, branch)
	require.Empty(t, i.statusErr)
}

func TestFinderDeleteMidwayFailureKeepsRow(t *testing.T) {
	root, cwd := t.TempDir(), t.TempDir()
	base := time.Unix(1_700_003_500, 0)
	parent := finderVersionParent(t, root, cwd, base)
	branch := finderVersionBranch(t, parent, root, cwd, base)
	i := newFinderActionInteractive(t, root, "")
	openSettledFinder(t, i, "", 1)
	item := i.finder.items[0]
	require.Equal(t, branch, item.Key)
	require.Equal(t, []string{parent}, item.Versions)

	// A directory where the main file was: the parent is deleted first, then
	// the main file fails.
	require.NoError(t, os.Remove(branch))
	require.NoError(t, os.Mkdir(branch, 0o700))
	require.NoError(t, os.WriteFile(branch+"/child", nil, 0o600))
	i.finderDeleteNow(context.Background(), item)
	require.Contains(t, i.statusErr, "1 files already deleted")
	require.NoFileExists(t, parent)
	require.Equal(t, []string{branch}, finderKeys(i.finder.items))
	driveFinderLoop(t, i, func() bool { return !i.finderUpdating && !i.finder.loading })
}

func TestRunPinCommandAcrossVersions(t *testing.T) {
	root, cwd := t.TempDir(), t.TempDir()
	base := time.Unix(1_700_003_600, 0)
	parent := finderVersionParent(t, root, cwd, base)
	branch := finderVersionBranch(t, parent, root, cwd, base)
	i := newFinderActionInteractive(t, root, branch)
	index := newFinderTestIndex(t, root)
	i.finderIndex = index
	store := testPinStore(t, root)
	_, err := store.Set(context.Background(), parent, "parent reason")
	require.NoError(t, err)
	ctx := context.Background()

	i.runPinCommand(ctx, "")
	require.Empty(t, i.statusErr)
	require.Empty(t, loadTestPins(t, root), "parent pin unpins active branch family")

	_, err = store.Set(ctx, parent, "old reason")
	require.NoError(t, err)
	i.runPinCommand(ctx, "new reason")
	require.Empty(t, i.statusErr)
	pins := loadTestPins(t, root)
	require.NotContains(t, pins, parent)
	require.Equal(t, "new reason", pins[branch].Reason)
}

func TestRunPinCommandFromOlderVersion(t *testing.T) {
	root, cwd := t.TempDir(), t.TempDir()
	base := time.Unix(1_700_003_650, 0)
	parent := finderVersionParent(t, root, cwd, base)
	branch := finderVersionBranch(t, parent, root, cwd, base)
	i := newFinderActionInteractive(t, root, parent)
	_, err := testPinStore(t, root).Set(context.Background(), branch, "latest")
	require.NoError(t, err)

	i.runPinCommand(context.Background(), "")
	require.Equal(t, "session unpinned", i.statusOK)
	require.Empty(t, loadTestPins(t, root))
}

func TestRunPinCommandUnindexedSessionStillWorks(t *testing.T) {
	root := t.TempDir()
	path := writeFinderSession(t, root, "/work/a", "current", "x")
	i := newFinderActionInteractive(t, root, path)
	i.runPinCommand(context.Background(), "reason")
	require.Empty(t, i.statusErr)
	require.Contains(t, loadTestPins(t, root), path)
	i.runPinCommand(context.Background(), "")
	require.Empty(t, loadTestPins(t, root))
}

func TestSearchReaderEarlierVersionHit(t *testing.T) {
	root, cwd := t.TempDir(), t.TempDir()
	base := time.Unix(1_700_003_700, 0)
	parent := finderVersionParent(t, root, cwd, base)
	s, _, err := core.OpenSession(parent)
	require.NoError(t, err)
	summary := finderVersionMessage(provider.RoleUser, "summary", base.Add(5*time.Second))
	summary.Meta = map[string]string{"compaction": "true"}
	tail := finderVersionMessage(provider.RoleUser, "tail question", base.Add(6*time.Second))
	require.NoError(t, s.AppendCompaction([]provider.Message{summary, tail}))
	require.NoError(t, s.Close())
	branch, err := core.BranchSessionHidden(parent, root, cwd, "v", 2)
	require.NoError(t, err)
	s, _, err = core.OpenSession(branch)
	require.NoError(t, err)
	require.NoError(t, s.AppendMessage(finderVersionMessage(provider.RoleAssistant, "new answer", base.Add(7*time.Second))))
	require.NoError(t, s.Close())
	index := newFinderTestIndex(t, root)
	res, err := index.Query(context.Background(), sessionindex.Query{Text: "shared", Mode: sessionindex.ModeMessages})
	require.NoError(t, err)
	var hit *sessionindex.HitRef
	for _, match := range res.Sessions {
		for _, ref := range match.Hits {
			if ref.Path == parent {
				h := ref
				hit = &h
			}
		}
	}
	require.NotNil(t, hit, "expected a parent-file hit")

	i := newFinderActionInteractive(t, root, branch)
	item := finderItem{Key: branch, Versions: []string{parent}}
	i.openSearchReader(item, searchReaderTarget{terms: []string{"shared"}, hit: hit})
	waitReader(t, i)
	require.NotNil(t, i.searchReader)
	require.Contains(t, readerNote(i), "earlier version")
	cur, ok := readerCur(i)
	require.True(t, ok)
	require.GreaterOrEqual(t, cur, 0)

	// Enter still opens the main item, not the parent hit file. Since the
	// branch is already current, this closes the preview without a jump.
	i.handleSearchReaderKey(tui.Key{Kind: tui.KeyEnter})
	require.Equal(t, branch, i.currentSessionPath())
	require.Nil(t, i.pendingFinderJump)
}

func TestSearchReaderOlderRowReadsAncestorHit(t *testing.T) {
	root, cwd := t.TempDir(), t.TempDir()
	base := time.Unix(1_700_003_750, 0)
	parent := finderVersionParent(t, root, cwd, base)
	branch := finderVersionBranch(t, parent, root, cwd, base)
	r := &searchReader{
		loadCtx: context.Background(), root: root, item: finderItem{Key: branch, Older: true},
		target: searchReaderTarget{hit: &sessionindex.HitRef{Path: parent}},
	}
	path, earlier, err := r.previewPath()
	require.NoError(t, err)
	require.True(t, earlier)
	require.Equal(t, parent, path)
}

func TestSearchReaderRejectsHitOutsideVersions(t *testing.T) {
	root, cwd := t.TempDir(), t.TempDir()
	base := time.Unix(1_700_003_800, 0)
	parent := finderVersionParent(t, root, cwd, base)
	branch := finderVersionBranch(t, parent, root, cwd, base)
	outside := writeFinderSession(t, root, cwd, "outside", "shared outside")
	i := newFinderActionInteractive(t, root, branch)
	before, err := os.ReadFile(outside)
	require.NoError(t, err)
	hit := &sessionindex.HitRef{Path: outside, MsgSeq: 0, TotalMsgs: 1, Fingerprint: 1}
	i.openSearchReader(finderItem{Key: branch, Versions: []string{parent}}, searchReaderTarget{terms: []string{"shared"}, hit: hit})
	waitReader(t, i)
	after, err := os.ReadFile(outside)
	require.NoError(t, err)
	require.Equal(t, before, after, "crafted hit file was not read or changed")
	if i.searchReader != nil {
		require.NotContains(t, readerNote(i), "earlier version")
	}
}

func TestSearchReaderUnknownHitPathStillValidatesItem(t *testing.T) {
	outside := t.TempDir() + "/outside.jsonl"
	r := &searchReader{
		loadCtx: context.Background(), root: t.TempDir(), item: finderItem{Key: outside},
		target: searchReaderTarget{hit: &sessionindex.HitRef{Path: "/elsewhere.jsonl"}},
	}
	_, earlier, err := r.previewPath()
	require.Error(t, err, "the item's own file is not managed")
	require.False(t, earlier)
}

func TestFinderDeleteRelistErrorRefusesFamily(t *testing.T) {
	root, cwd := t.TempDir(), t.TempDir()
	base := time.Unix(1_700_003_900, 0)
	parent := finderVersionParent(t, root, cwd, base)
	branch := finderVersionBranch(t, parent, root, cwd, base)
	client := newMockSessionClient(t)
	client.EXPECT().List(mock.Anything).Return(nil, nil).Once()
	i := NewInteractive(InteractiveConfig{Theme: tui.Dark, Terminal: &alertTestTerminal{}, Port: sessionmocks.NewMockPort(t), Client: client, CWD: cwd, SessionsRoot: root})
	i.finderDelay, i.finderRetryDelay = 0, 0
	t.Cleanup(i.closeFinderIndex)
	t.Cleanup(i.closeFinder)
	openSettledFinder(t, i, "", 1)
	client.EXPECT().List(mock.Anything).Return(nil, errors.New("down")).Once()
	i.finderDelete(context.Background(), i.finder.items[0])
	driveFinderLoop(t, i, func() bool { return i.statusErr != "" })
	require.Contains(t, i.statusErr, "delete refused")
	require.FileExists(t, parent)
	require.FileExists(t, branch)
}
