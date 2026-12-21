package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"vmlab/internal/config"
	"vmlab/internal/model"
	"vmlab/internal/protocol"
)

func TestRemoteArguments(t *testing.T) {
	vm := model.VM{Address: "192.0.2.10", Phase: model.Running}
	program, args, err := RemoteArgs("ssh", vm, Remote{Identity: "/keys/private"}, []string{"uname", "-a"})
	if err != nil || program != "/usr/bin/ssh" || !slices.Equal(args[len(args)-4:], []string{"--", "root@192.0.2.10", "uname", "-a"}) {
		t.Fatal(program, args, err)
	}
	for _, verb := range []string{"push", "pull"} {
		program, args, err = RemoteArgs(verb, vm, Remote{Recursive: true}, []string{"-source", "-destination"})
		if err != nil || program != "/usr/bin/scp" || !slices.Contains(args, "--") {
			t.Fatal(program, args, err)
		}
	}
	// Nothing in the user's ssh config can forward their agent, ports or
	// connections to a guest.
	for _, verb := range []string{"ssh", "push"} {
		_, args, _ = RemoteArgs(verb, vm, Remote{}, []string{"a", "b"})
		for _, want := range []string{"ForwardAgent=no", "ClearAllForwardings=yes", "ControlMaster=no", "ProxyJump=none"} {
			if i := slices.Index(args, want); i < 1 || args[i-1] != "-o" || i > slices.Index(args, "--") {
				t.Fatal(verb, want, args)
			}
		}
	}
	vm.Address = "-oProxyCommand=bad"
	if _, _, err = RemoteArgs("ssh", vm, Remote{}, nil); err == nil {
		t.Fatal("accepted invalid address")
	}
}
func TestCLIMapsEveryOperation(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "vmlab-client-")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	// vm create sends the identity's public key; nothing comes from the
	// user's own settings.
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	t.Setenv(PublicKeyVariable, "")
	identity := filepath.Join(dir, "id")
	t.Setenv(IdentityVariable, identity)
	for p, body := range map[string]string{identity: "private", identity + ".pub": testPublicKey + "\n"} {
		if err = os.WriteFile(p, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	socket := filepath.Join(dir, "s")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	for _, op := range protocol.Operations {
		t.Run(string(op), func(t *testing.T) {
			seen := make(chan protocol.Request, 1)
			go func() {
				conn, err := listener.Accept()
				if err != nil {
					return
				}
				defer func() { _ = conn.Close() }()
				var r protocol.Request
				if err = json.NewDecoder(conn).Decode(&r); err != nil {
					return
				}
				seen <- r
				_ = json.NewEncoder(conn).Encode(protocol.Success("ok", []string{}))
			}()
			// The command words come from the wire name, so this also
			// checks each constant's string.
			words := map[protocol.Operation][]string{protocol.VMSetKernel: {"vm", "set-kernel"}}[op]
			if words == nil {
				words = strings.Split(string(op), "_")
			}
			args := append([]string{"--socket", socket, "--json"}, words...)
			switch op {
			case protocol.HostDoctor, protocol.HostInit, protocol.KernelList, protocol.TemplateList, protocol.VMList:
			default:
				args = append(args, "case")
			}
			switch op {
			case protocol.KernelRegister, protocol.TemplateImport:
				args = append(args, "/input")
			case protocol.RunRemove:
				args = append(args, "--confirm")
			case protocol.RunStart:
				args = append(args, "--template", "base", "--kernel", "debug", "--no-ssh-key")
			case protocol.VMCreate:
				args = append(args, "--template", "base", "--kernel", "debug")
			case protocol.VMGenerationPin:
				args = append(args, "3", "keep")
			case protocol.VMSet:
				args = append(args, "--cpus", "4")
			case protocol.VMSetKernel:
				args = append(args, "--build", "/obj")
			}
			cmd := Command()
			cmd.SetArgs(args)
			var out, stderr bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&stderr)
			if err = cmd.ExecuteContext(context.Background()); err != nil {
				t.Fatal(args, err)
			}
			r := <-seen
			if r.Operation != op || r.Version != protocol.Version || stderr.Len() != 0 {
				t.Fatal(r, stderr.String())
			}
			if op == protocol.VMCreate && (r.PublicKey != testPublicKey || r.NoSSHKey) || op == protocol.RunStart && (r.PublicKey != "" || !r.NoSSHKey) {
				t.Fatal(op, r.PublicKey, r.NoSSHKey)
			}
			if op == protocol.VMSet && (r.CPUs == nil || *r.CPUs != 4 || r.Memory != nil) {
				t.Fatal(op, r.CPUs, r.Memory)
			}
		})
	}
}

