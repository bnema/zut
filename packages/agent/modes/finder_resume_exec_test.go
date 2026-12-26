package modes

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/bnema/zut/packages/agent/internal/sessionindex"
	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/agent/session/sessiontest"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/tui"
)

func finderExecMessages() []provider.Message {
	return []provider.Message{
		jumpTextMsg(provider.RoleUser, "start"),
		jumpTextMsg(provider.RoleAssistant, "first refactoring idea"),
		jumpTextMsg(provider.RoleUser, "ok"),
		jumpTextMsg(provider.RoleAssistant, "second refactoring pass"),
		jumpTextMsg(provider.RoleUser, "done"),
	}
}

// finderExecHit points at message 3 of finderExecMessages.
func finderExecItem(path string) finderItem {
	msgs := finderExecMessages()
	ref := sessionindex.HitRef{Path: path, MsgSeq: 3, TotalMsgs: len(msgs), Fingerprint: core.MessageTextFingerprint(msgs[3])}
	return finderItem{Key: path, Hits: []finderHit{{Ref: ref}}}
}

// expectFinderPortResume answers the daemon resume of a Finder pick: the
// target session is created from the picked (or forked) file and hydrates
// with finderExecMessages. Its specs are reported on the returned channel.
func expectFinderPortResume(t *testing.T, client *mockSessionClient, cwd string) <-chan session.CreateSpec {
	t.Helper()
	specs := make(chan session.CreateSpec, 1)
	var resumed string
	client.EXPECT().List(mock.Anything).Return(nil, nil).Once()
	client.EXPECT().Create(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, spec session.CreateSpec) (session.Info, error) {
		resumed = spec.ResumePath
		specs <- spec
		return session.Info{ID: "target"}, nil
	}).Once()
	target := sessiontest.NewPort(t)
	target.MockStatePort.EXPECT().Snapshot(mock.Anything).RunAndReturn(func(context.Context) (session.Snapshot, error) {
		return session.Snapshot{
			Info:     session.Info{ID: "target", CWD: cwd, SessionPath: resumed, Run: session.RunStateIdle},
			Seq:      3,
			Messages: finderExecMessages(),
		}, nil
	}).Once()
	expectPortSubscribe(target, make(chan session.Event), nil)
	client.EXPECT().Attach(mock.Anything, session.ID("target")).Return(target, nil).Once()
	return specs
}

// finishPortSwitch applies the asynchronous switch result on the test's
// stand-in for the Run loop.
func finishPortSwitch(t *testing.T, i *Interactive) {
	t.Helper()
	res := awaitResumeResult(t, i)
	require.NoError(t, res.err)
	i.applySessionResult(context.Background(), res)
}

func finderSearchQuery(t *testing.T, i *Interactive, q string) {
	t.Helper()
	i.finder.Open(0)
	finderRunes(i.finder, q)
}

func TestFinderOpenSameDirResumesWithoutReader(t *testing.T) {
	cwd := t.TempDir()
	i, client, root := newFinderExecPort(t, cwd)
	path := newTreeTestSession(t, root, cwd, finderExecMessages())
	specs := expectFinderPortResume(t, client, cwd)
	finderSearchQuery(t, i, "refacto")

	i.finderOpenItem(finderExecItem(path))
	runLoopCall(t, i)
	require.Equal(t, path, (<-specs).ResumePath)
	finishPortSwitch(t, i)
	require.Nil(t, i.searchReader, "enter opens the session, not a reader")
	require.Nil(t, i.pendingFinderJump)
	require.False(t, i.finder.Active())
}

func TestFinderOpenForkKeepsOriginal(t *testing.T) {
	cwd, other := t.TempDir(), t.TempDir()
	i, client, root := newFinderExecPort(t, cwd)
	path := newTreeTestSession(t, root, other, finderExecMessages())
	before, err := os.ReadFile(path)
	require.NoError(t, err)
	specs := expectFinderPortResume(t, client, cwd)
	finderSearchQuery(t, i, "refacto")

	i.finderOpenItem(finderExecItem(path))
	runLoopCall(t, i)
	i.handleFinderResumeKey(tui.Key{Kind: tui.KeyRune, Rune: 'n'})
	runLoopCall(t, i)
	newPath := (<-specs).ResumePath
	require.NotEqual(t, path, newPath)
	finishPortSwitch(t, i)
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, before, after, "original is byte-identical")
	require.Nil(t, i.searchReader)
	require.Contains(t, i.statusOK, "forked into")
}

