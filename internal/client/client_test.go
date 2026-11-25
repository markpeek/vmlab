package client

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"vmlab/internal/model"
	"vmlab/internal/protocol"
)

func TestRemoteArguments(t *testing.T) {
	vm := model.VM{Phase: model.Running, Address: "192.0.2.10"}
	p, args, e := RemoteArgs("ssh", vm, Remote{Identity: "/keys/private"}, []string{"uname", "-a"})
	if e != nil || p != "/usr/bin/ssh" || !slices.Equal(args[len(args)-4:], []string{"--", "root@192.0.2.10", "uname", "-a"}) {
		t.Fatal(p, args, e)
	}
	for _, verb := range []string{"push", "pull"} {
		p, args, e = RemoteArgs(verb, vm, Remote{Recursive: true}, []string{"-source", "-destination"})
		if e != nil || p != "/usr/bin/scp" || !slices.Contains(args, "--") {
			t.Fatal(p, args, e)
		}
	}
	vm.Address = "-oProxyCommand=bad"
	if _, _, e = RemoteArgs("ssh", vm, Remote{}, nil); e == nil {
		t.Fatal("accepted invalid address")
	}
}
func TestCLIMapsEveryOperation(t *testing.T) {
	dir, e := os.MkdirTemp("/tmp", "vmlab-client-")
	if e != nil {
		t.Fatal(e)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	socket := filepath.Join(dir, "s")
	l, e := net.Listen("unix", socket)
	if e != nil {
		t.Fatal(e)
	}
	defer func() { _ = l.Close() }()
	for _, op := range protocol.Operations {
		t.Run(op, func(t *testing.T) {
			seen := make(chan protocol.Request, 1)
			go func() {
				conn, e := l.Accept()
				if e != nil {
					return
				}
				defer func() { _ = conn.Close() }()
				var r protocol.Request
				if e = json.NewDecoder(conn).Decode(&r); e != nil {
					return
				}
				seen <- r
				_ = json.NewEncoder(conn).Encode(protocol.Success("ok", []string{}))
			}()
			parts := bytes.SplitN([]byte(op), []byte("_"), 2)
			args := []string{"--socket", socket, "--json", string(parts[0])}
			args = append(args, strings.Split(string(parts[1]), "_")...)
			switch op {
			case "host_init", "host_doctor", "template_list", "symbols_list", "vm_list":
			default:
				args = append(args, "case")
			}
			switch op {
			case "template_import", "symbols_register":
				args = append(args, "/input")
			case "vm_create", "run_start":
				args = append(args, "--template", "base", "--symbols", "debug")
			}
			cmd := Command()
			cmd.SetArgs(args)
			var out bytes.Buffer
			cmd.SetOut(&out)
			if e = cmd.ExecuteContext(context.Background()); e != nil {
				t.Fatal(args, e)
			}
			r := <-seen
			if r.Operation != op || r.Version != protocol.Version {
				t.Fatal(r)
			}
		})
	}
}

func TestVMListTable(t *testing.T) {
	pid, exit := uint32(42), int32(1)
	data, e := json.Marshal([]model.VM{
		{Name: "alpha", Phase: model.Running, PID: &pid, Address: "192.0.2.10", Template: "base", Symbols: "debug"},
		{Name: "beta", Phase: model.Stopped, ExitStatus: &exit, Address: "192.0.2.11", Template: "base", Symbols: "debug", GuestOSName: model.Linux, HypervisorName: "qemu"},
		{Name: "gamma", Phase: model.Created, Address: "192.0.2.12", Template: "arm", Symbols: "arm-debug", HypervisorName: "qemu", ArchName: model.ARM64, Emulated: true},
	})
	if e != nil {
		t.Fatal(e)
	}
	var out bytes.Buffer
	if e = render(&out, false, "vm_list", protocol.Success("VMs", json.RawMessage(data))); e != nil {
		t.Fatal(e)
	}
	want := "NAME   PHASE             PID  ADDRESS     GUEST    ARCH   HYPERVISOR       TEMPLATE  SYMBOLS\n" +
		"alpha  running           42   192.0.2.10  freebsd  amd64  bhyve            base      debug\n" +
		"beta   stopped (exit 1)  -    192.0.2.11  linux    amd64  qemu             base      debug\n" +
		"gamma  created           -    192.0.2.12  freebsd  arm64  qemu (emulated)  arm       arm-debug\n"
	if out.String() != want {
		t.Fatalf("got\n%s", out.String())
	}
	out.Reset()
	if e = render(&out, false, "vm_list", protocol.Success("VMs", []model.VM{})); e != nil || out.String() != "no VMs\n" {
		t.Fatal(out.String(), e)
	}
}

func TestArchitecturesLine(t *testing.T) {
	if got := architectures(map[string]string{"arm64": "emulated", "amd64": "hardware"}); got != "amd64 (hardware), arm64 (emulated)" {
		t.Fatal(got)
	}
}
