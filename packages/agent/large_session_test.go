package agent

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"

	"github.com/bnema/zut/packages/agent/config"
	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/stretchr/testify/require"
)

// A session with a message sent in several parts can be resumed from disk,
// attached to, and reconnected to while it publishes. The message stays below
// the 32 MiB frame limit because the race detector scans JSON very slowly;
// daemonproto tests results above the limit.
func TestDaemonLargeSession(t *testing.T) {
	image := bytes.Repeat([]byte{0xa5}, 1<<20)
	messages := []provider.Message{
		{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "saved"}}},
		{Role: provider.RoleUser, Content: []provider.Content{provider.ImageBlock{MimeType: "image/png", Data: image}}},
	}
	home := sessionAssemblyEnv(t)
	t.Setenv("OPENAI_API_KEY", "test-large-key")
	require.NoError(t, config.Save(config.Config{Provider: "openai", Model: "gpt-5"}))
	cwd := t.TempDir()
	stored, err := core.NewSession(home, cwd, "openai", "gpt-5", "test")
	require.NoError(t, err)
	for _, message := range messages {
		require.NoError(t, stored.AppendMessage(message))
	}
	require.NoError(t, stored.Close())
	td := startFactoryDaemon(t, home, daemonTestSocket(t))
	ctx := factoryTestCtx(t)
	f := resumeFixture{ctx: ctx, cwd: cwd, path: stored.Path, socket: td.socket}

	link := newDaemonLink(t, f.socket)
	c := dialTestDaemon(t, link.socket)
	live, err := c.Create(ctx, f.spec(t, "--session", f.path))
	require.NoError(t, err)
	// Not controlling, so that another client may set a title below.
	port := c.Port(session.ID(live.ID), false)
	events, err := port.Subscribe(ctx, 0)
	require.NoError(t, err)
	requireSnapshot := func() {
		t.Helper()
		snap, err := port.Snapshot(ctx)
		require.NoError(t, err)
		require.Len(t, snap.Messages, len(messages))
		require.True(t, bytes.Equal(image, snap.Messages[1].Content[0].(provider.ImageBlock).Data))
	}

	// Events published while the snapshot is sent arrive once, in order.
	titled := make(chan error, 1)
	go func() {
		var err error
		for _, title := range []string{"one", "two", "three"} {
			err = errors.Join(err, port.SetTitle(ctx, title))
		}
		titled <- err
	}()
	requireSnapshot()
	require.NoError(t, <-titled)
	require.Equal(t, []string{"one", "two", "three"}, nextTitles(t, ctx, events, 3))

	// The stream survives a lost connection, without a repeated event.
	link.cut()
	require.NoError(t, dialTestDaemon(t, f.socket).Port(session.ID(live.ID), false).SetTitle(ctx, "four"))
	require.Equal(t, []string{"four"}, nextTitles(t, ctx, events, 1))
	requireSnapshot()
}

// daemonLink relays connections to a daemon socket so that a test can cut them.
type daemonLink struct {
	socket string
	mu     sync.Mutex
	conns  []net.Conn
}

func newDaemonLink(t *testing.T, target string) *daemonLink {
	t.Helper()
	l := &daemonLink{socket: daemonTestSocket(t)}
	ln, err := net.Listen("unix", l.socket)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close(); l.cut() })
	go func() {
		for {
			near, err := ln.Accept()
			if err != nil {
				return
			}
			far, err := net.Dial("unix", target)
			if err != nil {
				_ = near.Close()
				return
			}
			l.mu.Lock()
			l.conns = append(l.conns, near, far)
			l.mu.Unlock()
			for _, pair := range [][2]net.Conn{{near, far}, {far, near}} {
				go func() {
					_, _ = io.Copy(pair[0], pair[1])
					_ = pair[0].Close()
				}()
			}
		}
	}()
	return l
}

// cut drops every relayed connection.
func (l *daemonLink) cut() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, conn := range l.conns {
		_ = conn.Close()
	}
	l.conns = nil
}

func nextTitles(t *testing.T, ctx context.Context, events <-chan session.Event, n int) []string {
	t.Helper()
	var titles []string
	var last uint64
	for len(titles) < n {
		select {
		case ev, ok := <-events:
			require.True(t, ok, "stream ended after %s", strings.Join(titles, ", "))
			require.Greater(t, ev.Seq, last)
			last = ev.Seq
			if title, ok := ev.Data.(session.TitleEvent); ok {
				titles = append(titles, title.Title)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	return titles
}
