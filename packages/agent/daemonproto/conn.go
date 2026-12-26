package daemonproto

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/bnema/zut/packages/agent/internal/ndjson"
)

// ErrClosed is returned to calls when the transport disconnects.
var ErrClosed = errors.New("daemon connection closed")

// ErrFrameTooLarge indicates a frame exceeding the configured byte limit.
var ErrFrameTooLarge = errors.New("daemon frame too large")

// Request contains the dispatch envelope and the complete original JSON frame.
// Raw includes params and request-specific fields from the P0 frame structs.
type Request struct {
	Envelope
	Raw json.RawMessage
}

// Notification is an inbound frame without a request ID.
type Notification = Request

// RequestHandler handles inbound requests concurrently. Its context ends when
// Serve returns; handlers must honor cancellation. The result is encoded losslessly.
type RequestHandler func(context.Context, Request) (any, error)

// NotificationHandler receives notifications in wire order on the read loop.
// It must not block or synchronously Call on this connection.
type NotificationHandler func(Notification)

// Options configures dispatch and the maximum JSON frame size, excluding LF.
// MaxFrame defaults to 32 MiB; larger values are capped at the protocol limit.
type Options struct {
	OnRequest      RequestHandler
	OnNotification NotificationHandler
	MaxFrame       int
}

// RemoteError is the diagnostic returned by an unsuccessful peer result.
type RemoteError struct{ Msg string }

func (e *RemoteError) Error() string { return e.Msg }

// Conn multiplexes calls and notifications over one NDJSON connection. Exactly
// one goroutine must run Serve; Call and Notify may run concurrently with it.
type Conn struct {
	conn    net.Conn
	writer  *ndjson.OrderedPipe
	opts    Options
	mu      sync.Mutex
	pending map[string]*pendingCall
	done    chan struct{}
	once    sync.Once
	serving atomic.Bool
	next    atomic.Uint64
}

// resultPartSize bounds the raw data carried by one result_part frame. Small
// parts let events and other replies pass between them, and each gets its own
// write timeout.
const resultPartSize = 1 << 20

// pendingCall is a call awaiting its result. Only the read loop touches parts.
type pendingCall struct {
	result chan Result
	parts  []byte
}

// NewConn creates a connection. It does not start the read loop.
func NewConn(c net.Conn, opts Options) *Conn {
	if opts.MaxFrame <= 0 || opts.MaxFrame > 32<<20 {
		opts.MaxFrame = 32 << 20
	}
	p := &Conn{conn: c, opts: opts, pending: make(map[string]*pendingCall), done: make(chan struct{})}
	p.writer = ndjson.NewOrderedPipeLimit(c, opts.MaxFrame+1)
	go func() {
		select {
		case <-p.writer.Done():
			p.Close()
		case <-p.done:
		}
	}()
	return p
}

// Done closes when the transport disconnects.
func (c *Conn) Done() <-chan struct{} { return c.done }

// Close disconnects and unblocks all pending calls. It is idempotent.
func (c *Conn) Close() error { c.once.Do(func() { close(c.done); c.writer.Close() }); return nil }

func (c *Conn) write(ctx context.Context, frame any) error {
	b, err := marshalPayload(frame)
	if err != nil {
		return err
	}
	return c.writeBytes(ctx, b)
}

// writeBytes never appends into caller-owned memory: event bytes are shared
// across subscriber goroutines and retained for replay.
func (c *Conn) writeBytes(ctx context.Context, b []byte) error {
	if len(b) > c.opts.MaxFrame {
		return ErrFrameTooLarge
	}
	select {
	case <-c.done:
		return ErrClosed
	default:
	}
	framed := make([]byte, len(b)+1)
	copy(framed, b)
	framed[len(b)] = '\n'
	_, err := c.writer.WriteContext(ctx, framed, ndjson.WriteTimeout)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		c.Close()
		return ErrClosed
	}
	return nil
}

// Notify writes a frame without an id. Frames containing an id are rejected.
func (c *Conn) Notify(frame any) error {
	b, ok := frame.(json.RawMessage)
	var err error
	if !ok {
		b, err = marshalPayload(frame)
	}
	if err != nil {
		return err
	}
	var e Envelope
	if err = json.Unmarshal(b, &e); err != nil {
		return err
	}
	if e.ID != "" || e.Type == "" {
		return fmt.Errorf("notification requires type and no id")
	}
	return c.writeBytes(context.Background(), b)
}

// Call assigns a fresh opaque id, sends frame and waits for its result. out may
// be nil; otherwise typed content in result data is restored by the codec.
func (c *Conn) Call(ctx context.Context, frame any, out any) error {
	return c.call(ctx, frame, out, false)
}

// CallCancellable asks the peer to cancel this specific request if ctx ends.
func (c *Conn) CallCancellable(ctx context.Context, frame any, out any) error {
	return c.call(ctx, frame, out, true)
}

func (c *Conn) call(ctx context.Context, frame any, out any, cancellable bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b, err := marshalPayload(frame)
	if err != nil {
		return err
	}
	var m map[string]json.RawMessage
	if err = json.Unmarshal(b, &m); err != nil {
		return err
	}
	if m == nil || len(m["type"]) == 0 {
		return fmt.Errorf("request must be an object with type")
	}
	id := strconv.FormatUint(c.next.Add(1), 10)
	m["id"], _ = json.Marshal(id)
	m["accept_parts"] = json.RawMessage(`true`)
	if cancellable {
		m["cancellable"] = json.RawMessage(`true`)
	}
	ch := make(chan Result, 1)
	c.mu.Lock()
	c.pending[id] = &pendingCall{result: ch}
	c.mu.Unlock()
	defer func() { c.mu.Lock(); delete(c.pending, id); c.mu.Unlock() }()
	if err = c.write(ctx, m); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		if cancellable {
			_ = c.Notify(struct {
				Type      string `json:"type"`
				RequestID string `json:"request_id"`
			}{"cancel_request", id})
		}
		return ctx.Err()
	case <-c.done:
		return ErrClosed
	case r := <-ch:
		if !r.OK {
			return &RemoteError{Msg: r.Error}
		}
		if out != nil && len(r.Data) > 0 {
			return unmarshalPayload(r.Data, out)
		}
		return nil
	}
}

