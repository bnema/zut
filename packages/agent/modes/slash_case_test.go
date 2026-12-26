package modes

import (
	"context"
	"github.com/bnema/zut/packages/agent/session/sessiontest"
	"testing"

	"github.com/stretchr/testify/mock"
)

func TestRunSlashCommandNameCaseInsensitive(t *testing.T) {
	i := &Interactive{}
	if !i.runSlash(context.Background(), "/Exit") {
		t.Fatal("/Exit did not dispatch to /exit")
	}
}

func TestRunSlashPreservesArgumentCase(t *testing.T) {
	port := sessiontest.NewPort(t)
	called := make(chan struct{})
	port.MockWorkspacePort.EXPECT().ChangeCWD(mock.Anything, "/Users/Example/Mixed Case").RunAndReturn(func(context.Context, string) error {
		close(called)
		return nil
	}).Once()
	i := NewInteractive(InteractiveConfig{Terminal: &alertTestTerminal{}, Port: port})
	i.runSlash(context.Background(), "/CD /Users/Example/Mixed Case")
	waitSignal(t, called, "ChangeCWD with the original argument case")
}
