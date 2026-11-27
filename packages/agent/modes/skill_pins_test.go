package modes

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/agent/session/sessionmocks"
	"github.com/bnema/zut/packages/agent/skills"
	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/tui"
	"github.com/mattn/go-runewidth"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func reviewSkillList() session.SkillList {
	return session.SkillList{Skills: []session.SkillEntry{{Name: "review", Aliases: []string{"group/review"}, Body: "Inspect carefully.", Source: "project"}}}
}

func pinKey(r rune) tui.Key { return tui.Key{Kind: tui.KeyRune, Rune: r} }

func pinnedInfo(pending ...session.PinnedSkill) session.Info {
	return session.Info{ID: "s1", Run: session.RunStateIdle, SkillPins: &session.SkillPinsInfo{Pending: pending}}
}

// The notice renders the session's pending pins with their scopes, once each.
func TestSkillPinsNoticeFromInfo(t *testing.T) {
	pins := &session.SkillPinsInfo{Pending: []session.PinnedSkill{{Name: "everywhere", Global: true}, {Name: "local", Project: true}, {Name: "shared", Project: true, Global: true}, {Name: "plain"}}}
	text := stripANSIBytes(strings.Join(skillPinsNotice(pins, tui.Theme{}, 120), "\n"))
	for _, want := range []string{"local (project)", "everywhere (global)", "shared (project + global)", "plain"} {
		require.Contains(t, text, want)
	}
	require.Equal(t, 1, strings.Count(text, "shared"))
	require.Empty(t, skillPinsNotice(nil, tui.Theme{}, 80))
	require.Empty(t, skillPinsNotice(&session.SkillPinsInfo{Warnings: []string{"w"}}, tui.Theme{}, 80))
	wide := &session.SkillPinsInfo{Pending: []session.PinnedSkill{{Name: strings.Repeat("界", 30)}}}
	for _, width := range []int{1, 4, 12, 30, 80} {
		for _, row := range skillPinsNotice(wide, tui.Theme{}, width) {
			require.LessOrEqual(t, runewidth.StringWidth(stripANSIBytes(row)), width)
		}
	}
}

// The attached session's Info drives the rendered notice and its warnings,
// which are shown once in the reload error list.
func TestSkillPinsNoticeFollowsSessionInfo(t *testing.T) {
	info := pinnedInfo(session.PinnedSkill{Name: "review", Global: true})
	info.SkillPins.Warnings = []string{`pinned skill "gone" is unavailable`}
	term := &residentIndicatorTerminal{cols: 100, rows: 30}
	i := newQueuePortInteractive(t, sessionmocks.NewMockPort(t), session.Snapshot{Info: info}, InteractiveConfig{Terminal: term, Theme: tui.Dark})
	i.rend.Resize(term.cols, term.rows)
	i.redraw()
	require.Contains(t, stripANSIBytes(term.String()), "review (global)")
	i.mu.Lock()
	i.applyInfoLocked(info)
	require.Equal(t, []string{`skill pins: pinned skill "gone" is unavailable`}, i.reloadErrors)
	i.applyInfoLocked(session.Info{ID: "s1"})
	i.mu.Unlock()
	require.Empty(t, skillPinsNotice(i.portInfo.SkillPins, tui.Theme{}, 80))
}

func submitted(t *testing.T, ch <-chan session.Input) session.Input {
	t.Helper()
	select {
	case in := <-ch:
		return in
	case <-time.After(5 * time.Second):
		t.Fatal("Submit was not called")
		return session.Input{}
	}
}

// Generated prompts (/study) opt out of pinned skills; typed input keeps
// the default. Extension prompt actions run in the session.
func TestGeneratedPromptsSubmitWithoutSkillPins(t *testing.T) {
	port := sessionmocks.NewMockPort(t)
	called := make(chan session.Input, 4)
	port.EXPECT().Submit(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, in session.Input) error { called <- in; return nil }).Times(2)
	i := newQueuePortInteractive(t, port, session.Snapshot{Info: pinnedInfo(session.PinnedSkill{Name: "review"})}, InteractiveConfig{CWD: t.TempDir()})

	i.runSlash(context.Background(), "/study")
	require.True(t, submitted(t, called).NoSkillPins, "/study")
	i.Submit("typed request")
	in := submitted(t, called)
	require.False(t, in.NoSkillPins, "editor submit")
	require.Equal(t, "typed request", in.Text)
}

