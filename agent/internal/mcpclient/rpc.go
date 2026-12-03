package mcpclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// transport moves JSON-RPC messages. Incoming messages are handed to the client by the transport
// itself (stdout lines, HTTP response bodies).
type transport interface {
	send(ctx context.Context, msg []byte) error
	// inlineResponse reports whether a request's response has arrived by the time send returns
	// (HTTP); otherwise it comes later on the transport's own stream (stdio).
	inlineResponse() bool
	close()
}

type rpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *rpcError) Error() string { return fmt.Sprintf("mcp error %d: %s", e.Code, e.Message) }

type message struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

var errClosed = errors.New("mcp connection closed")

// client is a JSON-RPC 2.0 peer over a transport.
type client struct {
	tr       transport
	onNotify func(method string, params json.RawMessage)

	nextID atomic.Int64
	mu     sync.Mutex
	// pending holds the channel of each request in flight.
	pending map[int64]chan *message
	closed  bool

	done     chan struct{} // closed when the connection is gone
	doneOnce sync.Once
	doneErr  error
}

func newClient() *client {
	return &client{pending: map[int64]chan *message{}, done: make(chan struct{})}
}

// fail marks the connection dead; calls in flight return err.
func (c *client) fail(err error) {
	c.doneOnce.Do(func() {
		c.mu.Lock()
		c.closed = true
		c.mu.Unlock()
		if err == nil {
			err = errClosed
		}
		c.doneErr = err
		close(c.done)
	})
}

func (c *client) close() {
	if c.tr != nil {
		c.tr.close()
	}
	c.fail(errClosed)
}

// deliver parses what the transport received and dispatches it.
func (c *client) deliver(data []byte) {
	data = bytes.TrimSpace(data)
	if len(data) == 0 {
		return
	}
	if data[0] == '[' {
		var batch []json.RawMessage
		if json.Unmarshal(data, &batch) == nil {
			for _, m := range batch {
				c.deliver(m)
			}
		}
		return
	}
	var m message
	if err := json.Unmarshal(data, &m); err != nil {
		return
	}
	switch {
	case m.Method != "" && len(m.ID) > 0:
		go c.handleRequest(&m)
	case m.Method != "":
		if c.onNotify != nil {
			c.onNotify(m.Method, m.Params)
		}
	default:
		id, err := strconv.ParseInt(string(bytes.TrimSpace(m.ID)), 10, 64)
		if err != nil {
			return
		}
		c.mu.Lock()
		ch := c.pending[id]
		c.mu.Unlock()
		if ch != nil {
			select {
			case ch <- &m:
			default:
			}
		}
	}
}

// handleRequest answers a request the server sent us. Sampling, elicitation and anything else that
// would let a server act through the model are refused.
func (c *client) handleRequest(m *message) {
	resp := message{JSONRPC: "2.0", ID: m.ID}
	switch m.Method {
	case "ping":
		resp.Result = json.RawMessage(`{}`)
	case "roots/list":
		resp.Result = json.RawMessage(`{"roots":[]}`)
	default:
		resp.Error = &rpcError{Code: -32601, Message: "method not supported: " + m.Method}
	}
	b, _ := json.Marshal(resp)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = c.tr.send(ctx, b)
}

// call sends a request and waits for its response.
func (c *client) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := c.nextID.Add(1)
	ch := make(chan *message, 1)
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, c.deadErr()
	}
	c.pending[id] = ch
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
	}()

	req := map[string]any{"jsonrpc": "2.0", "id": id, "method": method}
	if params != nil {
		req["params"] = params
	}
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	if err := c.tr.send(ctx, body); err != nil {
		if ctx.Err() != nil {
			c.cancelled(id, ctx.Err())
			return nil, fmt.Errorf("%s: %w", method, ctx.Err())
		}
		return nil, fmt.Errorf("%s: %w", method, err)
	}
	if c.tr.inlineResponse() {
		select {
		case m := <-ch:
			return m.result(method)
		default:
			return nil, fmt.Errorf("%s: the server sent no response", method)
		}
	}
	select {
	case m := <-ch:
		return m.result(method)
	case <-ctx.Done():
		c.cancelled(id, ctx.Err())
		return nil, fmt.Errorf("%s: %w", method, ctx.Err())
	case <-c.done:
		return nil, fmt.Errorf("%s: %w", method, c.doneErr)
	}
}

func (c *client) deadErr() error {
	if c.doneErr != nil {
		return c.doneErr
	}
	return errClosed
}

func (m *message) result(method string) (json.RawMessage, error) {
	if m.Error != nil {
		return nil, fmt.Errorf("%s: %w", method, m.Error)
	}
	return m.Result, nil
}

// notify sends a notification (no response expected).
func (c *client) notify(ctx context.Context, method string, params any) error {
	req := map[string]any{"jsonrpc": "2.0", "method": method}
	if params != nil {
		req["params"] = params
	}
	body, err := json.Marshal(req)
	if err != nil {
		return err
	}
	return c.tr.send(ctx, body)
}

// cancelled tells the server we stopped waiting for request id.
func (c *client) cancelled(id int64, cause error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = c.notify(ctx, "notifications/cancelled", map[string]any{"requestId": id, "reason": cause.Error()})
}
