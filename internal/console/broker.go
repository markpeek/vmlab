// Package console brokers exclusive interactive access while recording every byte.
package console

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"regexp"
	"sync"
	"time"

	"bhyve-automation-go/internal/daemon"

	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

var deviceRE = regexp.MustCompile(`^/dev/nmdm[0-9]+B$`)

func ValidateDevice(path string) error {
	if !deviceRE.MatchString(path) {
		return fmt.Errorf("console device must be /dev/nmdm<unit>B")
	}
	return nil
}
func Run(ctx context.Context, device, socket, logPath string) error {
	if e := ValidateDevice(device); e != nil {
		return e
	}
	if e := daemon.PrepareSocket(socket); e != nil {
		return e
	}
	fd, e := unix.Open(device, unix.O_RDWR|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if e != nil {
		return e
	}
	f := os.NewFile(uintptr(fd), device)
	defer func() { _ = f.Close() }()
	original, e := term.MakeRaw(fd)
	if e != nil {
		return e
	}
	defer func() { _ = term.Restore(fd, original) }()
	log, e := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND|unix.O_NOFOLLOW, 0640)
	if e != nil {
		return e
	}
	defer func() { _ = log.Close() }()
	listener, e := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if e != nil {
		return e
	}
	defer func() { _ = listener.Close() }()
	if e = os.Chmod(socket, 0660); e != nil {
		return e
	}
	return Serve(ctx, listener, f, f, log)
}

type session struct {
	conn  net.Conn
	queue chan []byte
	done  chan struct{}
	once  sync.Once
}

func (s *session) close() { s.once.Do(func() { close(s.done); _ = s.conn.Close() }) }

type broker struct {
	mu     sync.Mutex
	active *session
}

func (b *broker) publish(bytes []byte) {
	b.mu.Lock()
	s := b.active
	b.mu.Unlock()
	if s != nil {
		select {
		case <-s.done:
		case s.queue <- append([]byte{}, bytes...):
		default:
			s.close()
		}
	}
}

// Serve decouples capture from slow clients with a bounded queue. An overflowing
// client is detached; serial logging continues without waiting for its socket.
func Serve(parent context.Context, listener net.Listener, reader io.ReadCloser, writer io.Writer, log io.Writer) error {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	b := &broker{}
	captureDone := make(chan error, 1)
	acceptDone := make(chan error, 1)
	var sessions sync.WaitGroup
	go func() {
		buf := make([]byte, 16*1024)
		for {
			n, e := reader.Read(buf)
			if n > 0 {
				if _, writeErr := log.Write(buf[:n]); writeErr != nil {
					captureDone <- writeErr
					return
				}
				b.publish(buf[:n])
			}
			if e != nil {
				captureDone <- e
				return
			}
		}
	}()
	go func() {
		for {
			conn, e := listener.Accept()
			if e != nil {
				acceptDone <- e
				return
			}
			b.mu.Lock()
			if b.active != nil {
				b.mu.Unlock()
				_ = conn.SetWriteDeadline(time.Now().Add(100 * time.Millisecond))
				_, _ = io.WriteString(conn, "bhyve-lab: console already has an interactive client\n")
				_ = conn.Close()
				continue
			}
			s := &session{conn: conn, queue: make(chan []byte, 64), done: make(chan struct{})}
			b.active = s
			b.mu.Unlock()
			sessions.Add(1)
			go func() {
				defer sessions.Done()
				defer s.close()
				sendDone := make(chan struct{})
				go func() {
					defer close(sendDone)
					for {
						select {
						case <-s.done:
							return
						case bytes := <-s.queue:
							if e := s.conn.SetWriteDeadline(time.Now().Add(250 * time.Millisecond)); e != nil {
								s.close()
								return
							}
							if _, e := s.conn.Write(bytes); e != nil {
								s.close()
								return
							}
						}
					}
				}()
				_, _ = io.Copy(writer, s.conn)
				s.close()
				<-sendDone
				b.mu.Lock()
				if b.active == s {
					b.active = nil
				}
				b.mu.Unlock()
			}()
		}
	}()
	var result error
	select {
	case <-ctx.Done():
	case e := <-captureDone:
		if !errors.Is(e, io.EOF) {
			result = e
		}
	case e := <-acceptDone:
		result = e
	}
	_ = listener.Close()
	_ = reader.Close()
	b.mu.Lock()
	if b.active != nil {
		b.active.close()
	}
	b.mu.Unlock()
	sessions.Wait()
	return result
}
