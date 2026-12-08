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
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", socket)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	fd := int(in.Fd())
	if term.IsTerminal(fd) {
		original, err := term.MakeRaw(fd)
		if err != nil {
			return err
		}
		defer func() {
			if err := term.Restore(fd, original); result == nil {
				result = err
			}
		}()
	}
	done := make(chan error, 1)
	go func() { _, err := io.Copy(out, conn); done <- err }()
	// Poll stdin so remote EOF and cancellation can restore the terminal without
	// leaving a goroutine blocked on an operator's terminal.
	for {
		select {
		case err := <-done:
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		default:
		}
		poll := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
		ready, err := unix.Poll(poll, 100)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return err
		}
		if ready == 0 {
			continue
		}
		buf := make([]byte, 4096)
		ready, err = in.Read(buf)
		if err == io.EOF || ready == 0 {
			return nil
		}
		if err != nil {
			return err
		}
		detach := false
		for i, c := range buf[:ready] {
			if c == 0x1d {
				ready = i
				detach = true
				break
			}
		}
		if ready > 0 {
			if _, err = conn.Write(buf[:ready]); err != nil {
				return err
			}
		}
		if detach {
			return nil
		}
	}
}
