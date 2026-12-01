package controller

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"vmlab/internal/config"
	"vmlab/internal/model"
	"vmlab/internal/protocol"
	"vmlab/internal/runner"
)

// seedI386 adds an i386 template and kernel, beside the amd64 ones.
func seedI386(t *testing.T, c *Controller, dir string) {
	t.Helper()
	seed(t, c, dir)
	if _, e := c.importTemplate(protocol.Request{
		Name:   "x86",
		Source: filepath.Join(dir, "base.raw"),
		Arch:   model.I386,
	}); e != nil {
		t.Fatal(e)
	}
	if k, e := registerKernel(c, t, dir, "x86-debug", machineI386, machineI386, machineI386); e != nil || k.Arch() != model.I386 {
		t.Fatal(k.Arch(), e)
	}
}

func TestI386GuestsBootWithBhyveload(t *testing.T) {
	dir, _, c := testController(t)
	seedI386(t, c, dir)
	v, e := c.create(protocol.Request{
		Name:       "x86",
		Template:   "x86",
		Kernel:     "x86-debug",
		Disposable: true,
	})
	if e != nil {
		t.Fatal(e)
	}
	if v.Hypervisor() != config.Bhyve || v.Emulated || v.ArchName != model.I386 || v.Provisioning() != model.ProvisionMount {
		t.Fatalf("%+v", v)
	}
	h := c.engineFor(v)
	args, e := h.args(v)
	if e != nil {
		t.Fatal(e)
	}
	if slices.ContainsFunc(args, func(a string) bool { return strings.HasPrefix(a, "bootrom,") }) {
		t.Fatal("an i386 guest got UEFI firmware:", args)
	}
	flags := strings.Join(h.supervisorFlags(v), " ")
	if want := "--loader-memory 2G --loader-console " + v.ConsoleGuest() + " --loader-disk " + v.Disk; flags != want {
		t.Fatal(flags)
	}
	amd := createTest(t, c, "amd", false, true)
	if flags := c.engineFor(amd).supervisorFlags(amd); len(flags) != 0 {
		t.Fatal("an amd64 guest got the loader:", flags)
	}
	if _, e = c.create(protocol.Request{
		Name:     "amd-on-x86",
		Template: "x86",
		Kernel:   "debug",
	}); e == nil || !strings.Contains(e.Error(), "is for i386 but kernel debug is for amd64") {
		t.Fatal(e)
	}
}

func TestI386GuestsRefuseTPMAndGDB(t *testing.T) {
	dir, _, c := testController(t)
	seedI386(t, c, dir)
	port := uint16(2345)
	for want, r := range map[string]protocol.Request{
		"a TPM is not available": {TPM: model.TPMSwtpm},
		"--gdb is not available": {GDBPort: &port},
	} {
		r.Name, r.Template, r.Kernel = "x86", "x86", "x86-debug"
		if _, e := c.create(r); e == nil || !strings.Contains(e.Error(), want) {
			t.Fatal(want, e)
		}
	}
}

func TestI386GuestsNeedBhyve(t *testing.T) {
	_, _, q := qemuController(t, "zfs")
	if _, _, e := q.selectEngine(model.I386); e == nil || !strings.Contains(e.Error(), "need bhyve") {
		t.Fatal(e)
	}
	if got := q.capabilities().Architectures; got[model.I386] != "" {
		t.Fatal(got)
	}
	for name, v := range map[string]model.VM{
		"qemu": {
			Name:           "x",
			GuestOSName:    model.FreeBSD,
			HypervisorName: config.QEMU,
			ArchName:       model.I386,
			ProvisionMode:  model.ProvisionSeed,
		},
		"emulated": {
			Name:           "x",
			GuestOSName:    model.FreeBSD,
			HypervisorName: config.QEMU,
			ArchName:       model.I386,
			Emulated:       true,
			ProvisionMode:  model.ProvisionSeed,
		},
	} {
		if e := validateGuest(v); e == nil {
			t.Error("accepted an i386 guest on", name)
		}
	}
}

// splitlockRunner answers sysctl hw.splitlock_force with out, or fails
// with err.
type splitlockRunner struct {
	*runner.Real
	out string
	err error
}

func (r splitlockRunner) Run(ctx context.Context, p string, args []string, in []byte) (runner.Output, error) {
	if p == sysctl && strings.Join(args, " ") == "-n hw.splitlock_force" {
		return runner.Output{Stdout: []byte(r.out)}, r.err
	}
	return r.Real.Run(ctx, p, args, in)
}

func TestI386GuestsRefuseSplitlockForce(t *testing.T) {
	dir, r, c := testController(t)
	seedI386(t, c, dir)
	if _, e := c.create(protocol.Request{
		Name:     "x86",
		Template: "x86",
		Kernel:   "x86-debug",
	}); e != nil {
		t.Fatal(e)
	}
	createTest(t, c, "amd", false, false)
	c.Runner = splitlockRunner{Real: r, out: "1\n"}
	if _, e := c.start("x86"); e == nil || !strings.Contains(e.Error(), "hw.splitlock_force=0") {
		t.Fatal(e)
	}
	// If the setting can't be read, the start is refused rather than
	// risking the panic.
	c.Runner = splitlockRunner{Real: r, err: errors.New("/sbin/sysctl: signal: killed")}
	if _, e := c.start("x86"); e == nil || !strings.Contains(e.Error(), "checking hw.splitlock_force") {
		t.Fatal(e)
	}
	// An amd64 guest aligns its atomics and starts as before.
	if _, e := c.start("amd"); e != nil {
		t.Fatal(e)
	}
	// A host without split-lock detection has no such sysctl.
	c.Runner = splitlockRunner{Real: r, err: errors.New("/sbin/sysctl: exit status 1: sysctl: unknown oid 'hw.splitlock_force'")}
	if _, e := c.start("x86"); e != nil {
		t.Fatal(e)
	}
}
