package daemonproto_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/bnema/zut/packages/agent/daemonproto"
	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/provider"
	"net"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func servePair(t *testing.T, opts daemonproto.Options) (*daemonproto.Conn, *daemonproto.Conn) {
	t.Helper()
	a, b := net.Pipe()
	left := daemonproto.NewConn(a, daemonproto.Options{})
	right := daemonproto.NewConn(b, opts)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	done := make(chan struct{}, 2)
	go func() { _ = left.Serve(ctx); done <- struct{}{} }()
	go func() { _ = right.Serve(ctx); done <- struct{}{} }()
	t.Cleanup(func() { cancel(); left.Close(); right.Close(); <-done; <-done })
	return left, right
}

// A peer that does not accept parts gets an error, not unknown frames.
func TestConnOversizedReplyWithoutPartsKeepsConnectionUsable(t *testing.T) {
	a, b := net.Pipe()
	server := daemonproto.NewConn(b, daemonproto.Options{MaxFrame: 256, OnRequest: func(_ context.Context, r daemonproto.Request) (any, error) {
		if r.Type == "large" {
			return strings.Repeat("x", 256), nil
		}
		return "ok", nil
	}})
	done := make(chan struct{})
	go func() { defer close(done); _ = server.Serve(context.Background()) }()
	t.Cleanup(func() { a.Close(); server.Close(); <-done })
	if err := a.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	replies := bufio.NewReader(a)
	for _, tc := range []struct{ request, reply string }{
		{`{"id":"1","type":"large"}`, `{"error":"result too large","id":"1","ok":false,"type":"result"}`},
		{`{"id":"2","type":"small"}`, `{"data":"ok","id":"2","ok":true,"type":"result"}`},
	} {
		if _, err := fmt.Fprintln(a, tc.request); err != nil {
			t.Fatal(err)
		}
		line, err := replies.ReadBytes('\n')
		if err != nil {
			t.Fatal(err)
		}
		var got, want any
		if err := errors.Join(json.Unmarshal(line, &got), json.Unmarshal([]byte(tc.reply), &want)); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("reply = %s, want %s", line, tc.reply)
		}
	}
}

func TestConnLargeResultsArriveWhole(t *testing.T) {
	c, _ := servePair(t, daemonproto.Options{MaxFrame: 256, OnRequest: func(_ context.Context, r daemonproto.Request) (any, error) {
		var v struct {
			Size int `json:"size"`
		}
		if err := json.Unmarshal(r.Raw, &v); err != nil {
			return nil, err
		}
		return strings.Repeat("é", v.Size), nil
	}})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, size := range []int{0, 1, 62, 63, 64, 65, 1000, 5000} {
		var got string
		if err := c.Call(ctx, map[string]any{"type": "large", "size": size}, &got); err != nil || got != strings.Repeat("é", size) {
			t.Fatalf("size %d: got %d bytes, %v", size, len(got), err)
		}
	}
}

func TestConnConcurrentLargeResults(t *testing.T) {
	const size = 5 << 18 // two parts
	// The default MaxFrame also sizes the write queue that the calls share.
	c, _ := servePair(t, daemonproto.Options{OnRequest: func(_ context.Context, r daemonproto.Request) (any, error) {
		return strings.Repeat(r.Type, size), nil
	}})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	for _, kind := range []string{"a", "b", "c"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var got string
			if err := c.Call(ctx, map[string]any{"type": kind}, &got); err != nil || got != strings.Repeat(kind, size) {
				t.Errorf("%s: got %d bytes, %v", kind, len(got), err)
			}
		}()
	}
	wg.Wait()
}

// readFrame decodes the next frame a peer wrote.
func readFrame(t *testing.T, r *bufio.Reader) daemonproto.Envelope {
	t.Helper()
	line, err := r.ReadBytes('\n')
	if err != nil {
		t.Fatal(err)
	}
	var e daemonproto.Envelope
	if err := json.Unmarshal(line, &e); err != nil {
		t.Fatal(err)
	}
	return e
}

func TestConnNotificationPassesBetweenResultParts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		peer, b := net.Pipe()
		server := daemonproto.NewConn(b, daemonproto.Options{MaxFrame: 1024, OnRequest: func(context.Context, daemonproto.Request) (any, error) {
			return strings.Repeat("x", 4096), nil
		}})
		go func() { _ = server.Serve(t.Context()) }()
		defer func() { peer.Close(); server.Close(); synctest.Wait() }()
		if _, err := fmt.Fprintln(peer, `{"id":"1","type":"large","accept_parts":true}`); err != nil {
			t.Fatal(err)
		}
		frames := bufio.NewReader(peer)
		if e := readFrame(t, frames); e.Type != "result_part" {
			t.Fatalf("first frame = %+v", e)
		}
		notified := make(chan error, 1)
		go func() { notified <- server.Notify(map[string]any{"type": "event"}) }()
		synctest.Wait() // the notification is queued while a frame is mid-write
		var types []string
		for len(types) == 0 || types[len(types)-1] != "result" {
			types = append(types, readFrame(t, frames).Type)
		}
		if err := <-notified; err != nil {
			t.Fatal(err)
		}
		event := slices.Index(types, "event")
		if event < 0 || !slices.Contains(types[event:], "result_part") {
			t.Fatalf("frames after the first part = %v", types)
		}
	})
}