func TestFinderOpenRejectsUnmanagedPath(t *testing.T) {
	cwd := t.TempDir()
	i, _, _ := newFinderExecPort(t, cwd)
	stray := filepath.Join(t.TempDir(), "stray.jsonl")
	require.NoError(t, os.WriteFile(stray, nil, 0o600))
	finderSearchQuery(t, i, "refacto")

	// The client mock fails the test on any resume call.
	i.finderOpenItem(finderExecItem(stray))
	runLoopCall(t, i)
	require.Contains(t, i.statusErr, "cannot open session")
	require.Nil(t, i.pendingFinderJump)
}

func TestFinderResumeCancelAndMismatchDropPendingJump(t *testing.T) {
	cwd, other := t.TempDir(), t.TempDir()
	i, _, root := newFinderExecPort(t, cwd)
	path := newTreeTestSession(t, root, other, finderExecMessages())
	finderSearchQuery(t, i, "refacto")
	i.finderOpenItem(finderExecItem(path))
	runLoopCall(t, i)
	require.NotNil(t, i.pendingFinderJump)
	i.finderExecuteResume(i.finderResume.plan, resumeChoiceCancel)
	require.Nil(t, i.pendingFinderJump)

	i.pendingFinderJump = &pendingFinderJump{path: path, note: "forked"}
	i.runPendingFinderJump(filepath.Join(root, "other.jsonl"))
	require.Nil(t, i.pendingFinderJump)
	require.NotContains(t, i.statusOK, "forked", "a mismatched session shows no note")
}

// newFinderExecPort builds a port-mode Interactive attached to a session
// in cwd.
func newFinderExecPort(t *testing.T, cwd string) (*Interactive, *mockSessionClient, string) {
	t.Helper()
	root := t.TempDir()
	i, _, client, _ := newTreePortInteractive(t, root, cwd, []provider.Message{jumpTextMsg(provider.RoleUser, "here")})
	i.cfg.Theme, i.cfg.Terminal, i.cfg.CWD, i.cfg.Version = tui.Dark, &alertTestTerminal{}, cwd, "test"
	i.finder = newFinderModel(cwd)
	return i, client, root
}

func expectPortCreate(t *testing.T, client *mockSessionClient, path string) chan session.CreateSpec {
	t.Helper()
	specs := make(chan session.CreateSpec, 1)
	client.EXPECT().List(mock.Anything).Return(nil, nil).Once()
	client.EXPECT().Create(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, spec session.CreateSpec) (session.Info, error) {
		specs <- spec
		return session.Info{}, context.Canceled
	}).Once()
	return specs
}

func TestFinderPortSwitchSendsSessionCWD(t *testing.T) {
	cwd, other := t.TempDir(), t.TempDir()
	i, client, root := newFinderExecPort(t, cwd)
	path := newTreeTestSession(t, root, other, finderExecMessages())
	specs := expectPortCreate(t, client, path)

	i.finderOpenItem(finderExecItem(path))
	runLoopCall(t, i)
	i.handleFinderResumeKey(tui.Key{Kind: tui.KeyRune, Rune: 'y'})
	spec := <-specs
	require.Equal(t, other, spec.CWD)
	require.Equal(t, path, spec.ResumePath)
	res := awaitResumeResult(t, i)
	require.Error(t, res.err)
	i.applySessionResult(context.Background(), res)
	require.Nil(t, i.pendingFinderJump, "a failed switch drops the jump")
}

func TestFinderPortForkSendsCurrentCWD(t *testing.T) {
	cwd, other := t.TempDir(), t.TempDir()
	i, client, root := newFinderExecPort(t, cwd)
	path := newTreeTestSession(t, root, other, finderExecMessages())
	specs := expectPortCreate(t, client, path)

	i.finderOpenItem(finderExecItem(path))
	runLoopCall(t, i)
	i.handleFinderResumeKey(tui.Key{Kind: tui.KeyRune, Rune: 'n'})
	runLoopCall(t, i)
	spec := <-specs
	require.Equal(t, cwd, spec.CWD)
	require.NotEqual(t, path, spec.ResumePath)
	meta, err := core.ManagedSessionMeta(context.Background(), root, spec.ResumePath)
	require.NoError(t, err)
	require.Equal(t, cwd, meta.CWD)
	require.Equal(t, spec.ResumePath, i.pendingFinderJump.path)
	awaitResumeResult(t, i)
}

