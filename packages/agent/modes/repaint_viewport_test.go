package modes

import (
	"context"
	"image"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/agent/session/sessiontest"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/tui"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// These tests cover repaints nobody asked for, with the whole Run loop in a
// synctest bubble on the default 80×24 terminal.

const runRows = 24

type imageRun struct {
	port   *sessiontest.Port
	term   *keyTerminal
	events chan session.Event
	seq    uint64
	mark   int
}

func startImageRun(t *testing.T, messages []provider.Message) *imageRun {
	t.Helper()
	r := &imageRun{events: make(chan session.Event), seq: 1}
	r.port = sessiontest.NewPort(t)
	r.port.MockStatePort.EXPECT().Snapshot(mock.Anything).Return(session.Snapshot{Info: session.Info{ID: "run", Run: session.RunStateIdle}, Messages: messages, Seq: r.seq}, nil).Once()
	expectPortSubscribe(r.port, r.events, nil)
	_, r.term = startPortKeys(t, r.port)
	synctest.Wait()
	require.Contains(t, r.term.String(), "early answer 5", "the first paint fills scrollback")
	r.mark = len(r.term.String())
	return r
}

// written returns the bytes written since the last call, once d has passed.
func (r *imageRun) written(d time.Duration) string {
	time.Sleep(d)
	synctest.Wait()
	out := r.term.String()[r.mark:]
	r.mark += len(out)
	return out
}

func (r *imageRun) send(ev session.Event) string {
	r.post(ev)
	return r.written(300 * time.Millisecond)
}

// requireScreenRepaintOnly checks every frame in out.
func requireScreenRepaintOnly(t *testing.T, out string) {
	t.Helper()
	require.NotContains(t, out, tui.SeqClearScrollback, "cleared scrollback")
	require.NotContains(t, out, "early answer 5", "replayed rows above the viewport")
	for _, frame := range strings.Split(out, tui.SeqSynchronizedOn) {
		require.Less(t, strings.Count(frame, "\r\n"), runRows, "one frame wrote more than the screen")
	}
}

// startAnswer runs a turn up to a reply that is being typed out.
func (r *imageRun) startAnswer(t *testing.T) {
	t.Helper()
	r.info(session.RunStateRunning)
	r.agent(core.EvUserMessage{Message: portUserMessage("go on")})
	r.agent(core.EvTurnStart{})
	r.agent(core.EvAssistantStart{})
	require.Contains(t, r.agent(core.EvTextDelta{Delta: "answering wombat\n"}), "wombat")
}

func (r *imageRun) info(run session.RunState) string {
	return r.send(session.Event{Kind: session.EvInfo, Data: session.InfoEvent{Info: session.Info{ID: "run", Run: run}}})
}

func (r *imageRun) agent(ev core.AgentEvent) string {
	return r.send(session.Event{Kind: session.EvAgent, Agent: ev})
}

// post delivers an event without letting time pass, so the stream pacer has no
// chance to catch up with it.
func (r *imageRun) post(ev session.Event) {
	r.seq++
	ev.Seq = r.seq
	r.events <- ev
}

// TestTurnEndKeepsViewport covers the activity row leaving the band when the
// daemon reports the turn over while its reply is still being typed.
func TestTurnEndKeepsViewport(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startImageRun(t, imageTranscript(t, 20, 20, tallImage))
		r.startAnswer(t)

		reply := "answering wombat\n" + strings.Repeat("more of the reply ", 40) + "closing pelican"
		r.post(session.Event{Kind: session.EvAgent, Agent: core.EvTextDelta{Delta: strings.TrimPrefix(reply, "answering wombat\n")}})
		r.post(session.Event{Kind: session.EvAgent, Agent: core.EvAssistantMessage{Message: provider.Message{Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: reply}}}}})
		r.post(session.Event{Kind: session.EvAgent, Agent: core.EvTurnEnd{Stop: provider.StopEnd}})
		r.post(session.Event{Kind: session.EvAgent, Agent: core.EvDone{}})
		ended := r.info(session.RunStateIdle) + r.written(2*time.Second)

		require.Contains(t, ended, "pelican")
		requireScreenRepaintOnly(t, ended)
	})
}

