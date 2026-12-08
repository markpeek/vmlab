package qmp

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeQEMU serves one connection with a scripted reply per received command.
func fakeQEMU(t *testing.T, replies map[string]string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "qmp.sock")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = conn.Write([]byte(`{"QMP": {"version": {}, "capabilities": []}}` + "\n"))
		s := bufio.NewScanner(conn)
		for s.Scan() {
			var req struct {
				Execute string `json:"execute"`
			}
			if json.Unmarshal(s.Bytes(), &req) != nil {
				return
			}
			reply, ok := replies[req.Execute]
			if !ok {
				reply = `{"error": {"class": "CommandNotFound", "desc": "no"}}`
			}
			_, _ = conn.Write([]byte(reply + "\n"))
		}
	}()
	return path
}

func TestCommandsEventsAndErrors(t *testing.T) {
	path := fakeQEMU(t, map[string]string{
		"qmp_capabilities": `{"return": {}}`,
		"query-status":     `{"event": "GUEST_PANICKED", "data": {"action": "pause"}}` + "\n" + `{"return": {"running": false, "status": "guest-panicked"}}`,
		"quit":             `{"return": {}}` + "\n" + `{"event": "SHUTDOWN", "data": {"guest": false, "reason": "host-qmp-quit"}}`,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := Dial(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	status, err := c.QueryStatus(ctx)
	if err != nil || status.Status != "guest-panicked" || status.Running {
		t.Fatal(status, err)
	}
	if e, err := c.NextEvent(ctx); err != nil || e.Event != "GUEST_PANICKED" {
		t.Fatal("queued event", e, err)
	}
	if _, err = c.Execute(ctx, "quit", nil); err != nil {
		t.Fatal(err)
	}
	e, err := c.NextEvent(ctx)
	if err != nil || e.Event != "SHUTDOWN" {
		t.Fatal(e, err)
	}
	var d Shutdown
	if err = json.Unmarshal(e.Data, &d); err != nil || d.Reason != "host-qmp-quit" {
		t.Fatal(d, err)
	}
	if _, err = c.Execute(ctx, "bogus", nil); err == nil || !strings.Contains(err.Error(), "CommandNotFound") {
		t.Fatal("error not reported", err)
	}
}

func TestRejectsMissingGreeting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	go func() {
		conn, err := listener.Accept()
		if err == nil {
			_, _ = conn.Write([]byte(`{"return": {}}` + "\n"))
			_ = conn.Close()
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := Dial(ctx, path); err == nil {
		t.Fatal("accepted server without greeting")
	}
}