func TestFinderPortAttachUsesLiveID(t *testing.T) {
	cwd, other := t.TempDir(), t.TempDir()
	i, client, _ := newFinderExecPort(t, cwd)
	// A live session outside the namespace root (agents/, --session files):
	// attaching must not require ManagedSessionMeta.
	path := filepath.Join(t.TempDir(), "elsewhere.jsonl")
	attached := make(chan session.ID, 1)
	client.EXPECT().Attach(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, id session.ID) (session.Port, error) {
		attached <- id
		return nil, context.Canceled
	}).Once()
	item := finderExecItem(path)
	item.Live, item.LiveID, item.LiveCWD = true, "live-7", other

	i.finderOpenItem(item)
	require.True(t, i.finderResume.Active())
	require.Equal(t, other, i.finderResume.plan.TargetCWD)
	require.False(t, i.finderResume.plan.CWDExists)
	i.handleFinderResumeKey(tui.Key{Kind: tui.KeyRune, Rune: 'y'})
	runLoopCall(t, i)
	require.Equal(t, session.ID("live-7"), <-attached)
	awaitResumeResult(t, i)
}

func TestFinderResumeEscDropsPendingJump(t *testing.T) {
	cwd, other := t.TempDir(), t.TempDir()
	i, _, root := newFinderExecPort(t, cwd)
	path := newTreeTestSession(t, root, other, finderExecMessages())
	finderSearchQuery(t, i, "refacto")
	i.finderOpenItem(finderExecItem(path))
	runLoopCall(t, i)
	require.NotNil(t, i.pendingFinderJump)

	// The client mock fails the test on any resume call.
	i.handleFinderResumeKey(tui.Key{Kind: tui.KeyEsc})
	require.False(t, i.finderResume.Active())
	require.Nil(t, i.pendingFinderJump)
}

func TestFinderPortSwitchCompletesAfterHeldAttach(t *testing.T) {
	cwd, other := t.TempDir(), t.TempDir()
	i, client, root := newFinderExecPort(t, cwd)
	path := newTreeTestSession(t, root, other, finderExecMessages())
	finderSearchQuery(t, i, "refacto")

	client.EXPECT().List(mock.Anything).Return(nil, nil).Once()
	client.EXPECT().Create(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, spec session.CreateSpec) (session.Info, error) {
		require.Equal(t, other, spec.CWD)
		return session.Info{ID: "target"}, nil
	}).Once()
	target := sessiontest.NewPort(t)
	target.MockStatePort.EXPECT().Snapshot(mock.Anything).Return(session.Snapshot{
		Info:     session.Info{ID: "target", CWD: other, SessionPath: path, Run: session.RunStateIdle},
		Seq:      3,
		Messages: finderExecMessages(),
	}, nil).Once()
	expectPortSubscribe(target, make(chan session.Event), nil)
	entered, release := expectHeldFinderAttach(client, target, nil)

	i.finderOpenItem(finderExecItem(path))
	runLoopCall(t, i)
	i.handleFinderResumeKey(tui.Key{Kind: tui.KeyRune, Rune: 'y'})
	runLoopCall(t, i)
	waitClosed(t, entered, "Finder attach started")
	checkFinderPickDuringCheckout(t, i, other)
	close(release)
	res := awaitResumeResult(t, i)
	require.NoError(t, res.err)
	require.False(t, i.applySessionResult(context.Background(), res))

	require.Equal(t, session.ID("target"), i.SessionID())
	require.Nil(t, i.searchReader)
	require.Nil(t, i.pendingFinderJump)
}

