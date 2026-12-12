package native

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"sync"
)

// acpFrame is the union of the request, response and notification fields.
type acpFrame struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *acpError       `json:"error,omitempty"`
}

// acpConn is one ACP client connection. Responses go to the call that sent
// the request; notifications and agent requests go to handle, in stream
// order, on the reader goroutine.
type acpConn struct {
	frameLimit int
	strict     bool
	writer     io.Writer
	handle     func(acpFrame)

	writeMu sync.Mutex
	mu      sync.Mutex
	nextID  int64
	pending map[string]func(acpFrame)
	closed  chan struct{}
	readErr error
}

func newACPConn(writer io.Writer, handle func(acpFrame)) *acpConn {
	return &acpConn{writer: writer, handle: handle, pending: map[string]func(acpFrame){}, closed: make(chan struct{})}
}

// serve reads frames until the stream ends. It returns after closed is
// closed, so a pending call never waits on a dead stream.
func (c *acpConn) serve(reader io.Reader) {
	defer close(c.closed)
	scanner := newFrameScanner(reader)
	if c.frameLimit > 0 {
		scanner.limit = c.frameLimit
	}
	for scanner.Scan() {
		var frame acpFrame
		if json.Unmarshal(scanner.Bytes(), &frame) != nil {
			if c.strict {
				c.readErr = errors.New("malformed ACP frame")
				return
			}
			continue
		}
		if frame.Method == "" && len(frame.ID) > 0 {
			c.mu.Lock()
			deliver := c.pending[string(frame.ID)]
			delete(c.pending, string(frame.ID))
			c.mu.Unlock()
			if deliver != nil {
				deliver(frame)
			}
			continue
		}
		if frame.Method != "" && c.handle != nil {
			c.handle(frame)
		}
	}
	c.readErr = scanner.Err()
}

func (c *acpConn) write(value any) error {
	var encoded bytes.Buffer
	encoder := json.NewEncoder(&encoded)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return err
	}
	if c.frameLimit > 0 && encoded.Len() > c.frameLimit {
		return errors.New("ACP request exceeds frame limit")
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_, err := c.writer.Write(encoded.Bytes())
	return err
}

// call sends one request and waits for its response. A JSON-RPC error is
// returned as *acpError.
func (c *acpConn) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	reply, release, err := c.sendRequest(method, params)
	if err != nil {
		return nil, err
	}
	return c.awaitReply(ctx, reply, release)
}

// sendRequestCallback writes one request synchronously and invokes deliver on
// the reader goroutine in strict wire order before c.closed closes. deliver
// must never block.
func (c *acpConn) sendRequestCallback(method string, params any, deliver func(acpFrame)) (func(), error) {
	c.mu.Lock()
	c.nextID++
	id := strconv.FormatInt(c.nextID, 10)
	c.pending[id] = deliver
	c.mu.Unlock()
	release := func() {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
	}
	if err := c.write(map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(id), "method": method, "params": params}); err != nil {
		release()
		return func() {}, err
	}
	return release, nil
}

// sendRequest writes one request synchronously and returns its single-reply
// channel plus a cleanup callback to unregister it.
func (c *acpConn) sendRequest(method string, params any) (<-chan acpFrame, func(), error) {
	reply := make(chan acpFrame, 1)
	release, err := c.sendRequestCallback(method, params, func(frame acpFrame) {
		reply <- frame
	})
	if err != nil {
		return nil, func() {}, err
	}
	return reply, release, nil
}

func (c *acpConn) awaitReply(ctx context.Context, reply <-chan acpFrame, release func()) (json.RawMessage, error) {
	defer release()
	select {
	case frame := <-reply:
		if frame.Error != nil {
			return nil, frame.Error
		}
		return frame.Result, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.closed:
		select {
		case frame := <-reply:
			if frame.Error != nil {
				return nil, frame.Error
			}
			return frame.Result, nil
		default:
		}
		return nil, errACPClosed
	}
}

func (c *acpConn) notify(method string, params any) error {
	return c.write(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
}

// respond answers an agent request.
func (c *acpConn) respond(id json.RawMessage, result any) error {
	return c.write(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

func (c *acpConn) respondError(id json.RawMessage, code int, message string) error {
	return c.write(map[string]any{"jsonrpc": "2.0", "id": id, "error": acpError{Code: code, Message: message}})
}
