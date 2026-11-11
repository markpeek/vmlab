package daemon

import (
	"bhyve-automation-go/internal/protocol"
	"bufio"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type handler struct{ calls int }

func (h *handler) Handle(_ context.Context, r protocol.Request) protocol.Response {
	h.calls++
	return protocol.Success(r.Operation, []string{})
}
func TestSocketRequests(t *testing.T) {
	for _, scenario := range []struct {
		name, input string
		ok          bool
		calls       int
	}{{"success", "{\"version\":1,\"operation\":\"template_list\"}\n", true, 1}, {"bad version", "{\"version\":2,\"operation\":\"template_list\"}\n", false, 0}, {"malformed", "{\n", false, 0}} {
		t.Run(scenario.name, func(t *testing.T) {
			server, client := net.Pipe()
			defer func() { _ = client.Close() }()
			h := &handler{}
			done := make(chan error, 1)
			go func() { defer func() { _ = server.Close() }(); done <- Serve(context.Background(), server, h) }()
			if _, e := client.Write([]byte(scenario.input)); e != nil {
				t.Fatal(e)
			}
			line, e := bufio.NewReader(client).ReadBytes('\n')
			if e != nil {
				t.Fatal(e)
			}
			var r protocol.Response
			if e = json.Unmarshal(line, &r); e != nil {
				t.Fatal(e)
			}
			if r.OK != scenario.ok {
				t.Fatal(string(line))
			}
			if e = <-done; e != nil {
				t.Fatal(e)
			}
			if h.calls != scenario.calls {
				t.Fatal(h.calls)
			}
		})
	}
}
func TestOversizeAndTruncation(t *testing.T) {
	for _, body := range []string{strings.Repeat("x", protocol.MaxRequest+1) + "\n", "{"} {
		server, client := net.Pipe()
		h := &handler{}
		done := make(chan error, 1)
		go func() { defer func() { _ = server.Close() }(); done <- Serve(context.Background(), server, h) }()
		_, _ = client.Write([]byte(body))
		_ = client.Close()
		if e := <-done; e == nil {
			t.Fatal("accepted invalid framing")
		}
		if h.calls != 0 {
			t.Fatal("dispatched invalid frame")
		}
	}
}
func TestPrepareSocket(t *testing.T) {
	dir, e := os.MkdirTemp("/tmp", "blg-socket-")
	if e != nil {
		t.Fatal(e)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	p := filepath.Join(dir, "control.sock")
	if e = PrepareSocket(p); e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(p, []byte("keep"), 0600); e != nil {
		t.Fatal(e)
	}
	if PrepareSocket(p) == nil {
		t.Fatal("removed regular file")
	}
	if e = os.Remove(p); e != nil {
		t.Fatal(e)
	}
	l, e := net.ListenUnix("unix", &net.UnixAddr{Net: "unix", Name: p})
	if e != nil {
		t.Fatal(e)
	}
	l.SetUnlinkOnClose(false)
	if PrepareSocket(p) == nil {
		t.Fatal("removed live socket")
	}
	if e = l.Close(); e != nil {
		t.Fatal(e)
	}
	if e = PrepareSocket(p); e != nil {
		t.Fatal(e)
	}
	if _, e = os.Lstat(p); !os.IsNotExist(e) {
		t.Fatal(e)
	}
	if PrepareSocket("relative") == nil {
		t.Fatal("accepted relative path")
	}
}
