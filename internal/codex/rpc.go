package codex

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"sync"
)

// rpcConn is the client side of the app-server's JSON-RPC 2.0 over stdio (docs/protocols/codex.md
// §7.1): one JSON object per line, without the "jsonrpc" field. Both sides send requests: agentd's
// get responses here; the server's (approvals, questions) go to onRequest with their raw id, and are
// told apart from responses by their method.
type rpcConn struct {
	w   io.Writer
	wmu sync.Mutex

	mu     sync.Mutex
	next   int64
	calls  map[int64]chan rpcReply
	closed error

	onNotify  func(method string, params json.RawMessage)
	onRequest func(id json.RawMessage, method string, params json.RawMessage)
}

type rpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *rpcError) Error() string { return fmt.Sprintf("%s (code %d)", e.Message, e.Code) }

type rpcReply struct {
	result json.RawMessage
	err    error
}

type rpcMessage struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *rpcError       `json:"error,omitempty"`
}

func newRPC(w io.Writer) *rpcConn { return &rpcConn{w: w, calls: map[int64]chan rpcReply{}} }

func (c *rpcConn) write(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	_, err = c.w.Write(append(b, '\n'))
	return err
}

// call sends a request and waits for its response.
func (c *rpcConn) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	c.mu.Lock()
	if c.closed != nil {
		c.mu.Unlock()
		return nil, c.closed
	}
	id := c.next
	c.next++
	ch := make(chan rpcReply, 1)
	c.calls[id] = ch
	c.mu.Unlock()
	if err := c.write(map[string]any{"id": id, "method": method, "params": params}); err != nil {
		c.drop(id)
		return nil, err
	}
	select {
	case r := <-ch:
		return r.result, r.err
	case <-ctx.Done():
		c.drop(id)
		return nil, fmt.Errorf("%s: %w", method, ctx.Err())
	}
}

func (c *rpcConn) drop(id int64) {
	c.mu.Lock()
	delete(c.calls, id)
	c.mu.Unlock()
}

func (c *rpcConn) notify(method string, params any) error {
	m := map[string]any{"method": method}
	if params != nil {
		m["params"] = params
	}
	return c.write(m)
}

// reply answers a server request.
func (c *rpcConn) reply(id json.RawMessage, result any) error {
	return c.write(map[string]any{"id": id, "result": result})
}

// replyError refuses a server request.
func (c *rpcConn) replyError(id json.RawMessage, code int, msg string) error {
	return c.write(map[string]any{"id": id, "error": map[string]any{"code": code, "message": msg}})
}

// read dispatches lines until r ends, then fails every call still waiting.
func (c *rpcConn) read(r io.Reader) {
	br := bufio.NewReaderSize(r, 64<<10)
	for {
		line, err := br.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			c.dispatch(line)
		}
		if err != nil {
			break
		}
	}
	c.mu.Lock()
	c.closed = errors.New("the codex app-server has exited")
	calls := c.calls
	c.calls = map[int64]chan rpcReply{}
	c.mu.Unlock()
	for _, ch := range calls {
		ch <- rpcReply{err: errors.New("the codex app-server has exited")}
	}
}

func (c *rpcConn) dispatch(line []byte) {
	var m rpcMessage
	if json.Unmarshal(line, &m) != nil {
		return
	}
	hasID := len(m.ID) > 0 && string(m.ID) != "null"
	switch {
	case m.Method != "" && hasID:
		if c.onRequest != nil {
			c.onRequest(m.ID, m.Method, m.Params)
		} else {
			_ = c.replyError(m.ID, -32601, "agentd does not handle "+m.Method)
		}
	case m.Method != "":
		if c.onNotify != nil {
			c.onNotify(m.Method, m.Params)
		}
	case hasID:
		id, err := strconv.ParseInt(string(m.ID), 10, 64)
		if err != nil {
			return
		}
		c.mu.Lock()
		ch := c.calls[id]
		delete(c.calls, id)
		c.mu.Unlock()
		if ch == nil {
			return
		}
		if m.Error != nil {
			ch <- rpcReply{err: m.Error}
		} else {
			ch <- rpcReply{result: m.Result}
		}
	}
}
