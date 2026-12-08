// Package console brokers exclusive interactive access while recording every byte.
package console

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"time"

	"vmlab/internal/daemon"
	"vmlab/internal/model"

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

// SerialSocket is the socket a QEMU guest serial port connects to, in the
// root-only PrivateDir beside the client socket, so lab users cannot
// impersonate the guest.
const (
	SerialSocket = model.SerialSocket
	PrivateDir   = model.QEMUPrivateDir
)

// ValidateSerialSocket accepts only the VM's serial socket in the private
// directory beside its client socket, so the broker never binds elsewhere.
func ValidateSerialSocket(path, socket string) error {
	if !filepath.IsAbs(path) || filepath.Base(path) != SerialSocket || filepath.Dir(path) != filepath.Join(filepath.Dir(socket), PrivateDir) {
		return fmt.Errorf("serial socket must be %s/%s beside the console socket", PrivateDir, SerialSocket)
	}
	info, err := os.Lstat(filepath.Dir(path))
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return fmt.Errorf("%s must be a private directory", filepath.Dir(path))
	}
	return nil
}

// Run brokers an nmdm device (bhyve). RunSerialSocket brokers a QEMU serial
// chardev that connects to the broker.
func Run(ctx context.Context, device, socket, logPath string) error {
	if err := ValidateDevice(device); err != nil {
		return err
	}
	if err := daemon.PrepareSocket(socket); err != nil {
		return err
	}
	fd, err := unix.Open(device, unix.O_RDWR|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(fd), device)
	defer func() { _ = f.Close() }()
	original, err := term.MakeRaw(fd)
	if err != nil {
		return err
	}
	defer func() { _ = term.Restore(fd, original) }()
	log, listener, err := openClient(socket, logPath)
	if err != nil {
		return err
	}
	defer func() { _ = log.Close(); _ = listener.Close() }()
	return Serve(ctx, listener, f, f, log)
}

func openClient(socket, logPath string) (*rotatingLog, *net.UnixListener, error) {
	log, err := openRotatingLog(logPath, MaxLog)
	if err != nil {
		return nil, nil, err
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		_ = log.Close()
		return nil, nil, err
	}
	if err = os.Chmod(socket, 0660); err != nil {
		_ = log.Close()
		_ = listener.Close()
		return nil, nil, err
	}
	return log, listener, nil
}

// RunSerialSocket listens on serial for the hypervisor's serial port before
// the hypervisor starts, so no early boot output is lost, and brokers it
// exactly as an nmdm device. When the supervisor restarts QEMU for a
// provisioning reboot, the new QEMU reconnects and the log continues. The
// client socket is ready immediately; input sent while no hypervisor is
// connected is discarded.
func RunSerialSocket(ctx context.Context, serial, socket, logPath string) error {
	if err := ValidateSerialSocket(serial, socket); err != nil {
		return err
	}
	for _, p := range []string{serial, socket} {
		if err := daemon.PrepareSocket(p); err != nil {
			return err
		}
	}
	device, err := net.ListenUnix("unix", &net.UnixAddr{Name: serial, Net: "unix"})
	if err != nil {
		return err
	}
	defer func() { _ = device.Close() }()
	if err = os.Chmod(serial, 0600); err != nil {
		return err
	}
	log, listener, err := openClient(socket, logPath)
	if err != nil {
		return err
	}
	defer func() { _ = log.Close(); _ = listener.Close() }()
	stream := &reconnecting{listener: device}
	stop := context.AfterFunc(ctx, func() { _ = stream.Close() })
	defer stop()
	err = Serve(ctx, listener, stream, stream, log)
	if ctx.Err() != nil {
		return nil
	}
	return err
}

// reconnecting is a serial stream across successive hypervisor connections.
type reconnecting struct {
	listener *net.UnixListener
	mu       sync.Mutex
	conn     net.Conn
}

func (r *reconnecting) current() net.Conn {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.conn
}

func (r *reconnecting) Read(p []byte) (int, error) {
	for {
		conn := r.current()
		if conn == nil {
			c, err := r.listener.Accept()
			if err != nil {
				return 0, err
			}
			r.mu.Lock()
			r.conn = c
			r.mu.Unlock()
			continue
		}
		n, err := conn.Read(p)
		if n > 0 || err == nil {
			return n, nil
		}
		// The hypervisor exited; wait for its successor.
		_ = conn.Close()
		r.mu.Lock()
		if r.conn == conn {
			r.conn = nil
		}
		r.mu.Unlock()
	}
}

func (r *reconnecting) Write(p []byte) (int, error) {
	if conn := r.current(); conn != nil {
		return conn.Write(p)
	}
	return len(p), nil
}

func (r *reconnecting) Close() error {
	err := r.listener.Close()
	if conn := r.current(); conn != nil {
		_ = conn.Close()
	}
	return err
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
			n, err := reader.Read(buf)
			if n > 0 {
				if _, writeErr := log.Write(buf[:n]); writeErr != nil {
					captureDone <- writeErr
					return
				}
				b.publish(buf[:n])
			}
			if err != nil {
				captureDone <- err
				return
			}
		}
	}()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				acceptDone <- err
				return
			}
			b.mu.Lock()
			if b.active != nil {
				b.mu.Unlock()
				_ = conn.SetWriteDeadline(time.Now().Add(100 * time.Millisecond))
				_, _ = io.WriteString(conn, "vmlab: console already has an interactive client\n")
				_ = conn.Close()
				continue
			}
			s := &session{
				conn:  conn,
				queue: make(chan []byte, 64),
				done:  make(chan struct{}),
			}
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
							if err := s.conn.SetWriteDeadline(time.Now().Add(250 * time.Millisecond)); err != nil {
								s.close()
								return
							}
							if _, err := s.conn.Write(bytes); err != nil {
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
	case err := <-captureDone:
		if !errors.Is(err, io.EOF) {
			result = err
		}
	case err := <-acceptDone:
		result = err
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
