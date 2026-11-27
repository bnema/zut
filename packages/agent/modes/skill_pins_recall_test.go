package modes

import (
	"context"
	"sync"
	"testing"

	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/agent/session/sessionmocks"
	"github.com/bnema/zut/packages/agent/skills"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/tui"
	"github.com/stretchr/testify/mock"
)

func TestQueuedDraftRecallWithPinsConfigured(t *testing.T) {
	for name, key := range map[string]tui.Key{"alt-up": {Kind: tui.KeyUp, Alt: true}, "escape": {Kind: tui.KeyEsc}} {
		t.Run(name, func(t *testing.T) {
			const draft = "user draft"
			port := sessionmocks.NewMockPort(t)
			port.EXPECT().SlideBackQueued(mock.Anything).Return(session.Input{Text: draft}, nil).Once()
			aborted := make(chan struct{})
			if key.Kind == tui.KeyEsc {
				port.EXPECT().Abort(mock.Anything).RunAndReturn(func(context.Context) error { close(aborted); return nil }).Once()
			}
			i := newQueuePortInteractive(t, port, session.Snapshot{
				Info:  session.Info{Run: session.RunStateRunning},
				Queue: []session.QueuedInput{{Input: session.Input{Text: draft}}},
			}, InteractiveConfig{
				CWD:           t.TempDir(),
				LoadSkillPins: func(string) (skills.Pins, error) { return skills.Pins{Global: []string{"review"}}, nil },
				SkillSnapshot: reviewSnapshot, PreloadPinnedSkills: true,
			})
			i.handleKey(context.Background(), key)
			runLoopCall(t, i)
			if key.Kind == tui.KeyEsc {
				waitSignal(t, aborted, "Abort")
			}
			if text := i.ed.Value(); text != "user draft" {
				t.Fatalf("recalled editor text=%q, want raw draft", text)
			}
		})
	}
}

func TestPinnedRecallAndHistorySynchronizeWithHostArming(t *testing.T) {
	i := newPinnedHistoryInteractive(t, "user draft")
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 100 {
			i.SetPinnedSkillsPending(true)
		}
	}()
	for range 100 {
		i.restoreQueuedMessageToEditor(core.QueuedMessage{Text: "user draft"})
		i.inputHistory()
	}
	wg.Wait()
}

func TestPinnedInputHistoryPreservesUserText(t *testing.T) {
	const draft = "Pinned skills for this conversation.\nuser-written text"
	i := newPinnedHistoryInteractive(t, draft)
	if history := i.inputHistory(); len(history) != 1 || history[0] != draft {
		t.Fatalf("input history changed user text: %#v", history)
	}
}

func newPinnedHistoryInteractive(t *testing.T, draft string) *Interactive {
	t.Helper()
	return newHistoryPortInteractive(t, []provider.Message{{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: draft}}}}, InteractiveConfig{
		CWD:           t.TempDir(),
		LoadSkillPins: func(string) (skills.Pins, error) { return skills.Pins{Global: []string{"review"}}, nil },
		SkillSnapshot: reviewSnapshot, PreloadPinnedSkills: true,
	})
}
