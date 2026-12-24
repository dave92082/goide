// Package lsp is a small Language Server Protocol client over stdio.
package lsp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/textproto"
	"strconv"
	"sync"
)

// Error is a JSON-RPC error answered by the server.
type Error struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *Error) Error() string { return e.Message }

// ErrClosed is returned when the server closes the connection.
var ErrClosed = errors.New("language server closed the connection")

type message struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *Error          `json:"error,omitempty"`
}

// Handler answers server requests and receives notifications. Its result is
// ignored for notifications. It runs on the read loop, so it must not call the
// server.
type Handler func(method string, params json.RawMessage) any

// Client is safe for concurrent calls.
type Client struct {
	w       io.Writer
	handler Handler

	writeMu sync.Mutex
	mu      sync.Mutex
	nextID  int
	pending map[string]chan message
	done    chan struct{}
}

// NewClient starts reading messages from r.
func NewClient(r io.Reader, w io.Writer, h Handler) *Client {
	c := &Client{w: w, handler: h, pending: map[string]chan message{}, done: make(chan struct{})}
	go c.readLoop(bufio.NewReader(r))
	return c
}

// Done is closed when the connection ends.
func (c *Client) Done() <-chan struct{} { return c.done }

func (c *Client) readLoop(r *bufio.Reader) {
	defer close(c.done)
	headers := textproto.NewReader(r)
	for {
		header, err := headers.ReadMIMEHeader()
		if err != nil {
			return
		}
		n, err := strconv.Atoi(header.Get("Content-Length"))
		if err != nil || n < 0 {
			return
		}
		body := make([]byte, n)
		if _, err := io.ReadFull(r, body); err != nil {
			return
		}
		var m message
		if json.Unmarshal(body, &m) != nil {
			continue
		}
		if m.Method == "" {
			c.mu.Lock()
			ch := c.pending[string(m.ID)]
			delete(c.pending, string(m.ID))
			c.mu.Unlock()
			if ch != nil {
				ch <- m
			}
			continue
		}
		result := c.handler(m.Method, m.Params)
		if len(m.ID) > 0 {
			raw, err := json.Marshal(result)
			if err != nil {
				raw = json.RawMessage("null")
			}
			_ = c.write(message{ID: m.ID, Result: raw})
		}
	}
}

func (c *Client) write(m message) error {
	m.JSONRPC = "2.0"
	body, err := json.Marshal(m)
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_, err = fmt.Fprintf(c.w, "Content-Length: %d\r\n\r\n%s", len(body), body)
	return err
}

// Notify sends a notification.
func (c *Client) Notify(method string, params any) error {
	raw, err := json.Marshal(params)
	if err != nil {
		return err
	}
	return c.write(message{Method: method, Params: raw})
}

// Call sends a request and decodes its result into out, which may be nil.
func (c *Client) Call(ctx context.Context, method string, params, out any) error {
	raw, err := json.Marshal(params)
	if err != nil {
		return err
	}
	ch := make(chan message, 1)
	c.mu.Lock()
	c.nextID++
	id := strconv.Itoa(c.nextID)
	c.pending[id] = ch
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
	}()

	if err := c.write(message{ID: json.RawMessage(id), Method: method, Params: raw}); err != nil {
		return fmt.Errorf("%w: %v", ErrClosed, err)
	}
	select {
	case m := <-ch:
		if m.Error != nil {
			return m.Error
		}
		if out == nil || len(m.Result) == 0 || string(m.Result) == "null" {
			return nil
		}
		return json.Unmarshal(m.Result, out)
	case <-c.done:
		return ErrClosed
	case <-ctx.Done():
		_ = c.Notify("$/cancelRequest", map[string]any{"id": json.RawMessage(id)})
		return fmt.Errorf("%s: %w", method, ctx.Err())
	}
}
