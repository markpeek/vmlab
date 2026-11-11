package client

import (
	"bhyve-automation-go/internal/model"
	"bhyve-automation-go/internal/protocol"
	"bytes"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestRemoteArguments(t *testing.T) {
	vm := model.VM{Phase: model.Running, Address: "192.0.2.10"}
	p, args, e := RemoteArgs("ssh", vm, "/keys/private", false, []string{"uname", "-a"})
	if e != nil || p != "/usr/bin/ssh" || !slices.Equal(args[len(args)-4:], []string{"--", "root@192.0.2.10", "uname", "-a"}) {
		t.Fatal(p, args, e)
	}
	for _, verb := range []string{"push", "pull"} {
		p, args, e = RemoteArgs(verb, vm, "", true, []string{"-source", "-destination"})
		if e != nil || p != "/usr/bin/scp" || !slices.Contains(args, "--") {
			t.Fatal(p, args, e)
		}
	}
	vm.Address = "-oProxyCommand=bad"
	if _, _, e = RemoteArgs("ssh", vm, "", false, nil); e == nil {
		t.Fatal("accepted invalid address")
	}
}
func TestCLIMapsEveryOperation(t *testing.T) {
	dir, e := os.MkdirTemp("/tmp", "blg-client-")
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
			args := []string{"--socket", socket, "--json", string(parts[0]), string(parts[1])}
			switch op {
			case "host_init", "host_doctor", "template_list", "symbols_list":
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
			if r.Operation != op || r.Version != 1 {
				t.Fatal(r)
			}
		})
	}
}