// p/g in the picker toggle through the session, then refresh from a new
// listing; failures keep the picker and report the save error.
func TestSkillsPickerPinKeysToggleThenRelist(t *testing.T) {
	port := sessionmocks.NewMockPort(t)
	first := reviewSkillList()
	first.Warnings = []string{"load pinned skills: bad"}
	port.EXPECT().SkillList(mock.Anything).Return(first, nil).Once()
	i := newQueuePortInteractive(t, port, session.Snapshot{Info: session.Info{ID: "s1"}}, InteractiveConfig{})
	i.openSkillsDialog()
	runLoopCall(t, i)
	require.True(t, i.skillsDialog.Active())
	require.True(t, i.skillsDialog.canPin)
	require.Contains(t, i.reloadErrors, "skill pins: load pinned skills: bad")

	toggled := make(chan struct{})
	port.EXPECT().ToggleSkillPin(mock.Anything, "review", true).RunAndReturn(func(context.Context, string, bool) error { close(toggled); return nil }).Once()
	relisted := reviewSkillList()
	relisted.Pins = skills.Pins{Global: []string{"review"}, Project: []string{"group/review"}}
	port.EXPECT().SkillList(mock.Anything).Return(relisted, nil).Once()
	require.True(t, i.handleSkillPinKey(pinKey('g')))
	waitSignal(t, toggled, "ToggleSkillPin")
	runLoopCall(t, i) // toggle result, starts the relist
	require.Equal(t, "skill pins updated", i.statusOK)
	runLoopCall(t, i) // relist result
	require.Equal(t, "[pg] ", i.skillsDialog.pinMarker(i.skillsDialog.skills[0]), "alias pins resolve to the skill")

	port.EXPECT().ToggleSkillPin(mock.Anything, "review", false).Return(errors.New("read-only")).Once()
	require.True(t, i.handleSkillPinKey(pinKey('p')))
	runLoopCall(t, i)
	require.Contains(t, i.statusErr, "read-only")
	require.Empty(t, i.statusOK)

	// Body view and other keys are not pin keys.
	require.False(t, i.handleSkillPinKey(pinKey('x')))
	i.skillsDialog.HandleKey(tui.Key{Kind: tui.KeyEnter})
	require.False(t, i.handleSkillPinKey(pinKey('g')))
}

// A daemon without skill_list gets a hint and a read-only, empty picker.
func TestSkillsPickerOldDaemonHint(t *testing.T) {
	port := sessionmocks.NewMockPort(t)
	port.EXPECT().SkillList(mock.Anything).Return(session.SkillList{}, fmt.Errorf("skill list: %w", session.ErrUnknownRequest)).Once()
	i := newQueuePortInteractive(t, port, session.Snapshot{Info: session.Info{ID: "s1"}}, InteractiveConfig{})
	i.openSkillsDialog()
	runLoopCall(t, i)
	require.Equal(t, skillListUnsupported, i.statusErr)
	require.True(t, i.skillsDialog.Active())
	require.Empty(t, i.skillsDialog.skills)
	rendered := stripANSIBytes(strings.Join(i.skillsDialog.Render(tui.Theme{}, 100), "\n"))
	require.NotContains(t, rendered, "p: project pin")
	require.False(t, i.handleSkillPinKey(pinKey('p')))
}

// /skill:<name> expands from the cached listing without asking again, and
// the /skill: suggester shows it.
func TestSkillCommandExpandsFromCachedList(t *testing.T) {
	port := sessionmocks.NewMockPort(t)
	port.EXPECT().SkillList(mock.Anything).Return(reviewSkillList(), nil).Once()
	called := make(chan session.Input, 2)
	port.EXPECT().Submit(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, in session.Input) error { called <- in; return nil }).Twice()
	i := newQueuePortInteractive(t, port, session.Snapshot{Info: session.Info{ID: "s1"}}, InteractiveConfig{})
	i.runSlash(context.Background(), "/skill:review first")
	runLoopCall(t, i)
	require.Contains(t, submitted(t, called).Text, "Inspect carefully.")
	i.runSlash(context.Background(), "/skill:group/review second")
	in := submitted(t, called)
	require.Contains(t, in.Text, "Inspect carefully.")
	require.Contains(t, in.Text, "second")
	// Suggester relist, then a miss relists before reporting the skill.
	port.EXPECT().SkillList(mock.Anything).Return(reviewSkillList(), nil).Twice()
	i.mu.Lock()
	i.refreshSkillSuggestionsLocked() // shows the cache, then relists
	i.mu.Unlock()
	require.Equal(t, []string{"/skill:review"}, commandNames(i.suggest.skills))
	runLoopCall(t, i)
	i.runSlash(context.Background(), "/skill:missing")
	runLoopCall(t, i)
	require.Contains(t, i.statusErr, `unknown skill "missing"`)
}

