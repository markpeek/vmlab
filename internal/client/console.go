package client

import (
	"context"
	"errors"
	"io"
	"net"
	"os"

	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

func Attach(ctx context.Context, socket string, in *os.File, out io.Writer) (result error) {
	conn, e := (&net.Dialer{}).DialContext(ctx, "unix", socket)
	if e != nil {
		return e
	}
	defer func() { _ = conn.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	fd := int(in.Fd())
	if term.IsTerminal(fd) {
		original, e := term.MakeRaw(fd)
		if e != nil {
			return e
		}
		defer func() {
			if e := term.Restore(fd, original); result == nil {
				result = e
			}
		}()
	}
	done := make(chan error, 1)
	go func() { _, e := io.Copy(out, conn); done <- e }()
	// Poll stdin so remote EOF and cancellation can restore the terminal without
	// leaving a goroutine blocked on an operator's terminal.
	for {
		select {
		case e := <-done:
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return e
		default:
		}
		poll := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
		n, e := unix.Poll(poll, 100)
		if errors.Is(e, unix.EINTR) {
			continue
		}
		if e != nil {
			return e
		}
		if n == 0 {
			continue
		}
		b := make([]byte, 4096)
		n, e = in.Read(b)
		if e == io.EOF || n == 0 {
			return nil
		}
		if e != nil {
			return e
		}
		detach := false
		for i, c := range b[:n] {
			if c == 0x1d {
				n = i
				detach = true
				break
			}
		}
		if n > 0 {
			if _, e = conn.Write(b[:n]); e != nil {
				return e
			}
		}
		if detach {
			return nil
		}
	}
}
