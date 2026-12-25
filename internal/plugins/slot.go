package plugins

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"
)

// Conn is a running program in a slot: Read is its standard output, Write its standard input. Closing it ends
// the program and everything it started.
type Conn struct {
	c    net.Conn
	r    *bufio.Reader
	rest []byte
	mu   sync.Mutex
	tail string
	code int
	done sync.Once
}

// StartSlot connects to a slot's socket, sends the start message and waits until the program is in place.
// The caller switches the slot's hosts in two hooks: free runs when nothing of an earlier program is left in the
// slot and before anything is fetched, before runs just ahead of the program's first instruction.
func StartSlot(ctx context.Context, socket string, st Start, files []byte, free, before func()) (*Conn, error) {
	c, err := (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, "unix", socket)
	if err != nil {
		return nil, fmt.Errorf("the plugin slot does not answer: %w", err)
	}
	ok := false
	defer func() {
		if !ok {
			_ = c.Close()
		}
	}()
	stop := context.AfterFunc(ctx, func() { _ = c.SetDeadline(time.Now()) })
	defer stop()
	r := bufio.NewReaderSize(c, 32<<10)
	kind, p, err := readFrame(r)
	var werr error
	if err == nil && kind == frameHello {
		if free != nil {
			free()
		}
		st.FilesSize = int64(len(files))
		werr = writeStart(c, st, bytes.NewReader(files)) // the slot's own answer says more than a broken pipe
		kind, p, err = readFrame(r)
	}
	switch {
	case ctx.Err() != nil:
		return nil, fmt.Errorf("the plugin did not start in time: %w", ctx.Err())
	case err != nil:
		return nil, fmt.Errorf("the plugin slot ended early: %w", errors.Join(werr, err))
	case kind == frameError:
		return nil, errors.New(strings.TrimSpace(string(p)))
	case kind != frameReady:
		return nil, errors.New("the plugin slot answered out of turn")
	}
	if before != nil {
		before()
	}
	if _, err := c.Write([]byte{goByte}); err != nil {
		return nil, err
	}
	if !stop() {
		return nil, ctx.Err()
	}
	ok = true
	return &Conn{c: c, r: r, code: noExitCode}, nil
}

func (c *Conn) Read(p []byte) (int, error) {
	for len(c.rest) == 0 {
		kind, b, err := readFrame(c.r)
		if err != nil {
			return 0, io.EOF // hung up: the same as an end
		}
		switch kind {
		case frameOut:
			c.rest = b
		case frameExit:
			c.mu.Lock()
			c.code, c.tail = noExitCode, ""
			if len(b) > 0 {
				c.code, c.tail = int(b[0]), string(b[1:])
			}
			c.mu.Unlock()
			return 0, io.EOF
		default:
			return 0, errors.New("the plugin slot answered out of turn")
		}
	}
	n := copy(p, c.rest)
	c.rest = c.rest[n:]
	return n, nil
}

func (c *Conn) Write(p []byte) (int, error) {
	_ = c.c.SetWriteDeadline(time.Now().Add(30 * time.Second)) // a program that reads nothing must not hold Baton
	return c.c.Write(p)
}

// Close ends the program.
func (c *Conn) Close() error {
	var err error
	c.done.Do(func() { err = c.c.Close() })
	return err
}

// Code is the program's exit code once it has ended (noExitCode before, and when it was ended).
func (c *Conn) Code() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.code
}

// Tail is the end of the program's standard error once it has ended ("" before). It is the program's text:
// mask keys before showing it.
func (c *Conn) Tail() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.tail
}