func TestConnAbandonedLargeResultKeepsConnectionUsable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, peer := net.Pipe()
		client := daemonproto.NewConn(a, daemonproto.Options{})
		go func() { _ = client.Serve(t.Context()) }()
		defer func() { peer.Close(); client.Close(); synctest.Wait() }()
		requests := bufio.NewReader(peer)
		send := func(frame any) {
			t.Helper()
			if err := json.NewEncoder(peer).Encode(frame); err != nil {
				t.Fatal(err)
			}
		}
		call := func(ctx context.Context, out any) (string, chan error) {
			done := make(chan error, 1)
			go func() { done <- client.Call(ctx, map[string]any{"type": "large"}, out) }()
			return readFrame(t, requests).ID, done
		}

		ctx, cancel := context.WithCancel(t.Context())
		id, abandoned := call(ctx, nil)
		send(daemonproto.ResultPart{ID: id, Type: "result_part", Data: []byte(`"lost`)})
		cancel()
		if err := <-abandoned; !errors.Is(err, context.Canceled) {
			t.Fatalf("abandoned call: %v", err)
		}
		send(daemonproto.ResultPart{ID: id, Type: "result_part", Data: []byte(`"`)})
		send(daemonproto.Result{ID: id, Type: "result", OK: true})

		var got string
		id, done := call(t.Context(), &got)
		send(daemonproto.ResultPart{ID: id, Type: "result_part", Data: []byte(`"o`)})
		send(daemonproto.ResultPart{ID: id, Type: "result_part", Data: []byte(`k"`)})
		send(daemonproto.Result{ID: id, Type: "result", OK: true})
		if err := <-done; err != nil || got != "ok" {
			t.Fatalf("follow-up reply: %q, %v", got, err)
		}
	})
}

func TestConnConcurrentCalls(t *testing.T) {
	c, _ := servePair(t, daemonproto.Options{OnRequest: func(ctx context.Context, r daemonproto.Request) (any, error) {
		var v struct {
			Value int `json:"value"`
		}
		if err := json.Unmarshal(r.Raw, &v); err != nil {
			return nil, err
		}
		return v.Value, nil
	}})
	var wg sync.WaitGroup
	for i := range 100 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			var got int
			if err := c.Call(ctx, map[string]any{"type": "echo", "value": i}, &got); err != nil || got != i {
				t.Errorf("call %d: %d %v", i, got, err)
			}
		}()
	}
	wg.Wait()
}
func TestConnErrorsNotificationsAndContent(t *testing.T) {
	notes := make(chan daemonproto.Notification, 1)
	c, s := servePair(t, daemonproto.Options{OnNotification: func(n daemonproto.Notification) { notes <- n }, OnRequest: func(ctx context.Context, r daemonproto.Request) (any, error) {
		if r.Type == "fail" {
			return nil, fmt.Errorf("synthetic")
		}
		return provider.Message{Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: "ok"}}}, nil
	}})
	var remote *daemonproto.RemoteError
	if err := c.Call(context.Background(), map[string]any{"type": "fail"}, nil); !errors.As(err, &remote) || remote.Msg != "synthetic" {
		t.Fatalf("remote error %v", err)
	}
	var msg provider.Message
	if err := c.Call(context.Background(), map[string]any{"type": "message"}, &msg); err != nil {
		t.Fatal(err)
	}
	if msg.Content[0].(provider.TextBlock).Text != "ok" {
		t.Fatal(msg)
	}
	if err := c.Notify(map[string]any{"type": "note"}); err != nil {
		t.Fatal(err)
	}
	select {
	case n := <-notes:
		if n.Type != "note" || n.ID != "" {
			t.Fatal(n)
		}
	case <-time.After(time.Second):
		t.Fatal("missing notification")
	}
	if err := s.Notify(map[string]any{"type": "note", "id": "bad"}); err == nil {
		t.Fatal("notification accepted id")
	}
}
func TestConnCancelAndPeerClose(t *testing.T) {
	started := make(chan struct{}, 2)
	c, s := servePair(t, daemonproto.Options{OnRequest: func(ctx context.Context, r daemonproto.Request) (any, error) {
		started <- struct{}{}
		<-ctx.Done()
		return nil, ctx.Err()
	}})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Call(ctx, map[string]any{"type": "wait"}, nil) }()
	<-started
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	go func() { done <- c.Call(context.Background(), map[string]any{"type": "wait"}, nil) }()
	<-started
	s.Close()
	select {
	case err := <-done:
		if !errors.Is(err, daemonproto.ErrClosed) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("pending call blocked")
	}
}
func TestConnFrameLimit(t *testing.T) {
	for _, wire := range []string{strings.Repeat("x", 65) + "\n", strings.Repeat("x", 65)} {
		t.Run(fmt.Sprint(len(wire)), func(t *testing.T) {
			a, b := net.Pipe()
			c := daemonproto.NewConn(a, daemonproto.Options{MaxFrame: 32})
			defer c.Close()
			defer b.Close()
			done := make(chan error, 1)
			go func() { done <- c.Serve(context.Background()) }()
			go func() { _, _ = b.Write([]byte(wire)); b.Close() }()
			if err := <-done; !errors.Is(err, daemonproto.ErrFrameTooLarge) {
				t.Fatalf("oversize = %v", err)
			}
		})
	}
	c, _ := servePair(t, daemonproto.Options{})
	if err := c.Notify(map[string]any{"type": "large", "data": strings.Repeat("x", 32<<20)}); !errors.Is(err, daemonproto.ErrFrameTooLarge) {
		t.Fatalf("outbound oversize = %v", err)
	}
}

