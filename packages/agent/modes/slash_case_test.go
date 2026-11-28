package modes

import (
	"context"
	"testing"

	"github.com/bnema/zut/packages/agent/session/sessionmocks"
	"github.com/stretchr/testify/mock"
)

func TestRunSlashCommandNameCaseInsensitive(t *testing.T) {
	i := &Interactive{}
	if !i.runSlash(context.Background(), "/Exit") {
		t.Fatal("/Exit did not dispatch to /exit")
	}
}

func TestRunSlashPreservesArgumentCase(t *testing.T) {
	port := sessionmocks.NewMockPort(t)
	called := make(chan struct{})
	port.EXPECT().ChangeCWD(mock.Anything, "/Users/Example/Mixed Case").RunAndReturn(func(context.Context, string) error {
		close(called)
		return nil
	}).Once()
	i := NewInteractive(InteractiveConfig{Terminal: &alertTestTerminal{}, Port: port})
	i.runSlash(context.Background(), "/CD /Users/Example/Mixed Case")
	waitSignal(t, called, "ChangeCWD with the original argument case")
}