func TestVMListShowsUnloadableVMs(t *testing.T) {
	data, err := json.Marshal([]model.VM{{Name: "bad", Problem: "PCI device 9/9/9 is not allowlisted\x1b[2J"}})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err = render(&out, false, protocol.VMList, protocol.Success("VMs", json.RawMessage(data))); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); !strings.Contains(got, "bad   unloadable  -") || !strings.HasSuffix(got, "bad: PCI device 9/9/9 is not allowlisted?[2J\n") {
		t.Fatalf("%q", got)
	}
}

func TestVMListTable(t *testing.T) {
	pid, exit, reboot, failed := uint32(42), int32(1), int32(0), int32(4)
	data, err := json.Marshal([]model.VM{
		{
			Name:     "alpha",
			Template: "base",
			Kernel:   "debug",
			Address:  "192.0.2.10",
			Phase:    model.Running,
			PID:      &pid,
		},
		{
			Name:           "beta",
			Template:       "base",
			GuestOSName:    model.Linux,
			HypervisorName: config.QEMU,
			Kernel:         "debug",
			Address:        "192.0.2.11",
			Phase:          model.Stopped,
			ExitStatus:     &exit,
		},
		{
			Name:       "delta",
			Template:   "base",
			Kernel:     "debug",
			Address:    "192.0.2.13",
			Phase:      model.Stopped,
			ExitStatus: &exit,
			ExitReason: model.ExitPoweroff,
		},
		{
			Name:       "old",
			Template:   "base",
			Kernel:     "debug",
			Address:    "192.0.2.14",
			Phase:      model.Stopped,
			ExitStatus: &reboot,
		},
		{
			Name:       "broken",
			Template:   "base",
			Kernel:     "debug",
			Address:    "192.0.2.15",
			Phase:      model.Stopped,
			ExitStatus: &failed,
			ExitReason: model.ExitError,
		},
		{
			Name:       "panicked",
			Template:   "base",
			Kernel:     "debug",
			Address:    "192.0.2.16",
			Phase:      model.Collected,
			ExitStatus: &reboot,
			ExitReason: model.ExitReboot,
		},
		{
			Name:           "gamma",
			Template:       "arm",
			HypervisorName: config.QEMU,
			ArchName:       model.ARM64,
			Emulated:       true,
			Kernel:         "arm-debug",
			Address:        "192.0.2.12",
			Phase:          model.Created,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err = render(&out, false, protocol.VMList, protocol.Success("VMs", json.RawMessage(data))); err != nil {
		t.Fatal(err)
	}
	want := "NAME      PHASE                    PID  ADDRESS     NET  GUEST    ARCH   HYPERVISOR       TEMPLATE  KERNEL\n" +
		"alpha     running                  42   192.0.2.10  lab  freebsd  amd64  bhyve            base      debug\n" +
		"beta      stopped (exit 1)         -    192.0.2.11  lab  linux    amd64  qemu             base      debug\n" +
		"delta     stopped (poweroff)       -    192.0.2.13  lab  freebsd  amd64  bhyve            base      debug\n" +
		"old       stopped (reboot)         -    192.0.2.14  lab  freebsd  amd64  bhyve            base      debug\n" +
		"broken    stopped (error, exit 4)  -    192.0.2.15  lab  freebsd  amd64  bhyve            base      debug\n" +
		"panicked  collected (reboot)       -    192.0.2.16  lab  freebsd  amd64  bhyve            base      debug\n" +
		"gamma     created                  -    192.0.2.12  lab  freebsd  arm64  qemu (emulated)  arm       arm-debug\n"
	if out.String() != want {
		t.Fatalf("got\n%s", out.String())
	}
	out.Reset()
	if err = render(&out, false, protocol.VMList, protocol.Success("VMs", []model.VM{})); err != nil || out.String() != "no VMs\n" {
		t.Fatal(out.String(), err)
	}
}

func TestArchitecturesLine(t *testing.T) {
	ways := map[string]string{"arm64": "emulated", "amd64": "hardware"}
	if got := architectures(ways, nil); got != "amd64 (hardware); arm64 (emulated)" {
		t.Fatal(got)
	}
	choices := map[string]map[string]string{
		"amd64": {"bhyve": "hardware", "qemu": "emulated"},
		"arm64": {"qemu": "emulated"},
	}
	if got := architectures(ways, choices); got != "amd64 (bhyve hardware, qemu emulated); arm64 (qemu emulated)" {
		t.Fatal(got)
	}
}

func TestKernelTables(t *testing.T) {
	list := []kernelUse{{
		Kernel:      model.Kernel{Name: "generic-15", Files: make([]model.KernelFile, 3)},
		Bytes:       3 << 20,
		UniqueBytes: 1 << 20,
		VMs:         []string{"a", "b"},
		Runs:        2,
	}}
	var out bytes.Buffer
	if err := render(&out, false, protocol.KernelList, protocol.Success("kernels", list)); err != nil {
		t.Fatal(err)
	}
	want := "NAME        GUEST    ARCH   RELEASE  FILES  SIZE  ONLY HERE  VMS  RUNS\ngeneric-15  freebsd  amd64  -        3      3M    1M         a,b  2\n"
	if out.String() != want {
		t.Fatalf("got\n%s", out.String())
	}
	gens := []kernelUse{{
		Kernel: model.Kernel{
			Name:       "dev#2",
			Generation: 2,
			CreatedAt:  0,
			Files:      make([]model.KernelFile, 4),
			Changed:    []string{"kernel", "kernel.debug"},
			NewBytes:   100 << 20,
		},
		Current:  true,
		Booted:   true,
		PinnedAs: []string{"good"},
	}}
	out.Reset()
	if err := render(&out, false, protocol.VMGenerations, protocol.Success("generations", gens)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "GENERATION") || !strings.Contains(out.String(), "current,booted") || !strings.Contains(out.String(), "100M") || !strings.Contains(out.String(), "good") {
		t.Fatal(out.String())
	}
	out.Reset()
	built := model.Kernel{
		Name:     "dev#2",
		Files:    []model.KernelFile{{Bytes: 3 << 20}, {Bytes: 1 << 20}},
		Changed:  []string{"a", "b", "c", "d", "e", "f", "g", "h", "i"},
		NewBytes: 1 << 20,
	}
	if err := render(&out, false, protocol.VMBuild, protocol.Success("new generation dev#2", built)); err != nil || out.String() != "new generation dev#2\ndev#2: 2 files, 4M, 1M new; changed: a, b, c, d, e, f, g, h and 1 more\n" {
		t.Fatal(out.String(), err)
	}
	out.Reset()
	if err := render(&out, false, protocol.KernelList, protocol.Success("kernels", []kernelUse{})); err != nil || out.String() != "no kernels\n" {
		t.Fatal(out.String(), err)
	}
}

// testPublicKey is a throwaway ed25519 key with no private half kept.
const testPublicKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIFshvXtKYM7jaPWBGNZKrlCdPfCobBOIt9+VhWyGtnTZ lab@test"

func TestSeveralNamesSendOneRequestEach(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "s")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	seen := make(chan string, 8)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			var r protocol.Request
			if json.NewDecoder(conn).Decode(&r) == nil {
				seen <- r.Name
				response := protocol.Success("VM destroyed", nil)
				if r.Name == "b" {
					response = protocol.Failure(errors.New("no VM named b"))
				}
				// x gets no answer, as when the daemon restarts.
				if r.Name != "x" {
					_ = json.NewEncoder(conn).Encode(response)
				}
			}
			_ = conn.Close()
		}
	}()
	var stdout, stderr bytes.Buffer
	cmd := Command()
	cmd.SetArgs([]string{"--socket", socket, "vm", "destroy", "a", "b", "c"})
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	var exit *ExitError
	if err = cmd.Execute(); !errors.As(err, &exit) || exit.Code != 2 {
		t.Fatal(err)
	}
	names := []string{}
	for range 3 {
		names = append(names, <-seen)
	}
	if !slices.Equal(names, []string{"a", "b", "c"}) {
		t.Fatal("requests for", names)
	}
	if stdout.String() != "VM destroyed: a\nVM destroyed: c\n" || stderr.String() != "vmlab: b: no VM named b\n" {
		t.Fatalf("stdout %q, stderr %q", stdout.String(), stderr.String())
	}

	// A request that gets no answer is that name's failure; the rest
	// still go.
	stdout.Reset()
	stderr.Reset()
	cmd = Command()
	cmd.SetArgs([]string{"--socket", socket, "vm", "destroy", "a", "x", "c"})
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	if err = cmd.Execute(); !errors.As(err, &exit) || exit.Code != 2 {
		t.Fatal(err)
	}
	names = names[:0]
	for range 3 {
		names = append(names, <-seen)
	}
	if !slices.Equal(names, []string{"a", "x", "c"}) || stdout.String() != "VM destroyed: a\nVM destroyed: c\n" || !strings.HasPrefix(stderr.String(), "vmlab: x: ") {
		t.Fatalf("requests for %v, stdout %q, stderr %q", names, stdout.String(), stderr.String())
	}

	// --generation names one VM's generation, so it takes one name.
	cmd = Command()
	cmd.SetArgs([]string{"--socket", socket, "vm", "start", "a", "b", "--generation", "2"})
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	if err = cmd.Execute(); err == nil || !strings.Contains(err.Error(), "--generation applies to one VM") {
		t.Fatal(err)
	}
}