// Serve reads and dispatches frames until cancellation, peer close, or a protocol
// error. Returning always closes the connection and cancels request handlers.
func (c *Conn) Serve(ctx context.Context) error {
	if !c.serving.CompareAndSwap(false, true) {
		return fmt.Errorf("connection already serving")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer c.Close()
	go func() {
		select {
		case <-ctx.Done():
			c.Close()
		case <-c.done:
		}
	}()
	var active sync.Map // request ID -> context.CancelFunc
	r := bufio.NewReader(c.conn)
	for {
		var frame []byte
		for {
			part, err := r.ReadSlice('\n')
			if len(frame)+len(part) > c.opts.MaxFrame+1 {
				return ErrFrameTooLarge
			}
			frame = append(frame, part...)
			if err == bufio.ErrBufferFull {
				continue
			}
			if err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if len(frame) > 0 && errors.Is(err, io.EOF) {
					return io.ErrUnexpectedEOF
				}
				return ErrClosed
			}
			break
		}
		frame = frame[:len(frame)-1]
		if len(frame) > c.opts.MaxFrame {
			return ErrFrameTooLarge
		}
		var e struct {
			Envelope
			Cancellable bool   `json:"cancellable"`
			AcceptParts bool   `json:"accept_parts"`
			RequestID   string `json:"request_id"`
		}
		if err := json.Unmarshal(frame, &e); err != nil {
			return fmt.Errorf("decode daemon frame: %w", err)
		}
		if e.Type == "" {
			return fmt.Errorf("daemon frame has no type")
		}
		if e.Type == "result_part" {
			var part ResultPart
			if err := json.Unmarshal(frame, &part); err != nil {
				return err
			}
			// Parts of a call that is no longer awaited are dropped.
			if call := c.pendingCall(e.ID); call != nil {
				call.parts = append(call.parts, part.Data...)
			}
			continue
		}
		if e.Type == "result" {
			if e.ID == "" {
				return fmt.Errorf("result has no id")
			}
			var res Result
			if err := json.Unmarshal(frame, &res); err != nil {
				return err
			}
			if call := c.pendingCall(e.ID); call != nil {
				if len(call.parts) > 0 {
					res.Data, call.parts = call.parts, nil
				}
				select {
				case call.result <- res:
				default:
				}
			}
			continue
		}
		req := Request{Envelope: e.Envelope, Raw: append(json.RawMessage(nil), frame...)}
		if e.ID == "" {
			if e.Type == "cancel_request" {
				if cancel, ok := active.Load(e.RequestID); ok {
					cancel.(context.CancelFunc)()
				}
				continue
			}
			if c.opts.OnNotification != nil {
				c.opts.OnNotification(req)
			}
			continue
		}
		if !e.Cancellable {
			go c.handle(ctx, ctx, req, e.AcceptParts)
			continue
		}
		requestCtx, stop := context.WithCancel(ctx)
		if _, duplicate := active.LoadOrStore(e.ID, stop); duplicate {
			stop()
			return fmt.Errorf("duplicate cancellable request id")
		}
		go func() {
			defer active.Delete(req.ID)
			defer stop()
			c.handle(requestCtx, ctx, req, e.AcceptParts)
		}()
	}
}

func (c *Conn) pendingCall(id string) *pendingCall {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.pending[id]
}

func (c *Conn) handle(ctx, replyCtx context.Context, r Request, acceptParts bool) {
	var data any
	var err error
	if c.opts.OnRequest == nil {
		err = fmt.Errorf("unsupported request type %q", r.Type)
	} else {
		data, err = c.opts.OnRequest(ctx, r)
	}
	res := Result{ID: r.ID, Type: "result", OK: err == nil}
	if err != nil {
		res.Error = err.Error()
	} else if data != nil {
		res.Data, err = marshalPayload(data)
		if err != nil {
			res.OK = false
			res.Error = "encode result data: " + err.Error()
		}
	}
	if acceptParts {
		if res.Data, err = c.writeParts(replyCtx, r.ID, res.Data); err != nil {
			c.Close()
			return
		}
	}
	err = c.write(replyCtx, res)
	if errors.Is(err, ErrFrameTooLarge) {
		// writeBytes checks the limit before writing any bytes.
		err = c.write(replyCtx, Result{ID: r.ID, Type: "result", Error: "result too large"})
	}
	if err != nil {
		c.Close()
	}
}

// writeParts sends data that does not fit in one part ahead of its result
// frame, and returns the data left for that frame.
func (c *Conn) writeParts(ctx context.Context, id string, data json.RawMessage) (json.RawMessage, error) {
	size := min(resultPartSize, c.opts.MaxFrame/2) // leaves room for base64
	if len(data) <= size {
		return data, nil
	}
	for len(data) > 0 {
		n := min(size, len(data))
		if err := c.write(ctx, ResultPart{ID: id, Type: "result_part", Data: data[:n]}); err != nil {
			return nil, err
		}
		data = data[n:]
	}
	return nil, nil
}
