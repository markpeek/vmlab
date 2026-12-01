package controller

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"vmlab/internal/protocol"
)

// Unit tests run controllers under long temporary directories with fake
// hypervisors that bind no sockets, so they lift the socket path limit;
// TestSocketPathLimit restores it.
var realSocketPathMax = socketPathMax

func TestMain(m *testing.M) {
	socketPathMax = 1 << 16
	os.Exit(m.Run())
}

func TestSocketPathLimit(t *testing.T) {
	socketPathMax = realSocketPathMax
	defer func() { socketPathMax = 1 << 16 }()
	_, _, c := testController(t)
	// The runtime root fits only a short VM name: its longest socket is
	// RUNTIME/vms/NAME/qemu/qmp-events.sock.
	fixed := len("/vms/") + len("/qemu/qmp-events.sock")
	short := "a"
	c.Config.SocketPath = filepath.Join("/", strings.Repeat("r", socketPathMax-fixed-len(short)-1), "s")
	if e := c.checkSocketPaths(short); e != nil {
		t.Fatal("a path of exactly the limit was refused:", e)
	}
	if e := c.checkSocketPaths(short + "b"); e == nil || !strings.Contains(e.Error(), "shorter VM name or socket_path") {
		t.Fatal(e)
	}
	if _, e := c.create(protocol.Request{
		Name:     short + "b",
		Template: "base",
		Kernel:   "debug",
	}); e == nil || !strings.Contains(e.Error(), "bytes long") {
		t.Fatal("create accepted a VM whose sockets are too long:", e)
	}
}