func TestRunRemovePreviewsAndAsksOnce(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "s")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	seen := make(chan protocol.Request, 16)
	var last protocol.Request
	runs := protocol.Runs{
		Runs: []protocol.Run{{
			Name:        "t-z-100",
			VM:          "t-z",
			State:       protocol.RunReplaced,
			CollectedAt: 100,
			Bytes:       3 << 20,
		}},
		Bytes:      3 << 20,
		StoreBytes: 1 << 20,
	}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			var r protocol.Request
			if json.NewDecoder(conn).Decode(&r) == nil {
				seen <- r
				response := protocol.Success("runs", runs)
				if r.Operation == protocol.RunRemove && !r.Confirm {
					response = protocol.Failure(errors.New("run removal requires --confirm"))
					response.NeedsConfirm = true
				}
				_ = json.NewEncoder(conn).Encode(response)
			}
			_ = conn.Close()
		}
	}()
	defer func(saved func() bool) { interactive = saved }(interactive)
	remove := func(tty bool, answer string, args ...string) (string, string, []protocol.Operation, error) {
		interactive = func() bool { return tty }
		var stdout, stderr bytes.Buffer
		cmd := Command()
		cmd.SetArgs(append([]string{"--socket", socket, "run", "remove"}, args...))
		cmd.SetIn(strings.NewReader(answer))
		cmd.SetOut(&stdout)
		cmd.SetErr(&stderr)
		err := cmd.Execute()
		ops := []protocol.Operation{}
		for len(seen) > 0 {
			r := <-seen
			ops = append(ops, r.Operation)
			last = r
		}
		return stdout.String(), stderr.String(), ops, err
	}
	var exit *ExitError

	// Not a terminal: the preview, exit 2, nothing removed.
	out, errOut, ops, err := remove(false, "", "--orphaned")
	if !errors.As(err, &exit) || exit.Code != 2 || !slices.Equal(ops, []protocol.Operation{protocol.RunList}) ||
		!strings.Contains(out, "t-z-100") || !strings.Contains(errOut, "Remove this run (3M, plus 1M of kernel files)? Add --confirm") {
		t.Fatalf("%v %v\n%s%s", err, ops, out, errOut)
	}
	// A terminal and yes: one question, then the removal with confirm.
	out, _, ops, err = remove(true, "y\n", "--orphaned")
	if err != nil || !slices.Equal(ops, []protocol.Operation{protocol.RunList, protocol.RunRemove}) || !strings.Contains(out, "[y/N] removed 1 run: 3M, plus 1M of kernel files") {
		t.Fatalf("%v %v\n%s", err, ops, out)
	}
	// The removal names the runs shown, not the filters, which could
	// match more runs by the time the answer comes.
	if !last.Confirm || !slices.Equal(last.Runs, []string{"t-z-100"}) || last.Orphaned || last.OlderThan != "" || last.Name != "" || last.All {
		t.Fatalf("%+v", last)
	}
	// A terminal and anything else: cancelled.
	_, errOut, ops, err = remove(true, "\n", "t-z-100")
	if !errors.As(err, &exit) || exit.Code != 1 || len(ops) != 1 || !strings.Contains(errOut, "nothing removed") {
		t.Fatalf("%v %v %s", err, ops, errOut)
	}
	// --confirm skips the preview.
	if _, _, ops, err = remove(false, "", "--all", "--confirm"); err != nil || !slices.Equal(ops, []protocol.Operation{protocol.RunRemove}) {
		t.Fatal(err, ops)
	}
	// Nothing selected, or names with filters, is refused before asking
	// the daemon.
	if _, _, ops, err = remove(true, "y\n"); err == nil || len(ops) != 0 {
		t.Fatal(err, ops)
	}
	if _, _, ops, err = remove(true, "y\n", "t-z-100", "--all"); err == nil || len(ops) != 0 {
		t.Fatal(err, ops)
	}
	// --all with a filter would remove only what the filter matches.
	if _, _, ops, err = remove(true, "y\n", "--all", "--vm", "t-z"); err == nil || len(ops) != 0 {
		t.Fatal(err, ops)
	}
	// With --json, the daemon's refusal is the answer: JSON with
	// needs_confirm, never a list that looks like a success.
	out, _, ops, err = remove(false, "", "--json", "--orphaned")
	var refused protocol.Response
	if !errors.As(err, &exit) || exit.Code != 2 || !slices.Equal(ops, []protocol.Operation{protocol.RunRemove}) || last.Confirm ||
		json.Unmarshal([]byte(out), &refused) != nil || refused.OK || !refused.NeedsConfirm {
		t.Fatalf("%v %v %q", err, ops, out)
	}
}

