package agent

import (
	"os"
	"testing"
	"time"

	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/core"
	"github.com/stretchr/testify/require"
)

// This adapter-edge test uses real Unix-socket/daemon I/O, not drivable by
// synctest's virtual clock. Timeouts only bound failures.
func TestDaemonKeepsOpenEmptySession(t *testing.T) {
	home := sessionAssemblyEnv(t)
	server := sessionAssemblyProvider(t)
	td := startFactoryDaemon(t, home, daemonTestSocket(t))
	c := dialTestDaemon(t, td.socket)
	ctx := factoryTestCtx(t)
	cwd := t.TempDir()
	create := func(dir string) session.ID {
		info, err := c.Create(ctx, session.CreateSpec{CWD: dir, Env: []string{}, Args: sessionAssemblyArgs(server)})
		require.NoError(t, err)
		return session.ID(info.ID)
	}
	first := create(cwd)
	path := td.server.factory.lookup(first).Info().SessionPath
	old := time.Now().Add(-time.Hour)
	require.NoError(t, os.Chtimes(path, old, old))

	second := create(cwd) // a second start in the same project
	require.FileExists(t, path)

	mover := create(t.TempDir())
	port := c.Port(mover, true)
	_, err := port.Subscribe(ctx, 0)
	require.NoError(t, err)
	require.NoError(t, port.ChangeCWD(ctx, cwd))
	require.FileExists(t, path)

	require.Equal(t, "done", submitAndWait(t, ctx, c, first))
	require.NoError(t, c.Close(ctx, first, "user_exit"))
	snapshot, err := core.ReadSessionSnapshot(path)
	require.NoError(t, err)
	require.NotEmpty(t, snapshot.Messages)

	// What the daemon itself writes to an idle session does not keep it.
	idle := td.server.factory.lookup(second).Info().SessionPath
	require.NoError(t, c.Close(ctx, second, "user_exit"))
	require.NoFileExists(t, idle)
}