func TestFinderResumeRefusedWhileBusy(t *testing.T) {
	cwd, other := t.TempDir(), t.TempDir()
	i, _, root := newFinderExecPort(t, cwd)
	same := newTreeTestSession(t, root, cwd, finderExecMessages())
	away := newTreeTestSession(t, root, other, finderExecMessages())
	finderSearchQuery(t, i, "refacto")
	before := countJSONL(t, root)

	// Busy at open: no confirm, no resume, jump dropped. The client mock
	// fails the test on any resume call.
	i.busy = true
	i.finderOpenItem(finderExecItem(same))
	require.Equal(t, finderResumeBusyMsg, i.statusErr)
	require.Nil(t, i.pendingFinderJump)
	require.False(t, i.finderResume.Active())
	i.finderOpenItem(finderExecItem(away))
	require.False(t, i.finderResume.Active(), "no y/n prompt while busy")

	// Idle at open, busy by the time the user picks: switch and fork refused.
	for _, key := range []rune{'y', 'n'} {
		i.busy = false
		i.statusErr = ""
		i.finderOpenItem(finderExecItem(away))
		runLoopCall(t, i)
		require.True(t, i.finderResume.Active())
		i.busy = true
		i.handleFinderResumeKey(tui.Key{Kind: tui.KeyRune, Rune: key})
		require.Equal(t, finderResumeBusyMsg, i.statusErr)
		require.Nil(t, i.pendingFinderJump)
	}
	require.Equal(t, before, countJSONL(t, root), "fork wrote no new session")
}

func countJSONL(t *testing.T, root string) int {
	t.Helper()
	n := 0
	require.NoError(t, filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && filepath.Ext(p) == ".jsonl" {
			n++
		}
		return err
	}))
	return n
}

func TestFinderOpenCurrentSessionClosesFinder(t *testing.T) {
	cwd := t.TempDir()
	root := t.TempDir()
	i, _, _, path := newTreePortInteractive(t, root, cwd, finderExecMessages())
	i.cfg.Theme, i.cfg.Terminal, i.cfg.CWD = tui.Dark, &alertTestTerminal{}, cwd
	i.finder = newFinderModel(cwd)
	finderSearchQuery(t, i, "refacto")

	// Picking the attached session's file closes the Finder without a
	// reload; the client mock fails the test on any resume call.
	i.finderOpenItem(finderExecItem(path))
	require.Empty(t, i.loopCalls)
	require.Nil(t, i.searchReader)
	require.Nil(t, i.pendingFinderJump)
	require.False(t, i.finder.Active())
}

func TestFinderOpenCurrentLiveSessionClosesFinder(t *testing.T) {
	cwd := t.TempDir()
	root := t.TempDir()
	// A different file than the attached one: only the live id matches.
	path := newTreeTestSession(t, root, cwd, finderExecMessages())
	i, _, _, _ := newTreePortInteractive(t, root, cwd, finderExecMessages())
	i.cfg.Theme, i.cfg.Terminal, i.cfg.CWD = tui.Dark, &alertTestTerminal{}, cwd
	require.False(t, i.isCurrentFinderSession(path))
	i.finder = newFinderModel(cwd)
	finderSearchQuery(t, i, "refacto")

	// Live row for the attached session itself: no attach, no client call.
	item := finderExecItem(path)
	item.Live, item.LiveID, item.LiveCWD = true, string(i.SessionID()), cwd
	i.finderOpenItem(item)
	require.Empty(t, i.loopCalls)
	require.False(t, i.finderResume.Active())
	require.Nil(t, i.searchReader)
	require.Nil(t, i.pendingFinderJump)
	require.False(t, i.finder.Active())
}

func TestFinderOpenMarksLoadingUntilResolved(t *testing.T) {
	cwd := t.TempDir()
	i, client, root := newFinderExecPort(t, cwd)
	path := newTreeTestSession(t, root, cwd, finderExecMessages())
	expectFinderPortResume(t, client, cwd)
	finderSearchQuery(t, i, "refacto")
	i.finderOpenItem(finderExecItem(path))
	require.False(t, i.finder.Active())
	i.mu.Lock()
	loading, status := i.sessionLoading, i.statusOK
	i.mu.Unlock()
	require.True(t, loading, "busy guard covers the background lookup")
	require.Equal(t, "opening session…", status)
	require.False(t, i.canResumeSessionSelection())
	runLoopCall(t, i)
	finishPortSwitch(t, i)
	require.False(t, i.sessionLoading)
}

