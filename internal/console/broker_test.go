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
	if e := ValidateDevice("/dev/nmdm12B"); e != nil {
		t.Fatal(e)
	}
	for _, p := range []string{"/dev/nmdm12A", "/dev/ttyu0", "/dev/nmdmB", "/dev/nmdm1B/../x"} {
		if ValidateDevice(p) == nil {
			t.Fatal(p)
		}
	}
}
func TestCaptureExclusiveClientAndSlowReader(t *testing.T) {
	dir, e := os.MkdirTemp("/tmp", "vmlab-console-")
	if e != nil {
		t.Fatal(e)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	socket := filepath.Join(dir, "s")
	listener, e := net.Listen("unix", socket)
	if e != nil {
		t.Fatal(e)
	}
	host, guest := net.Pipe()
	defer func() { _ = guest.Close() }()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	log := &safeBuffer{}
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, listener, host, host, log) }()
	first, e := net.Dial("unix", socket)
	if e != nil {
		t.Fatal(e)
	}
	defer func() { _ = first.Close() }()
	if e = first.SetReadDeadline(time.Now().Add(2 * time.Second)); e != nil {
		t.Fatal(e)
	}
	// Guest bytes establish that the first client was accepted before contention.
	for i := 0; i < 100; i++ {
		if _, e = guest.Write([]byte("boot\n")); e != nil {
			t.Fatal(e)
		}
		time.Sleep(time.Millisecond)
		if i == 3 {
			break
		}
	}
	b := make([]byte, 5)
	if _, e = io.ReadFull(first, b); e != nil || string(b) != "boot\n" {
		t.Fatal(string(b), e)
	}
	second, e := net.Dial("unix", socket)
	if e != nil {
		t.Fatal(e)
	}
	if e = second.SetReadDeadline(time.Now().Add(time.Second)); e != nil {
		t.Fatal(e)
	}
	message, e := io.ReadAll(second)
	_ = second.Close()
	if e != nil || !strings.Contains(string(message), "already has") {
		t.Fatal(string(message), e)
	}
	input := make(chan string, 1)
	go func() {
		b := make([]byte, 3)
		_, e := io.ReadFull(guest, b)
		if e != nil {
			input <- e.Error()
		} else {
			input <- string(b)
		}
	}()
	if _, e = first.Write([]byte("ddb")); e != nil {
		t.Fatal(e)
	}
	if s := <-input; s != "ddb" {
		t.Fatal(s)
	}
	// Stop reading the client and emit more than its bounded queue and socket
	// buffers. Capture must finish regardless of the interactive reader.
	payload := bytes.Repeat([]byte("panic!\n"), 500000)
	written := make(chan error, 1)
	go func() { _, e := guest.Write(payload); written <- e }()
	select {
	case e := <-written:
		if e != nil {
			t.Fatal(e)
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
	case e := <-done:
		if e != nil {
			t.Fatal(e)
		}
	case <-time.After(time.Second):
		t.Fatal("broker did not stop")
	}
}