// Input history shows the typed draft, not the pinned-skill expansion the
// session stored in the transcript; lookalike user text is never changed.
func TestInputHistoryShowsRawPinnedDraft(t *testing.T) {
	selected := []*skills.Skill{{Name: "review", Body: "Inspect carefully."}}
	lookalike := skills.PreloadPromptHeader + "user-written text"
	msgs := []provider.Message{
		{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: skills.PreloadPrompt(selected, "user draft")}}},
		{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: lookalike}}},
		{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: skills.PreloadPrompt(selected, "unrecorded")}}},
	}
	i := newHistoryPortInteractive(t, msgs, InteractiveConfig{})
	i.mu.Lock()
	i.portInfo = pinnedInfo(session.PinnedSkill{Name: "review"})
	i.recordPinnedDraftLocked(session.Input{Text: "user draft", Origin: session.InputOriginUser})
	i.recordPinnedDraftLocked(session.Input{Text: "generated", Origin: session.InputOriginUser, NoSkillPins: true})
	i.portInfo = session.Info{}
	i.recordPinnedDraftLocked(session.Input{Text: "after pins", Origin: session.InputOriginUser})
	require.Equal(t, []string{"user draft"}, i.skillPins.drafts)
	i.mu.Unlock()
	history := i.inputHistory()
	require.Equal(t, []string{"user draft", lookalike, skills.PreloadPrompt(selected, "unrecorded")}, history)
}

// A session cwd change (from this or another client) drops the cached skill
// list; an Info with the same cwd keeps it.
func TestSkillListCacheDroppedOnCWDChange(t *testing.T) {
	port := sessionmocks.NewMockPort(t)
	port.EXPECT().SkillList(mock.Anything).Return(reviewSkillList(), nil).Once()
	i := newQueuePortInteractive(t, port, session.Snapshot{Info: session.Info{ID: "s1", CWD: "/a"}}, InteractiveConfig{})
	i.openSkillsDialog()
	runLoopCall(t, i)
	i.mu.Lock()
	defer i.mu.Unlock()
	_, ok := i.cachedSkillsLocked()
	require.True(t, ok)
	i.applyInfoLocked(session.Info{ID: "s1", CWD: "/a", Run: session.RunStateRunning})
	_, ok = i.cachedSkillsLocked()
	require.True(t, ok, "same cwd keeps the list")
	i.applyInfoLocked(session.Info{ID: "s1", CWD: "/b"})
	_, ok = i.cachedSkillsLocked()
	require.False(t, ok, "a cwd change drops the list")
}

// A list fetched before a drop is shown to its caller but not cached.
func TestSkillListFetchedBeforeDropIsNotCached(t *testing.T) {
	port := sessionmocks.NewMockPort(t)
	port.EXPECT().SkillList(mock.Anything).Return(reviewSkillList(), nil).Once()
	i := newQueuePortInteractive(t, port, session.Snapshot{Info: session.Info{ID: "s1", CWD: "/a"}}, InteractiveConfig{})
	i.openSkillsDialog()
	i.mu.Lock()
	i.applyInfoLocked(session.Info{ID: "s1", CWD: "/b"})
	i.mu.Unlock()
	runLoopCall(t, i)
	i.mu.Lock()
	defer i.mu.Unlock()
	_, ok := i.cachedSkillsLocked()
	require.False(t, ok)
}

// Pinned drafts belong to the attached session and go with it.
func TestPinnedDraftsClearedOnSessionSwitch(t *testing.T) {
	port := sessionmocks.NewMockPort(t)
	i := newQueuePortInteractive(t, port, session.Snapshot{Info: pinnedInfo(session.PinnedSkill{Name: "review"})}, InteractiveConfig{})
	i.mu.Lock()
	i.recordPinnedDraftLocked(session.Input{Text: "draft", Origin: session.InputOriginUser})
	require.Equal(t, []string{"draft"}, i.skillPins.drafts)
	i.mu.Unlock()
	next := sessionmocks.NewMockPort(t)
	i.applySessionResult(context.Background(), sessionResult{kind: sessionResultSwitch, gen: i.sessionGen, id: "next", port: next, events: make(chan session.Event), cancel: func() {},
		snap: session.Snapshot{Info: session.Info{ID: "next"}}})
	i.mu.Lock()
	defer i.mu.Unlock()
	require.Empty(t, i.skillPins.drafts)
}