// Ctrl-C reaches the client as a cancelled context; the prompt must end
// without waiting for a line of input.
func TestPromptEndsOnInterrupt(t *testing.T) {
	in, _ := io.Pipe() // never written: a user who doesn't answer
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := ask(ctx, in)
		done <- err
	}()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the prompt ignored the interrupt")
	}
}

func TestConfirmRefusalsAskInATerminal(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "s")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	seen := make(chan protocol.Request, 16)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			var r protocol.Request
			if json.NewDecoder(conn).Decode(&r) == nil {
				seen <- r
				// "kept" isn't disposable; "temp" is.
				response := protocol.Success("VM destroyed", nil)
				if r.Name == "kept" && !r.Confirm {
					response = protocol.Failure(errors.New("non-disposable VM destruction requires --confirm"))
					response.NeedsConfirm = true
				}
				_ = json.NewEncoder(conn).Encode(response)
			}
			_ = conn.Close()
		}
	}()
	defer func(saved func() bool) { interactive = saved }(interactive)
	destroy := func(tty bool, answer string, args ...string) (string, string, []string, error) {
		interactive = func() bool { return tty }
		var stdout, stderr bytes.Buffer
		cmd := Command()
		cmd.SetArgs(append([]string{"--socket", socket}, args...))
		cmd.SetIn(strings.NewReader(answer))
		cmd.SetOut(&stdout)
		cmd.SetErr(&stderr)
		err := cmd.Execute()
		requests := []string{}
		for len(seen) > 0 {
			r := <-seen
			requests = append(requests, fmt.Sprintf("%s:%v", r.Name, r.Confirm))
		}
		return stdout.String(), stderr.String(), requests, err
	}
	var exit *ExitError

	out, _, requests, err := destroy(true, "yes\n", "vm", "destroy", "kept")
	if err != nil || !slices.Equal(requests, []string{"kept:false", "kept:true"}) || !strings.Contains(out, "VM kept isn't disposable. Destroy it, with its disks and any 9P share? [y/N] VM destroyed: kept") {
		t.Fatalf("%v %v %q", err, requests, out)
	}
	_, errOut, requests, err := destroy(true, "n\n", "vm", "destroy", "kept")
	if !errors.As(err, &exit) || exit.Code != 1 || len(requests) != 1 || !strings.Contains(errOut, "nothing changed") {
		t.Fatalf("%v %v %q", err, requests, errOut)
	}
	// Not a terminal, or --json: refused as before, without asking.
	for _, args := range [][]string{{"vm", "destroy", "kept"}, {"--json", "vm", "destroy", "kept"}} {
		tty := args[0] == "--json"
		if _, _, requests, err = destroy(tty, "y\n", args...); !errors.As(err, &exit) || exit.Code != 2 || len(requests) != 1 {
			t.Fatalf("%v: %v %v", args, err, requests)
		}
	}
	// Several names: only the VM that needs it is asked about; a no skips
	// it and the rest go ahead.
	out, _, requests, err = destroy(true, "n\n", "vm", "destroy", "kept", "temp")
	if !errors.As(err, &exit) || exit.Code != 2 || !slices.Equal(requests, []string{"kept:false", "temp:false"}) || !strings.Contains(out, "VM destroyed: temp") {
		t.Fatalf("%v %v %q", err, requests, out)
	}
}
