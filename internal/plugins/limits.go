package plugins

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// What one session of a plugin may send Baton in all: the MCP library queues a plugin's own requests without a
// limit, so Baton counts what comes in and ends the session. Every message takes at least a line.
const (
	sessionBytes = 64 << 20
	sessionLines = 100_000
	// maxOwnRequests is how many requests and notifications of its own a program may send in a session.
	maxOwnRequests = 5000
)

var errTooMuch = errors.New("the plugin sent more than Baton takes from it")

// meter counts what a session reads.
type meter struct{ bytes, lines, own atomic.Int64 }

func (m *meter) add(p []byte) error {
	if m.bytes.Add(int64(len(p))) > sessionBytes || m.lines.Add(int64(bytes.Count(p, []byte{'\n'}))) > sessionLines {
		return errTooMuch
	}
	return nil
}

// worn reports that a session is better replaced at the next quiet moment.
func (m *meter) worn() bool {
	return m.bytes.Load() > sessionBytes/2 || m.lines.Load() > sessionLines/2 || m.own.Load() > maxOwnRequests/2
}

type meteredReader struct {
	r io.Reader
	m *meter
}

func (r meteredReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if e := r.m.add(p[:n]); e != nil {
		return 0, e
	}
	return n, err
}

// noRequests keeps a program's own requests from the MCP library: Baton offers a plugin nothing, so a ping is
// answered, any other request refused and a notification dropped, one at a time.
type noRequests struct {
	mcp.Transport
	m *meter
}

func (t noRequests) Connect(ctx context.Context) (mcp.Connection, error) {
	c, err := t.Transport.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &noRequestsConn{Connection: c, m: t.m}, nil
}

type noRequestsConn struct {
	mcp.Connection
	m *meter
}

func (c *noRequestsConn) Read(ctx context.Context) (jsonrpc.Message, error) {
	for {
		msg, err := c.Connection.Read(ctx)
		if err != nil {
			return nil, err
		}
		r, ok := msg.(*jsonrpc.Request)
		if !ok {
			return msg, nil
		}
		if c.m.own.Add(1) > maxOwnRequests {
			return nil, errTooMuch
		}
		if !r.ID.IsValid() {
			continue
		}
		answer := &jsonrpc.Response{ID: r.ID, Result: []byte(`{}`)}
		if r.Method != "ping" {
			answer.Result, answer.Error = nil, &jsonrpc.Error{Code: jsonrpc.CodeMethodNotFound, Message: "Baton offers plugins nothing"}
		}
		if err := c.Write(ctx, answer); err != nil {
			return nil, fmt.Errorf("answer the plugin: %w", err)
		}
	}
}

// maxCalls is how many tool calls one session works on at once; more wait for their turn, within their own time
// limit. It stays below maxRemoteCalls, whose refusal ends the session for everyone.
const maxCalls = 8

// maxRemoteCalls is how many requests to an address may be open at once.
const maxRemoteCalls = 16

// remoteTransport carries one session with an address: it adds the plugin's headers, counts what comes back, holds
// the number of open requests down and ends them with the session. The MCP library answers whatever a server asks
// with a request of its own that nothing else would ever end.
type remoteTransport struct {
	next http.RoundTripper
	h    http.Header
	m    *meter
	ctx  context.Context //nolint:containedctx // the session's life
	open chan struct{}
}

func (t *remoteTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	select {
	case t.open <- struct{}{}:
	default:
		return nil, errors.New("too many open requests to the plugin")
	}
	ctx, cancel := context.WithCancel(r.Context())
	stop := context.AfterFunc(t.ctx, cancel)
	end := sync.OnceFunc(func() {
		stop()
		cancel()
		<-t.open
	})
	r = r.Clone(ctx)
	for k, v := range t.h {
		r.Header[k] = v
	}
	resp, err := t.next.RoundTrip(r)
	if err != nil {
		end()
		return nil, err
	}
	resp.Body = &endingBody{Reader: meteredReader{io.LimitReader(resp.Body, maxMessage), t.m}, c: resp.Body, end: end}
	return resp, nil
}

type endingBody struct {
	io.Reader
	c   io.Closer
	end func()
}

func (b *endingBody) Close() error {
	defer b.end()
	return b.c.Close()
}

// maxGateConns is how many connections a slot may hold open to its gate.
const maxGateConns = 64

// limitListener takes at most n connections at a time; the others wait in the kernel's queue.
type limitListener struct {
	net.Listener
	free chan struct{}
	done chan struct{}
	once sync.Once
}

func newLimitListener(l net.Listener, n int) *limitListener {
	return &limitListener{Listener: l, free: make(chan struct{}, n), done: make(chan struct{})}
}

func (l *limitListener) Accept() (net.Conn, error) {
	select {
	case l.free <- struct{}{}:
	case <-l.done:
		return nil, net.ErrClosed
	}
	c, err := l.Listener.Accept()
	if err != nil {
		<-l.free
		return nil, err
	}
	return &limitConn{Conn: c, release: sync.OnceFunc(func() { <-l.free })}, nil
}

func (l *limitListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return l.Listener.Close()
}

type limitConn struct {
	net.Conn
	release func()
}

func (c *limitConn) Close() error {
	defer c.release()
	return c.Conn.Close()
}

// gateIdle closes a connection to a gate that asks for nothing.
const gateIdle = time.Minute
