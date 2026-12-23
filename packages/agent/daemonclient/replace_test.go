package daemonclient

import (
	"context"
	"net"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bnema/zut/packages/agent/daemonproto"
	"github.com/bnema/zut/packages/agent/session"
	"github.com/stretchr/testify/require"
)

// pipeDaemon connects a client to a miniDaemon over net.Pipe, so that
// synctest.Wait can tell that a Subscribe is blocked.
func pipeDaemon(t *testing.T) (*miniDaemon, *Client) {
	t.Helper()
	d := &miniDaemon{attached: map[*daemonproto.Conn]bool{}, conns: map[*daemonproto.Conn]bool{}}
	c := &Client{subs: map[session.ID]*subscription{}, tails: map[session.ID]*subscription{}}
	c.ctx, c.cancel = context.WithCancel(context.Background())
	near, far := net.Pipe()
	d.serve(far)
	conn := daemonproto.NewConn(near, daemonproto.Options{OnNotification: c.onNotification})
	c.cur = conn
	c.routines.Add(1)
	go func() {
		defer c.routines.Done()
		_ = conn.Serve(c.ctx)
	}()
	t.Cleanup(func() {
		_ = c.Disconnect()
		d.dropConns()
		d.wg.Wait()
	})
	return d, c
}

// hold installs a channel in the daemon and returns its release.
func hold(t *testing.T, d *miniDaemon, field *chan struct{}) func() {
	ch := make(chan struct{})
	d.mu.Lock()
	*field = ch
	d.mu.Unlock()
	release := sync.OnceFunc(func() { close(ch) })
	t.Cleanup(release)
	return release
}

type subscribed struct {
	ch  <-chan session.Event
	err error
}

func subscribeAsync(ctx context.Context, p *RemotePort) <-chan subscribed {
	out := make(chan subscribed, 1)
	go func() {
		ch, err := p.Subscribe(ctx, 0)
		out <- subscribed{ch, err}
	}()
	return out
}

func requireWaiting(t *testing.T, res <-chan subscribed) {
	t.Helper()
	synctest.Wait()
	select {
	case <-res:
		t.Fatal("attached while the replaced stream's detach was pending")
	default:
	}
}

func endedContext() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

func requireNoTails(t *testing.T, c *Client) {
	t.Helper()
	synctest.Wait()
	c.mu.Lock()
	defer c.mu.Unlock()
	require.Empty(t, c.tails)
}

// The replaced stream may see its replacement and its ctx end at once; it must
// release control either way. Repeated because select picks at random.
func TestCanceledStreamReleasesControl(t *testing.T) {
	for _, name := range []string{"attach refused", "ctx ended", "observer"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				d, c := pipeDaemon(t)
				for i := range 100 {
					ctx, cancel := context.WithCancel(testCtx(t))
					_, err := c.Port("s1", true).Subscribe(ctx, 0)
					require.NoError(t, err)
					if name == "attach refused" {
						d.setAttachErr(session.ErrBusy)
					}
					cancel() // no Wait: the stream must see both events at once
					switch name {
					case "attach refused":
						_, err = c.Port("s1", true).Subscribe(testCtx(t), 0)
						require.ErrorIs(t, err, session.ErrBusy)
						d.setAttachErr(nil)
					case "ctx ended":
						_, err = c.Port("s1", true).Subscribe(endedContext(), 0)
						require.ErrorIs(t, err, context.Canceled)
					case "observer":
						next, stop := context.WithCancel(testCtx(t))
						_, err = c.Port("s1", false).Subscribe(next, 0)
						require.NoError(t, err)
						synctest.Wait()
						stop()
					}
					synctest.Wait()
					require.Equal(t, i+1, d.count("detach"))
					requireNoTails(t, c)
				}
			})
		})
	}
}

// Replacing a live stream is not a release: an observing replacement leaves
// this client in control.
func TestReplacingLiveStreamDoesNotDetach(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d, c := pipeDaemon(t)
		ctx, cancel := context.WithCancel(testCtx(t))
		defer cancel()
		_, err := c.Port("s1", true).Subscribe(ctx, 0)
		require.NoError(t, err)
		_, err = c.Port("s1", false).Subscribe(testCtx(t), 0)
		require.NoError(t, err)
		synctest.Wait()
		cancel()
		synctest.Wait()
		require.Zero(t, d.count("detach"))
	})
}

// A Subscribe that gives up waiting, and a stream the daemon has ended, must
// not let a later Subscribe overtake a pending detach.
func TestSubscribeWaitsForPendingDetach(t *testing.T) {
	for _, name := range []string{"earlier waiter gave up", "ended by daemon"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				d, c := pipeDaemon(t)
				port := c.Port("s1", true)
				ctx, cancel := context.WithCancel(testCtx(t))
				_, err := port.Subscribe(ctx, 0)
				require.NoError(t, err)
				release := hold(t, d, &d.holdDetach)
				if name == "ended by daemon" {
					// Keep the stream inside a re-attach, so that it sees the
					// daemon end it strictly before its ctx is canceled.
					releaseAttach := hold(t, d, &d.holdAttach)
					d.dropSlowConsumer("")
					time.Sleep(reconnectMin) // virtual: the recovery drain tick
					synctest.Wait()
					require.Equal(t, 2, d.count("attach"))
					c.onNotification(daemonproto.Notification{Type: "detached_by_other", Session: "s1"})
					cancel()
					synctest.Wait()
					releaseAttach()
				} else {
					cancel()
					synctest.Wait()
					_, err = port.Subscribe(endedContext(), 0)
					require.ErrorIs(t, err, context.Canceled)
				}
				synctest.Wait()
				require.Equal(t, 1, d.count("detach"))

				last, stop := context.WithCancel(testCtx(t))
				defer stop()
				res := subscribeAsync(last, port)
				requireWaiting(t, res)
				release()
				got := <-res
				require.NoError(t, got.err)
				synctest.Wait()
				d.publish("after")
				require.Equal(t, session.TitleEvent{Title: "after"}, recvSeqs(t, got.ch, 1)[0].Data)
				stop()
				requireNoTails(t, c)
			})
		})
	}
}

// A replaced stream stuck in a request delays its successor by detachTimeout.
func TestSubscribeAbandonsUnansweredReplacedAttach(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d, c := pipeDaemon(t)
		port := c.Port("s1", true)
		hold(t, d, &d.holdAttach)
		first := subscribeAsync(testCtx(t), port)
		synctest.Wait()
		start := time.Now()
		ctx, cancel := context.WithCancel(testCtx(t))
		_, err := port.Subscribe(ctx, 0)
		require.NoError(t, err)
		require.Equal(t, detachTimeout, time.Since(start))
		replaced := <-first
		require.NoError(t, replaced.err)
		_, open := <-replaced.ch
		require.False(t, open)
		cancel()
		requireNoTails(t, c)
	})
}

func TestDisconnectReleasesWaitingSubscribe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d, c := pipeDaemon(t)
		port := c.Port("s1", true)
		ctx, cancel := context.WithCancel(testCtx(t))
		_, err := port.Subscribe(ctx, 0)
		require.NoError(t, err)
		hold(t, d, &d.holdDetach)
		cancel()
		synctest.Wait()
		res := subscribeAsync(testCtx(t), port)
		requireWaiting(t, res)
		start := time.Now()
		require.NoError(t, c.Disconnect())
		<-res
		require.Zero(t, time.Since(start))
		requireNoTails(t, c)
	})
}