func TestConnServeCancellationAndMalformedFrames(t *testing.T) {
	for _, frame := range []string{"{}\n", "null\n", "[]\n", "{bad}\n", "{\"type\":\"result\"}\n"} {
		a, b := net.Pipe()
		c := daemonproto.NewConn(a, daemonproto.Options{})
		done := make(chan error, 1)
		go func() { done <- c.Serve(context.Background()) }()
		go func() { _, _ = b.Write([]byte(frame)); b.Close() }()
		select {
		case err := <-done:
			if err == nil {
				t.Errorf("accepted %q", frame)
			}
		case <-time.After(time.Second):
			t.Fatal("malformed frame blocked")
		}
		c.Close()
		b.Close()
	}
	a, b := net.Pipe()
	defer b.Close()
	c := daemonproto.NewConn(a, daemonproto.Options{})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Serve(ctx) }()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("Serve did not cancel")
	}
	if err := c.Call(context.Background(), map[string]any{"type": "closed"}, nil); !errors.Is(err, daemonproto.ErrClosed) {
		t.Fatal(err)
	}
}

// Reading a prefix synchronizes with an active write, without a test transport.
func TestConnPeerCloseDuringCallWrite(t *testing.T) {
	for i := 0; i < 250; i++ {
		a, b := net.Pipe()
		c := daemonproto.NewConn(a, daemonproto.Options{})
		result := make(chan error, 1)
		go func() {
			result <- c.Call(context.Background(), map[string]any{"type": "write", "payload": strings.Repeat("x", 4096)}, nil)
		}()
		var prefix [1]byte
		if _, err := b.Read(prefix[:]); err != nil {
			t.Fatal(err)
		}
		b.Close()
		select {
		case err := <-result:
			if !errors.Is(err, daemonproto.ErrClosed) {
				t.Fatalf("iteration %d: %v", i, err)
			}
		case <-time.After(time.Second):
			t.Fatalf("iteration %d: Call blocked", i)
		}
		select {
		case <-c.Done():
		default:
			t.Fatalf("iteration %d: connection not synchronously closed", i)
		}
		c.Close()
	}
}

func TestConnExactFrameBoundary(t *testing.T) {
	const limit = 128
	for _, size := range []int{limit, limit + 1} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			frame := `{"type":"note","padding":"` + strings.Repeat("x", size-len(`{"type":"note","padding":""}`)) + `"}`
			if len(frame) != size {
				t.Fatalf("fixture size %d", len(frame))
			}
			a, b := net.Pipe()
			received := make(chan struct{}, 1)
			c := daemonproto.NewConn(a, daemonproto.Options{MaxFrame: limit, OnNotification: func(daemonproto.Notification) { received <- struct{}{} }})
			done := make(chan error, 1)
			go func() { done <- c.Serve(context.Background()) }()
			go func(w net.Conn) { _, _ = w.Write([]byte(frame + "\n")); w.Close() }(b)
			select {
			case err := <-done:
				if size == limit {
					if !errors.Is(err, daemonproto.ErrClosed) {
						t.Fatal(err)
					}
					select {
					case <-received:
					default:
						t.Fatal("exact limit frame not dispatched")
					}
				} else if !errors.Is(err, daemonproto.ErrFrameTooLarge) {
					t.Fatal(err)
				}
			case <-time.After(time.Second):
				t.Fatal("read blocked")
			}
			c.Close()
			b.Close()
			// Verify the same boundary on the outbound path.
			oa, ob := net.Pipe()
			oc := daemonproto.NewConn(oa, daemonproto.Options{MaxFrame: limit})
			read := make(chan string, 1)
			go func(r net.Conn) { line, _ := bufio.NewReader(r).ReadString('\n'); read <- line }(ob)
			err := oc.Notify(json.RawMessage(frame))
			if size == limit {
				if err != nil {
					t.Fatal(err)
				}
				select {
				case line := <-read:
					if len(line) != limit+1 {
						t.Fatalf("wire length %d", len(line))
					}
				case <-time.After(time.Second):
					t.Fatal("write blocked")
				}
			} else if !errors.Is(err, daemonproto.ErrFrameTooLarge) {
				t.Fatal(err)
			}
			oc.Close()
			ob.Close()
			if size > limit {
				select {
				case <-read:
				case <-time.After(time.Second):
					t.Fatal("reader did not exit")
				}
			}
		})
	}
}