func TestFinderOpenShowsForkNoteOnly(t *testing.T) {
	cwd := t.TempDir()
	i, client, root := newFinderExecPort(t, cwd)
	path := newTreeTestSession(t, root, cwd, finderExecMessages())
	expectFinderPortResume(t, client, cwd)
	finderSearchQuery(t, i, "zzznomatch")
	item := finderExecItem(path)
	item.Hits = nil // title-only match
	i.finderOpenItem(item)
	runLoopCall(t, i)
	finishPortSwitch(t, i)
	require.Nil(t, i.searchReader)
	require.Empty(t, i.statusErr, "no misleading no-match error")

	i.pendingFinderJump = &pendingFinderJump{path: path, note: "forked into ~/x (new session)"}
	i.runPendingFinderJump(path)
	require.Equal(t, "forked into ~/x (new session)", i.statusOK)
	require.Empty(t, i.statusErr)
}

func TestFinderPortForkFailureRemovesOrphan(t *testing.T) {
	cwd, other := t.TempDir(), t.TempDir()
	i, client, root := newFinderExecPort(t, cwd)
	path := newTreeTestSession(t, root, other, finderExecMessages())
	client.EXPECT().List(mock.Anything).Return(nil, nil).Once()
	client.EXPECT().Create(mock.Anything, mock.Anything).Return(session.Info{ID: "target"}, nil).Once()
	entered, release := expectHeldFinderAttach(client, nil, context.Canceled)
	i.finderOpenItem(finderExecItem(path))
	runLoopCall(t, i)
	i.handleFinderResumeKey(tui.Key{Kind: tui.KeyRune, Rune: 'n'})
	runLoopCall(t, i)
	runLoopCall(t, i)
	waitClosed(t, entered, "Finder fork attach started")
	fork := i.pendingFinderJump.forkPath
	_, err := os.Stat(fork)
	require.NoError(t, err, "fork written before resume")
	checkFinderPickDuringCheckout(t, i, other)
	close(release)
	res := awaitResumeResult(t, i)
	require.Error(t, res.err)
	i.applySessionResult(context.Background(), res)
	_, err = os.Stat(fork)
	require.True(t, os.IsNotExist(err), "orphan fork removed")
	_, err = os.Stat(path)
	require.NoError(t, err, "original kept")
}

