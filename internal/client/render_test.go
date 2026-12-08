package client

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

	"vmlab/internal/model"
	"vmlab/internal/protocol"
	"vmlab/internal/stats"

	"github.com/spf13/cobra"
)

// inUTC makes printed times independent of the host's time zone.
func inUTC(t *testing.T) {
	local := time.Local
	time.Local = time.UTC
	t.Cleanup(func() { time.Local = local })
}

func TestRenderReadableOutput(t *testing.T) {
	inUTC(t)
	pid, started := uint32(42), uint64(1796000000)
	vm := model.VM{
		Name:      "t1",
		Owner:     &model.Owner{UID: 1001, User: "alice"},
		Template:  "freebsd-15",
		Kernel:    "generic-15",
		CPUs:      4,
		Memory:    "3G",
		Tap:       "tap3",
		Address:   "192.0.2.13",
		Share9P:   true,
		Phase:     model.Running,
		PID:       &pid,
		StartedAt: &started,
	}
	withDisks := vm
	withDisks.DataDisks = []model.DataDisk{{Size: "50G"}, {Size: "8G"}}
	for _, tc := range []struct {
		name      string
		operation protocol.Operation
		response  protocol.Response
		want      string
	}{
		{"failure", protocol.VMStart, protocol.Failure(errors.New("VM t1 is running")), "VM t1 is running\n"},
		{"no data", protocol.VMDestroy, protocol.Success("VM destroyed", nil), "VM destroyed\n"},
		{"start", protocol.VMStart, protocol.Success("VM started", vm), "VM started: t1 (pid 42, address 192.0.2.13, kernel generic-15)\n"},
		{"create", protocol.VMCreate, protocol.Success("VM created", vm), "VM created: t1 (freebsd/amd64 on bhyve, 4 vCPUs, 3G memory, kernel generic-15, address 192.0.2.13)\n"},
		{"create with disks", protocol.VMCreate, protocol.Success("VM created", withDisks), "VM created: t1 (freebsd/amd64 on bhyve, 4 vCPUs, 3G memory, kernel generic-15, address 192.0.2.13, 2 data disks)\n"},
		{"set", protocol.VMSet, protocol.Success("VM settings changed", vm), "VM settings changed: t1 (4 vCPUs, 3G memory, network lab)\n"},
		{"stop", protocol.VMStop, protocol.Success("VM stopped", vm), "VM stopped: t1\n"},
		{"collect", protocol.RunCollect, protocol.Success("run collected", "/artifacts/t1-1"), "run collected: /artifacts/t1-1\n"},
		{"status", protocol.VMStatus, protocol.Success("VM status", vm), `name:       t1
phase:      running
pid:        42
started:    2026-11-30 00:53:20
guest:      freebsd/amd64 on bhyve
template:   freebsd-15
kernel:     generic-15
resources:  4 vCPUs, 3G memory
address:    192.0.2.13
network:    lab
tap:        tap3
9p share:   yes
owner:      alice
`},
		{"templates", protocol.TemplateList, protocol.Success("templates", []model.Template{{
			Name:      "freebsd-15",
			RootFS:    model.RootZFS,
			Source:    "/images/a.raw",
			Bytes:     6 << 30,
			CreatedAt: 1796000000,
		}}), "NAME        GUEST    ARCH   ROOT  SIZE   TPM  CREATED              SOURCE\nfreebsd-15  freebsd  amd64  zfs   6144M  -    2026-11-30 00:53:20  /images/a.raw\n"},
		{"no templates", protocol.TemplateList, protocol.Success("templates", []model.Template{}), "no templates\n"},
		{"logs", protocol.VMLogs, protocol.Success("VM logs", map[string][]string{
			"hypervisor": {},
			"extra":      {"x"},
			"serial":     {"login:\r", "a\tb", "\x1b[2J"},
		}), "==> serial <==\nlogin:\na        b\n?[2J\n\n==> hypervisor <==\n(empty)\n\n==> extra <==\nx\n"},
		{"stats", protocol.VMStats, protocol.Success("VM stats", stats.VMStats{
			Name: "t1",
			VCPUs: []stats.VCPUStats{
				{ID: 0, Counters: []stats.Counter{{Description: "exits", Value: 12345}, {Description: "idle", Value: 0}}},
				{ID: 1, Counters: []stats.Counter{{Description: "exits", Value: 7}, {Description: "idle", Value: 0}}},
			},
		}), "COUNTER  VCPU0  VCPU1\nexits    12345      7\n1 more counter is zero on every vCPU; --json lists them\n"},
	} {
		var out bytes.Buffer
		if err := render(&out, false, tc.operation, tc.response); err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		if out.String() != tc.want {
			t.Errorf("%s: got\n%s\nwant\n%s", tc.name, out.String(), tc.want)
		}
	}
}

func TestFailuresGoToStderrUnlessJSON(t *testing.T) {
	failed := protocol.Failure(errors.New("no such VM"))
	for _, tc := range []struct {
		json           bool
		stdout, stderr string
	}{
		{false, "", "vmlab: no such VM\n"},
		{true, `"ok": false`, ""},
	} {
		var stdout, stderr bytes.Buffer
		cmd := &cobra.Command{}
		cmd.SetOut(&stdout)
		cmd.SetErr(&stderr)
		var exit *ExitError
		if err := output(cmd, tc.json, protocol.VMStatus, "t1", false, failed); !errors.As(err, &exit) || exit.Code != 2 {
			t.Fatalf("json %v: %v", tc.json, err)
		}
		if !strings.Contains(stdout.String(), tc.stdout) || (tc.stdout == "" && stdout.Len() > 0) || stderr.String() != tc.stderr {
			t.Errorf("json %v: stdout %q, stderr %q", tc.json, stdout.String(), stderr.String())
		}
	}
}

func TestStatusListsDataDisks(t *testing.T) {
	vm := model.VM{
		Name:      "t1",
		DataDisks: []model.DataDisk{{Size: "50G"}, {Size: "8G"}},
		Phase:     model.Created,
	}
	var out bytes.Buffer
	if err := render(&out, false, protocol.VMStatus, protocol.Success("VM status", vm)); err != nil || !strings.Contains(out.String(), "data disks:  50G, 8G\n") {
		t.Fatalf("%v\n%s", err, out.String())
	}
}
