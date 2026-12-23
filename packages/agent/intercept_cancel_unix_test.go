//go:build !windows

package agent

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/bnema/zut/packages/agent/extensions"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/stretchr/testify/require"
)

// silentGuard loads an extension that intercepts tool calls and never answers.
// Opening the returned pipe returns once it has received one.
func silentGuard(t *testing.T, options ...extensions.Option) (*extensions.Manager, string) {
	t.Helper()
	dir := t.TempDir()
	asked := filepath.Join(dir, "asked")
	require.NoError(t, syscall.Mkfifo(asked, 0o600))
	script := `#!/bin/sh
echo '{"type":"hello","protocol_version":2,"name":"silent","version":"0.1.0","capabilities":["events"]}'
echo '{"type":"subscribe","events":[],"intercept":["tool_call"]}'
echo '{"type":"ready"}'
while IFS= read -r line; do
  case "$line" in
    *'"event_intercept"'*) echo x > '` + asked + `' ;;
    *'"shutdown"'*) echo '{"type":"shutdown_ack"}'; exit 0 ;;
  esac
done
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "ext.sh"), []byte(script), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "extension.json"), []byte(`{"name":"silent","version":"0.1.0","exec":"./ext.sh","enabled":true}`), 0o644))
	manager := extensions.New(t.TempDir(), dir, "0.0.0-test", "test", "test", nil, options...)
	t.Cleanup(func() { manager.Stop(2 * time.Second) })
	require.Empty(t, manager.LoadExplicit(context.Background(), []string{dir}))
	manager.WaitForReady(10 * time.Second)
	return manager, asked
}

// Confirmations are off: only the interception can refuse.
func TestInterceptionWithoutConfirmations(t *testing.T) {
	call := provider.ToolCallBlock{ID: "c", Name: "write"}
	guarded := func(manager *extensions.Manager, ctx context.Context) <-chan bool {
		assembly := &sessionAssembly{extMgr: manager, gate: core.NewConfirmGate(nil)}
		ag := assembly.wireAgentExt(context.Background(), core.NewAgent(nil, "test", "", core.NewRegistry()))
		allowed := make(chan bool, 1)
		go func() {
			ok, _, _ := ag.BeforeToolExecuteContext(ctx, call)
			allowed <- ok
		}()
		return allowed
	}
	t.Run("cancelled call is refused", func(t *testing.T) {
		manager, asked := silentGuard(t, extensions.WithInterceptTimeout(time.Minute))
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		allowed := guarded(manager, ctx)
		_, err := os.ReadFile(asked)
		require.NoError(t, err)
		cancel()
		require.False(t, <-allowed)
	})
	t.Run("silent extension allows", func(t *testing.T) {
		manager, asked := silentGuard(t, extensions.WithInterceptTimeout(100*time.Millisecond))
		allowed := guarded(manager, context.Background())
		_, err := os.ReadFile(asked)
		require.NoError(t, err)
		select {
		case ok := <-allowed:
			require.True(t, ok)
		case <-time.After(3 * time.Second):
			t.Fatal("the intercept timeout was not applied")
		}
	})
}
