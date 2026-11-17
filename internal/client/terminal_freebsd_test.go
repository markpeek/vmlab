//go:build freebsd

package client

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

func TestTerminalRestoredOnDetachEOFAndCancellation(t *testing.T) {
	for _, mode := range []string{"detach", "eof", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			fd, _, errno := unix.Syscall(unix.SYS_POSIX_OPENPT, uintptr(unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC), 0, 0)
			if errno != 0 {
				t.Fatal(errno)
			}
			master := os.NewFile(fd, "pty-master")
			defer func() { _ = master.Close() }()
			unit, e := unix.IoctlGetInt(int(fd), unix.TIOCGPTN)
			if e != nil {
				t.Fatal(e)
			}
			slave, e := os.OpenFile(fmt.Sprintf("/dev/pts/%d", unit), os.O_RDWR, 0)
			if e != nil {
				t.Fatal(e)
			}
			defer func() { _ = slave.Close() }()
			before, e := term.GetState(int(slave.Fd()))
			if e != nil {
				t.Fatal(e)
			}
			dir, e := os.MkdirTemp("/tmp", "vmlab-terminal-")
			if e != nil {
				t.Fatal(e)
			}
			defer func() { _ = os.RemoveAll(dir) }()
			socket := filepath.Join(dir, "s")
			listener, e := net.Listen("unix", socket)
			if e != nil {
				t.Fatal(e)
			}
			defer func() { _ = listener.Close() }()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- Attach(ctx, socket, slave, io.Discard) }()
			conn, e := listener.Accept()
			if e != nil {
				t.Fatal(e)
			}
			defer func() { _ = conn.Close() }()
			raw := false
			for i := 0; i < 100; i++ {
				state, e := term.GetState(int(slave.Fd()))
				if e != nil {
					t.Fatal(e)
				}
				if !reflect.DeepEqual(before, state) {
					raw = true
					break
				}
				time.Sleep(time.Millisecond)
			}
			if !raw {
				t.Fatal("terminal never entered raw mode")
			}
			switch mode {
			case "detach":
				if _, e = master.Write([]byte{0x1d}); e != nil {
					t.Fatal(e)
				}
			case "eof":
				_ = conn.Close()
			case "cancel":
				cancel()
			}
			select {
			case e := <-done:
				if mode != "cancel" && e != nil {
					t.Fatal(e)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("attach did not return")
			}
			after, e := term.GetState(int(slave.Fd()))
			if e != nil || !reflect.DeepEqual(before, after) {
				t.Fatal("terminal state not restored", e)
			}
		})
	}
}
