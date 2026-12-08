package console

import (
	"bytes"
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type safeBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}
func (b *safeBuffer) String() string { b.mu.Lock(); defer b.mu.Unlock(); return b.b.String() }
func TestDeviceValidation(t *testing.T) {
	if err := ValidateDevice("/dev/nmdm12B"); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/dev/nmdm12A", "/dev/ttyu0", "/dev/nmdmB", "/dev/nmdm1B/../x"} {
		if ValidateDevice(p) == nil {
			t.Fatal(p)
		}
	}
}
func TestCaptureExclusiveClientAndSlowReader(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "vmlab-console-")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	socket := filepath.Join(dir, "s")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	host, guest := net.Pipe()
	defer func() { _ = guest.Close() }()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	log := &safeBuffer{}
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, listener, host, host, log) }()
	first, err := net.Dial("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = first.Close() }()
	if err = first.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	// Guest bytes establish that the first client was accepted before contention.
	for i := 0; i < 100; i++ {
		if _, err = guest.Write([]byte("boot\n")); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Millisecond)
		if i == 3 {
			break
		}
	}
	buf := make([]byte, 5)
	if _, err = io.ReadFull(first, buf); err != nil || string(buf) != "boot\n" {
		t.Fatal(string(buf), err)
	}
	second, err := net.Dial("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	if err = second.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	message, err := io.ReadAll(second)
	_ = second.Close()
	if err != nil || !strings.Contains(string(message), "already has") {
		t.Fatal(string(message), err)
	}
	input := make(chan string, 1)
	go func() {
		b := make([]byte, 3)
		_, err := io.ReadFull(guest, b)
		if err != nil {
			input <- err.Error()
		} else {
			input <- string(b)
		}
	}()
	if _, err = first.Write([]byte("ddb")); err != nil {
		t.Fatal(err)
	}
	if s := <-input; s != "ddb" {
		t.Fatal(s)
	}
	// Stop reading the client and emit more than its bounded queue and socket
	// buffers. Capture must finish regardless of the interactive reader.
	payload := bytes.Repeat([]byte("panic!\n"), 500000)
	written := make(chan error, 1)
	go func() { _, err := guest.Write(payload); written <- err }()
	select {
	case err := <-written:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("slow client blocked capture")
	}
	deadline := time.Now().Add(time.Second)
	for len(log.String()) < 20+len(payload) && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if !strings.HasSuffix(log.String(), string(payload)) {
		t.Fatal("serial evidence incomplete")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("broker did not stop")
	}
}

func TestSerialSocketBroker(t *testing.T) {
	dir := t.TempDir()
	private := filepath.Join(dir, PrivateDir)
	if err := os.Mkdir(private, 0750); err != nil {
		t.Fatal(err)
	}
	serial, socket, logPath := filepath.Join(private, SerialSocket), filepath.Join(dir, "console.sock"), filepath.Join(dir, "serial.log")
	if ValidateSerialSocket(serial, socket) == nil {
		t.Fatal("accepted a group-accessible private directory")
	}
	if err := os.Chmod(private, 0700); err != nil {
		t.Fatal(err)
	}
	if ValidateSerialSocket(filepath.Join(dir, SerialSocket), socket) == nil || ValidateSerialSocket(filepath.Join(private, "other.sock"), socket) == nil {
		t.Fatal("accepted serial socket outside the VM runtime")
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- RunSerialSocket(ctx, serial, socket, logPath) }()
	var guest net.Conn
	var err error
	for i := 0; i < 200; i++ {
		// Both sockets exist before the guest connects; the serial socket is
		// unlinked once the hypervisor's connection is accepted.
		if info, statErr := os.Stat(socket); statErr == nil && info.Mode()&os.ModeSocket != 0 {
			if info, err = os.Stat(serial); err != nil || info.Mode().Perm() != 0600 {
				t.Fatal("serial socket is not private", err)
			}
			if guest, err = net.Dial("unix", serial); err == nil {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil || guest == nil {
		t.Fatal("guest could not connect", err)
	}
	if _, err = guest.Write([]byte("boot message\n")); err != nil {
		t.Fatal(err)
	}
	client, err := net.Dial("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = client.Write([]byte("typed\n")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 6)
	_ = guest.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err = io.ReadFull(guest, buf); err != nil || string(buf) != "typed\n" {
		t.Fatal(string(buf), err)
	}
	for i := 0; i < 200; i++ {
		if b, _ := os.ReadFile(logPath); strings.Contains(string(b), "boot message") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if b, _ := os.ReadFile(logPath); !strings.Contains(string(b), "boot message") {
		t.Fatal("serial output not logged:", string(b))
	}
	// A restarted hypervisor reconnects and the log continues.
	_ = guest.Close()
	var again net.Conn
	for i := 0; i < 200; i++ {
		if again, err = net.Dial("unix", serial); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil {
		t.Fatal("hypervisor could not reconnect:", err)
	}
	if _, err = again.Write([]byte("second boot\n")); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 200; i++ {
		if b, _ := os.ReadFile(logPath); strings.Contains(string(b), "second boot") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if b, _ := os.ReadFile(logPath); !strings.Contains(string(b), "boot message\nsecond boot") {
		t.Fatal("log did not continue after reconnect:", string(b))
	}
	_ = again.Close()
	_ = client.Close()
	cancel()
	if err = <-done; err != nil {
		t.Fatal(err)
	}
}