// TestQueueDrainKeepsViewport covers a queued message leaving its chip while
// the reply is being written.
func TestQueueDrainKeepsViewport(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startImageRun(t, imageTranscript(t, 20, 20, tallImage))
		r.startAnswer(t)
		queue := func(items ...session.QueuedInput) string {
			return r.send(session.Event{Kind: session.EvQueue, Data: session.QueueEvent{Queue: items}})
		}
		require.Contains(t, queue(session.QueuedInput{Input: session.Input{Text: "also this", Origin: session.InputOriginUser}}), "sliding in")

		drained := queue()

		screen, _, _ := portScreenCursor(r.term.String(), runRows, 80)
		require.NotContains(t, screen, "sliding in")
		requireScreenRepaintOnly(t, drained)
	})
}

// TestReplacedMessagesKeepViewport covers the daemon replacing the transcript,
// as after a compaction, which invalidates the renderer.
func TestReplacedMessagesKeepViewport(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		messages := imageTranscript(t, 20, 20, tallImage)
		r := startImageRun(t, messages)
		r.port.MockStatePort.EXPECT().Snapshot(mock.Anything).Return(session.Snapshot{Info: session.Info{ID: "run", Run: session.RunStateIdle}, Messages: messages, Seq: 2}, nil).Once()

		out := r.send(session.Event{Kind: session.EvMessagesReplaced, Data: session.MessagesReplacedEvent{}})

		require.NotEmpty(t, out)
		requireScreenRepaintOnly(t, out)
	})
}

// TestReasoningCycleKeepsViewport covers Ctrl+R: the level is shown in the band
// only, so the transcript stays as it is.
func TestReasoningCycleKeepsViewport(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startImageRun(t, imageTranscript(t, 20, 20, tallImage))
		model := session.Info{ID: "run", Run: session.RunStateIdle, Provider: "anthropic", Model: "claude-opus-5-6", Reasoning: "medium"}
		r.send(session.Event{Kind: session.EvInfo, Data: session.InfoEvent{Info: model}})
		var level string
		r.port.MockModelPort.EXPECT().SetReasoning(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, next string) error {
			level = next
			return nil
		}).Once()

		r.term.send("\x12")
		out := r.written(300 * time.Millisecond)
		require.NotEmpty(t, level)
		require.NotEqual(t, "medium", level)
		model.Reasoning = level
		out += r.send(session.Event{Kind: session.EvInfo, Data: session.InfoEvent{Info: model}})

		require.Contains(t, out, level, "the band shows the new level")
		requireScreenRepaintOnly(t, out)
	})
}

// TestAppearancePollRepaintsOnlyWhenColorsChange covers a terminal that reports
// its colors but not mode 2031, so zut asks for them again every two seconds.
func TestAppearancePollRepaintsOnlyWhenColorsChange(t *testing.T) {
	const (
		query = "\x1b]11;?\a" + tui.SeqQueryColorScheme
		dark  = "\x1b]11;rgb:0000/0000/0000\a\x1b[?997;1n"
		light = "\x1b]11;rgb:ffff/ffff/ffff\a\x1b[?997;2n"
		// The poll runs on the first 120ms tick two seconds after the last.
		period = 17 * 120 * time.Millisecond
	)
	for _, tc := range []struct {
		name    string
		after   int
		size    image.Point
		keys    string // typed before the first poll
		visible bool
	}{
		{name: "image above the screen", after: 20, size: tallImage},
		{name: "image on screen", size: wideImage, visible: true},
		// A dialog repaints the whole frame on every redraw.
		{name: "image behind a dialog", size: wideImage, keys: "/settings\r"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := startImageRun(t, imageTranscript(t, 20, tc.after, tc.size))
				r.term.send(tc.keys)
				require.Contains(t, r.written(period+60*time.Millisecond), query)
				// answer replies to the pending poll and returns everything
				// written until the next one has been sent.
				answer := func(reply string) string {
					r.term.send(reply)
					return r.written(period)
				}
				answer(dark) // the first report may differ from the startup guess

				for range 3 {
					polled := answer(dark)
					require.Contains(t, polled, query, "the poll goes on")
					require.NotContains(t, polled, tui.SeqSynchronizedOn, "unchanged colors painted a frame")
				}

				changed := answer(light)
				require.Contains(t, changed, tui.SeqClearLine, "new colors repaint the screen")
				if tc.keys != "" {
					return
				}
				requireScreenRepaintOnly(t, changed)
				images := 0
				if tc.visible {
					images = 1
				}
				require.Equal(t, images, strings.Count(changed, kittyImage))
				require.NotContains(t, answer(light), tui.SeqSynchronizedOn, "applied colors painted a frame")
			})
		})
	}
}