func expectHeldFinderAttach(client *mockSessionClient, target session.Port, err error) (entered, release chan struct{}) {
	entered, release = make(chan struct{}), make(chan struct{})
	client.EXPECT().Attach(mock.Anything, session.ID("target")).RunAndReturn(func(ctx context.Context, _ session.ID) (session.Port, error) {
		close(entered)
		select {
		case <-release:
			return target, err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}).Once()
	return entered, release
}

func checkFinderPickDuringCheckout(t *testing.T, i *Interactive, other string) {
	t.Helper()
	require.True(t, i.sessionLoading)
	jump := i.pendingFinderJump
	require.NotNil(t, jump)
	item := finderExecItem(filepath.Join(other, "second.jsonl"))
	item.Live, item.LiveID, item.LiveCWD = true, "second", other
	finderSearchQuery(t, i, "second") // Reopen Finder while the attach is held.
	i.finderOpenItem(item)
	require.Same(t, jump, i.pendingFinderJump, "a new pick must not replace the in-flight jump")
	require.False(t, i.finderResume.Active())
	require.Contains(t, i.statusErr, "already switching sessions")

	// Exercise the confirmation handler with a dialog that was already staged.
	plan := resumePlan{Path: item.Key, Live: true, LiveID: item.LiveID, TargetCWD: other, CurrentCWD: i.cfg.CWD}
	for _, key := range []tui.Key{{Kind: tui.KeyRune, Rune: 'y'}, {Kind: tui.KeyEsc}} {
		i.statusErr = ""
		i.openFinderResume(plan)
		require.True(t, i.finderResume.Active())
		i.handleFinderResumeKey(key)
		require.False(t, i.finderResume.Active())
		require.Same(t, jump, i.pendingFinderJump)
		if key.Kind == tui.KeyRune {
			require.Contains(t, i.statusErr, "already switching sessions")
		}
	}
}

// A picker resume carries the current session's live jail; an unknown jail
// (older daemon) leaves the new session on its configured default.
func TestFinderPortResumeKeepsLiveJail(t *testing.T) {
	for _, jailed := range []*bool{nil, ptrBool(true), ptrBool(false)} {
		cwd := t.TempDir()
		i, client, root := newFinderExecPort(t, cwd)
		i.mu.Lock()
		i.portInfo.Jailed = jailed
		i.mu.Unlock()
		path := newTreeTestSession(t, root, cwd, finderExecMessages())
		specs := expectPortCreate(t, client, path)
		i.portResumeSession(path, cwd)
		res := awaitResumeResult(t, i)
		require.Error(t, res.err)
		i.applySessionResult(context.Background(), res)
		select {
		case spec := <-specs:
			require.Equal(t, jailed, spec.Jail)
		default:
			t.Fatal("resume did not create a session")
		}
	}
}

func ptrBool(v bool) *bool { return &v }

// finderExecTwoHits is finderExecItem with hits on messages 1 and 3.
func finderExecTwoHits(path string) finderItem {
	msgs := finderExecMessages()
	item := finderItem{Key: path, Label: "proj · picked"}
	for _, seq := range []int{1, 3} {
		ref := sessionindex.HitRef{Path: path, MsgSeq: seq, TotalMsgs: len(msgs), Fingerprint: core.MessageTextFingerprint(msgs[seq])}
		item.Hits = append(item.Hits, finderHit{Ref: ref})
	}
	return item
}

func TestFinderPreviewKeysDoNotSwitchThenEnterOpens(t *testing.T) {
	cwd := t.TempDir()
	i, client, root := newFinderExecPort(t, cwd)
	path := newTreeTestSession(t, root, cwd, finderExecMessages())
	before := i.SessionID()
	i.finder = openFinderWithItems(t, finderExecTwoHits(path))
	finderRunes(i.finder, "refacto")
	act := i.finder.Refresh()
	require.True(t, i.finder.ApplyResults(act.Gen, act.TabID, finderResults{Items: []finderItem{finderExecTwoHits(path)}}, nil))
	ctx := context.Background()

	// The first hit (message 1) is selected; the tail is message 4, so the
	// preview must follow the hit, not the default focus. The client mock
	// fails the test on any resume call.
	i.handleKey(ctx, tui.Key{Kind: tui.KeyEnter, Alt: true})
	waitReader(t, i)
	cur, ok := readerCur(i)
	require.True(t, ok)
	require.Equal(t, 1, cur, "opens on the selected hit")
	require.Equal(t, before, i.SessionID(), "preview never switches")
	require.True(t, i.finder.Active(), "the finder stays open underneath")
	require.Contains(t, stripANSIBytes(readerFrame(i)[0]), "preview · proj · picked · refacto · 1/2")

	// Esc returns to the finder with its query and selection.
	i.handleKey(ctx, tui.Key{Kind: tui.KeyEsc})
	require.Nil(t, i.searchReader)
	require.True(t, i.finder.Active())
	require.Equal(t, "refacto", i.finder.Query())

	// Enter in the preview opens the session like Enter in the finder.
	i.handleKey(ctx, tui.Key{Kind: tui.KeyRune, Rune: '\r', Alt: true})
	waitReader(t, i)
	specs := expectFinderPortResume(t, client, cwd)
	i.handleKey(ctx, tui.Key{Kind: tui.KeyEnter})
	require.Nil(t, i.searchReader)
	require.False(t, i.finder.Active())
	runLoopCall(t, i)
	require.Equal(t, path, (<-specs).ResumePath)
	finishPortSwitch(t, i)
	require.Equal(t, session.ID("target"), i.SessionID())
	require.Nil(t, i.searchReader)
}

func TestFinderEnterKeyOpensWithoutPreview(t *testing.T) {
	cwd := t.TempDir()
	i, client, root := newFinderExecPort(t, cwd)
	path := newTreeTestSession(t, root, cwd, finderExecMessages())
	i.finder = openFinderWithItems(t, finderExecTwoHits(path))
	specs := expectFinderPortResume(t, client, cwd)
	i.handleKey(context.Background(), tui.Key{Kind: tui.KeyEnter})
	runLoopCall(t, i)
	require.Equal(t, path, (<-specs).ResumePath)
	finishPortSwitch(t, i)
	require.Equal(t, session.ID("target"), i.SessionID())
	require.Nil(t, i.searchReader)
	require.False(t, i.finder.Active())
}
