package agent

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/bnema/zut/packages/agent/extensions"
	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/agent/tools"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/provider/providermocks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// hangGuard only bounds a broken run; nothing synchronizes on it.
const hangGuard = 20 * time.Second

func nextPendingEvent(t *testing.T, events <-chan session.Event, kind session.EventKind) session.Event {
	t.Helper()
	deadline := time.After(hangGuard)
	for {
		select {
		case ev := <-events:
			if ev.Kind == kind {
				return ev
			}
		case <-deadline:
			t.Fatalf("no %s event", kind)
		}
	}
}

// scriptedToolClient asks for one tool call, then ends the turn.
func scriptedToolClient(t *testing.T, call provider.ToolCallBlock) provider.Client {
	client := providermocks.NewMockClient(t)
	client.EXPECT().Name().Return("test").Maybe()
	sent := false
	client.EXPECT().Stream(mock.Anything, mock.Anything).RunAndReturn(func(context.Context, provider.Request) (<-chan provider.Event, error) {
		msg := provider.Message{Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: "done"}}}
		stop := provider.StopEnd
		if !sent {
			sent, stop = true, provider.StopToolUse
			msg.Content = []provider.Content{call}
		}
		events := make(chan provider.Event, 1)
		events <- provider.EventDone{Stop: stop, Message: msg}
		close(events)
		return events, nil
	}).Maybe()
	return client
}

func TestPendingConfirmationFollowsCallContext(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 absent")
	}
	for _, mode := range []string{"codemode timeout", "codemode abort", "top level waits"} {
		t.Run(mode, func(t *testing.T) {
			// A loaded machine can spend the whole timeout starting Python.
			// Such a run proves nothing, so it is repeated with more time.
			for _, seconds := range []int{3, 15, 60} {
				if pendingConfirmationRun(t, python, mode, seconds) {
					return
				}
			}
			t.Fatal("codemode never reached its nested confirmation")
		})
	}
}

// pendingConfirmationRun reports false when the codemode timeout ended before
// the nested confirmation was requested.
func pendingConfirmationRun(t *testing.T, python, mode string, timeout int) bool {
	t.Helper()
	dir := t.TempDir()
	target := filepath.Join(dir, "written")
	writeArgs, err := json.Marshal(map[string]string{"path": target, "content": "x"})
	require.NoError(t, err)
	call := provider.ToolCallBlock{ID: "w", Name: "write", Arguments: writeArgs}
	if mode != "top level waits" {
		if mode == "codemode abort" {
			timeout = 600
		}
		args, err := json.Marshal(map[string]any{"code": "import zut\nzut.tools.write(path='written', content='x')", "timeout": timeout})
		require.NoError(t, err)
		call = provider.ToolCallBlock{ID: "cm", Name: "codemode", Arguments: args}
	}

	life, stop := context.WithCancel(context.Background())
	defer stop()
	ctrl := session.NewController(life, session.Deps{})
	ctrl.SetAttach(life, session.AttachStateAttached, "test")
	events, err := ctrl.Subscribe(life, 0)
	require.NoError(t, err)
	gate := core.NewConfirmGate(nil)
	confirmer, _ := ctrl.HookBindings()
	gate.SetConfirmer(confirmer)

	assembly := &sessionAssembly{extMgr: extensions.New(t.TempDir(), dir, "test", "test", "test", nil), gate: gate, args: Args{NoYolo: true}}
	registry := core.NewRegistry(
		&tools.CodemodeTool{CWD: dir, Env: os.Environ(), Interpreter: python},
		&tools.WriteTool{CWD: dir},
	)
	ag := assembly.wireAgentExt(life, core.NewAgent(scriptedToolClient(t, call), "test", "", registry))

	turn, cancelTurn := context.WithCancel(life)
	defer cancelTurn()
	var result core.ToolResult
	done := make(chan error, 1)
	go func() {
		done <- ag.Prompt(turn, "run", nil, func(ev core.AgentEvent) {
			if e, ok := ev.(core.EvToolResult); ok && e.ID == call.ID {
				result = e.Result
			}
		})
	}()

	// The codemode confirmation itself is approved without a grant.
	pending := nextPendingEvent(t, events, session.EvPending).Data.(session.PendingEvent).Pending
	if pending.Confirm.Name == "codemode" {
		require.NoError(t, ctrl.AnswerConfirmation(life, pending.ID, core.ConfirmDecision{Allow: true}))
		nextPendingEvent(t, events, session.EvPendingResolved)
		var ok bool
		if pending, ok = nestedPrompt(t, events, done); !ok {
			return false
		}
	}
	require.Equal(t, "write", pending.Confirm.Name)

	switch mode {
	case "codemode abort":
		cancelTurn()
	case "top level waits":
		select {
		case err := <-done:
			t.Fatalf("turn ended with its confirmation pending: %v", err)
		default:
		}
		require.NoError(t, ctrl.AnswerConfirmation(life, pending.ID, core.ConfirmDecision{Allow: true}))
	}

	resolved := nextPendingEvent(t, events, session.EvPendingResolved).Data.(session.PendingResolvedEvent)
	assert.Equal(t, pending.ID, resolved.ID)
	select {
	case err := <-done:
		if mode != "codemode abort" {
			require.NoError(t, err)
		}
	case <-time.After(hangGuard + time.Duration(timeout)*time.Second):
		t.Fatal("turn still running")
	}

	if mode == "top level waits" {
		require.FileExists(t, target)
		return true
	}
	late := ctrl.AnswerConfirmation(life, pending.ID, core.ConfirmDecision{Allow: true, RememberAll: true, RememberTool: true})
	require.ErrorIs(t, late, session.ErrUnknownRequest)
	require.NoFileExists(t, target)
	snapshot, err := ctrl.Snapshot(life)
	require.NoError(t, err)
	require.Empty(t, snapshot.Pending)
	if mode == "codemode timeout" {
		require.True(t, result.IsError)
		require.Contains(t, result.Content[0].(provider.TextBlock).Text, "timed out")
	}
	return true
}

// nestedPrompt waits for the next confirmation, unless the turn ends first.
func nestedPrompt(t *testing.T, events <-chan session.Event, done chan error) (session.PendingRequest, bool) {
	t.Helper()
	deadline := time.After(hangGuard + time.Minute)
	for {
		select {
		case ev := <-events:
			if ev.Kind == session.EvPending {
				return ev.Data.(session.PendingEvent).Pending, true
			}
		case err := <-done:
			done <- err // the caller still waits for the turn
			// A prompt published before the turn ended is already queued.
			for {
				select {
				case ev := <-events:
					if ev.Kind == session.EvPending {
						return ev.Data.(session.PendingEvent).Pending, true
					}
				default:
					return session.PendingRequest{}, false
				}
			}
		case <-deadline:
			t.Fatal("no nested confirmation")
		}
	}
}