// TestDialogCloseKeepsViewport covers closing a dialog with an image that only
// scrollback shows, also when the reply went on behind it.
func TestDialogCloseKeepsViewport(t *testing.T) {
	const settle = 300 * time.Millisecond
	synctest.Test(t, func(t *testing.T) {
		r := startImageRun(t, imageTranscript(t, 20, 20, tallImage))
		for _, reply := range []string{"", "answered behind the dialog"} {
			r.term.send("/settings\r")
			require.Contains(t, stripANSIBytes(r.written(settle)), "settings")
			if reply != "" {
				r.agent(core.EvUserMessage{Message: portUserMessage("go on")})
				r.agent(core.EvAssistantMessage{Message: provider.Message{Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: reply}}}})
			}

			r.term.send("\x1b")
			closed := r.written(settle)

			require.NotContains(t, closed, kittyImage)
			require.NotContains(t, closed, tui.SeqClearScrollback)
			require.NotContains(t, closed, "early answer 5")
			screen, _, _ := portScreenCursor(r.term.String(), runRows, 80)
			require.Contains(t, screen, "late answer 19")
			require.Contains(t, screen, reply)
			require.NotContains(t, screen, "settings", "the dialog is gone:\n%s", screen)
		}
	})
}

// TestSessionSwitchClearsScrollback covers scrollback that shows a session
// which is no longer attached.
func TestSessionSwitchClearsScrollback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newTypingSession(t, 20, 20, tallImage)
		mark := len(s.term.String())

		s.i.applySessionResult(s.ctx, sessionResult{kind: sessionResultSwitch, gen: s.i.sessionGen, port: s.i.port, id: "other", snap: session.Snapshot{
			Info:     session.Info{ID: "other", Run: session.RunStateIdle},
			Messages: []provider.Message{portUserMessage("other question")},
		}})
		s.redraw()

		switched := s.term.String()[mark:]
		require.Contains(t, switched, tui.SeqClearScrollback)
		require.Contains(t, switched, "other question")
	})
}

// TestChangesBehindDialogRepaintTranscript covers changes that make the rows in
// scrollback out of date while a dialog hides them.
func TestChangesBehindDialogRepaintTranscript(t *testing.T) {
	for name, change := range map[string]func(*typingSession){
		"theme": func(s *typingSession) { s.i.applyThemeSetting("light") },
		"replaced messages": func(s *typingSession) {
			s.i.applySessionResult(s.ctx, sessionResult{kind: sessionResultResnapshot, gen: s.i.sessionGen, snap: session.Snapshot{
				Info: session.Info{ID: "typing", Run: session.RunStateIdle}, Messages: s.i.portMsgs, Seq: s.seq,
			}})
		},
	} {
		// The dialog may also open before the change is painted.
		for _, opened := range []string{"before", "after"} {
			t.Run(name+", opened "+opened, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					s := newTypingSession(t, 20, 20, tallImage)
					mark := len(s.term.String())
					if opened == "before" {
						s.i.openSettingsDialog()
						s.redraw()
						change(s)
					} else {
						change(s)
						s.i.openSettingsDialog()
					}
					s.redraw()
					s.i.settingsDialog.Close()
					s.redraw()

					out := s.term.String()[mark:]
					require.Contains(t, out, tui.SeqClearScrollback)
					require.Contains(t, out, "early question 5")
					require.Contains(t, s.screen(), "late answer 19")
				})
			})
		}
	}
}

// TestResizeBackBehindDialogRepaintsTranscript covers a terminal that is back to
// its size before the next frame, having moved rows of the dialog.
func TestResizeBackBehindDialogRepaintsTranscript(t *testing.T) {
	const settle = 300 * time.Millisecond
	synctest.Test(t, func(t *testing.T) {
		r := startImageRun(t, imageTranscript(t, 20, 20, tallImage))
		r.term.send("/settings\r")
		r.written(settle)

		r.term.mu.Lock()
		resized := r.term.onResize
		r.term.mu.Unlock()
		resized()
		out := r.written(settle)
		r.term.send("\x1b")
		out += r.written(settle)

		require.Contains(t, out, tui.SeqClearScrollback)
		require.Contains(t, out, "early answer 5")
	})
}
