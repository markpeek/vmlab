// Package qmp is a minimal client for the QEMU Machine Protocol over a Unix
// socket: capability negotiation, synchronous commands and events.
package qmp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"time"
)

// MaxMessage bounds one QMP message so a misbehaving peer cannot exhaust memory.
const MaxMessage = 4 << 20

// Event is an asynchronous QMP notification, such as SHUTDOWN or GUEST_PANICKED.
type Event struct {
	Event string          `json:"event"`
	Data  json.RawMessage `json:"data,omitempty"`
}

// Error is a QMP command failure reported by QEMU.
type Error struct {
	Class string `json:"class"`
	Desc  string `json:"desc"`
}

func (e *Error) Error() string { return fmt.Sprintf("qmp %s: %s", e.Class, e.Desc) }

type message struct {
	QMP    json.RawMessage `json:"QMP"`
	Return json.RawMessage `json:"return"`
	Error  *Error          `json:"error"`
	Event  string          `json:"event"`
	Data   json.RawMessage `json:"data"`
}

// Client is one QMP connection. It is not safe for concurrent use.
type Client struct {
	conn    net.Conn
	limited *io.LimitedReader
	dec     *json.Decoder
	pending []Event
}

// Dial connects to a QMP server socket and enters command mode.
func Dial(ctx context.Context, path string) (*Client, error) {
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", path)
	if err != nil {
		return nil, err
	}
	c := New(conn)
	if err = c.handshake(ctx); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return c, nil
}

// New wraps an established connection; callers must still negotiate with
// Handshake unless they obtained the client from Dial.
func New(conn net.Conn) *Client {
	limited := &io.LimitedReader{R: conn, N: MaxMessage}
	return &Client{
		conn:    conn,
		limited: limited,
		dec:     json.NewDecoder(limited),
	}
}

func (c *Client) Close() error { return c.conn.Close() }

func (c *Client) deadline(ctx context.Context) func() {
	if d, ok := ctx.Deadline(); ok {
		_ = c.conn.SetDeadline(d)
	} else {
		_ = c.conn.SetDeadline(time.Time{})
	}
	stop := context.AfterFunc(ctx, func() { _ = c.conn.SetDeadline(time.Now()) })
	return func() { stop() }
}

func (c *Client) read() (message, error) {
	var m message
	c.limited.N = MaxMessage
	if err := c.dec.Decode(&m); err != nil {
		return m, err
	}
	return m, nil
}

func (c *Client) handshake(ctx context.Context) error {
	stop := c.deadline(ctx)
	defer stop()
	m, err := c.read()
	if err != nil {
		return err
	}
	if m.QMP == nil {
		return errors.New("qmp: missing greeting")
	}
	_, err = c.execute("qmp_capabilities", nil)
	return err
}

// Execute runs a command and returns its result, queueing events that arrive
// before the reply.
func (c *Client) Execute(ctx context.Context, command string, args any) (json.RawMessage, error) {
	stop := c.deadline(ctx)
	defer stop()
	return c.execute(command, args)
}

func (c *Client) execute(command string, args any) (json.RawMessage, error) {
	req := map[string]any{"execute": command}
	if args != nil {
		req["arguments"] = args
	}
	if err := json.NewEncoder(c.conn).Encode(req); err != nil {
		return nil, err
	}
	for {
		m, err := c.read()
		if err != nil {
			return nil, err
		}
		switch {
		case m.Error != nil:
			return nil, m.Error
		case m.Return != nil:
			return m.Return, nil
		case m.Event != "":
			c.pending = append(c.pending, Event{Event: m.Event, Data: m.Data})
		}
	}
}

// NextEvent returns the next queued or received event.
func (c *Client) NextEvent(ctx context.Context) (Event, error) {
	if len(c.pending) > 0 {
		e := c.pending[0]
		c.pending = c.pending[1:]
		return e, nil
	}
	stop := c.deadline(ctx)
	defer stop()
	for {
		m, err := c.read()
		if err != nil {
			return Event{}, err
		}
		if m.Event != "" {
			return Event{Event: m.Event, Data: m.Data}, nil
		}
	}
}

// Status is the result of query-status, for example "running", "paused" or
// "guest-panicked".
type Status struct {
	Running bool   `json:"running"`
	Status  string `json:"status"`
}

// QueryStatus reports the guest run state.
func (c *Client) QueryStatus(ctx context.Context) (Status, error) {
	var s Status
	b, err := c.Execute(ctx, "query-status", nil)
	if err != nil {
		return s, err
	}
	return s, json.Unmarshal(b, &s)
}

// Shutdown is the data of a SHUTDOWN event.
type Shutdown struct {
	Guest  bool   `json:"guest"`
	Reason string `json:"reason"`
}