func orderedWriterGoroutines() int {
	buf := make([]byte, 1<<20)
	n := runtime.Stack(buf, true)
	return strings.Count(string(buf[:n]), "/internal/ndjson.(*OrderedPipe).run(")
}

func TestConnCloseCompletesWriterAndHandler(t *testing.T) {
	synctest.Test(t, testConnCloseCompletesWriterAndHandler)
}

func testConnCloseCompletesWriterAndHandler(t *testing.T) {
	baseline := orderedWriterGoroutines()
	entered := make(chan struct{})
	handlerDone := make(chan struct{})
	c, s := servePair(t, daemonproto.Options{OnRequest: func(ctx context.Context, _ daemonproto.Request) (any, error) {
		close(entered)
		defer close(handlerDone)
		<-ctx.Done()
		return nil, ctx.Err()
	}})
	callDone := make(chan error, 1)
	go func() { callDone <- c.Call(context.Background(), map[string]any{"type": "wait"}, nil) }()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("handler did not start")
	}
	s.Close()
	c.Close()
	// Let the connection's goroutines finish without wall-clock polling.
	// Wait returns once all goroutines in this bubble have exited or blocked.
	synctest.Wait()
	select {
	case <-handlerDone:
	default:
		t.Fatal("handler did not exit")
	}
	if writers := orderedWriterGoroutines(); writers > baseline {
		t.Fatalf("writers did not exit: writers=%d baseline=%d", writers, baseline)
	}
	select {
	case err := <-callDone:
		if !errors.Is(err, daemonproto.ErrClosed) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("Call did not exit")
	}
}

func TestNotifyDoesNotMutateSharedEventBytes(t *testing.T) {
	notes := make(chan daemonproto.Notification, 7)
	c, _ := servePair(t, daemonproto.Options{OnNotification: func(n daemonproto.Notification) { notes <- n }})
	raw, err := (daemonproto.EventEncoder{}).EncodeNotification(session.Event{Session: "s", Seq: 1, Kind: session.EvInfo, Data: session.InfoEvent{}})
	if err != nil {
		t.Fatal(err)
	}
	// Expose spare capacity: an append(raw, '\n') would overwrite the sentinel.
	backing := make([]byte, len(raw)+32)
	copy(backing, raw)
	for i := len(raw); i < len(backing); i++ {
		backing[i] = 0xa5
	}
	shared := json.RawMessage(backing[:len(raw)])
	before := append([]byte(nil), backing...)
	var wg sync.WaitGroup
	for range 7 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := c.Notify(shared); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	for range 7 {
		<-notes
	}
	if !bytes.Equal(before, backing) {
		t.Fatal("Notify mutated shared notification backing memory")
	}
}

func TestConnCancelsOnlyRequestedCall(t *testing.T) {
	started, stopped := make(chan struct{}), make(chan struct{})
	c, _ := servePair(t, daemonproto.Options{OnRequest: func(ctx context.Context, r daemonproto.Request) (any, error) {
		if r.Type == "wait" {
			close(started)
			<-ctx.Done()
			close(stopped)
			return nil, ctx.Err()
		}
		return "alive", nil
	}})
	deadline, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	ctx, cancel := context.WithCancel(deadline)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- c.CallCancellable(ctx, map[string]string{"type": "wait"}, nil) }()
	select {
	case <-started:
	case <-deadline.Done():
		t.Fatal(deadline.Err())
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-deadline.Done():
		t.Fatal(deadline.Err())
	}
	select {
	case <-stopped:
	case <-deadline.Done():
		t.Fatal(deadline.Err())
	}
	var got string
	if err := c.Call(deadline, map[string]string{"type": "ping"}, &got); err != nil || got != "alive" {
		t.Fatalf("connection after cancellation: %q, %v", got, err)
	}
}
