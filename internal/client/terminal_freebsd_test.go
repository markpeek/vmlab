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
			unit, err := unix.IoctlGetInt(int(fd), unix.TIOCGPTN)
			if err != nil {
				t.Fatal(err)
			}
			slave, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", unit), os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = slave.Close() }()
			before, err := term.GetState(int(slave.Fd()))
			if err != nil {
				t.Fatal(err)
			}
			dir, err := os.MkdirTemp("/tmp", "vmlab-terminal-")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = os.RemoveAll(dir) }()
			socket := filepath.Join(dir, "s")
			listener, err := net.Listen("unix", socket)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = listener.Close() }()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- Attach(ctx, socket, slave, io.Discard) }()
			conn, err := listener.Accept()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close() }()
			raw := false
			for i := 0; i < 100; i++ {
				state, err := term.GetState(int(slave.Fd()))
				if err != nil {
					t.Fatal(err)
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
			case "cancel":
				cancel()
			case "detach":
				if _, err = master.Write([]byte{0x1d}); err != nil {
					t.Fatal(err)
				}
			case "eof":
				_ = conn.Close()
			}
			select {
			case err := <-done:
				if mode != "cancel" && err != nil {
					t.Fatal(err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("attach did not return")
			}
			after, err := term.GetState(int(slave.Fd()))
			if err != nil || !reflect.DeepEqual(before, after) {
				t.Fatal("terminal state not restored", err)
			}
		})
	}
}
