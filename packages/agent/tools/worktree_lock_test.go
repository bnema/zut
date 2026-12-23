package tools

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestCreateWorktreeLockHonorsContext(t *testing.T) {
	createWorktreeOperation <- struct{}{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan error, 1)
	go func() {
		_, err := (&CreateWorktreeTool{CWD: t.TempDir(), Env: os.Environ()}).Execute(ctx, json.RawMessage(`{"branch":"b"}`), nil)
		done <- err
	}()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
		<-createWorktreeOperation
	case <-time.After(5 * time.Second):
		<-createWorktreeOperation
		<-done
		t.Fatal("call is still blocked")
	}
}
