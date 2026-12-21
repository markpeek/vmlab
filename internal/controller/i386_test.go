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
	if _, err := c.importTemplate(protocol.Request{
		Name:   "x86",
		Source: filepath.Join(dir, "base.raw"),
		Arch:   model.I386,
	}); err != nil {
		t.Fatal(err)
	}
	if kern, err := registerKernel(c, t, dir, "x86-debug", machineI386, machineI386, machineI386); err != nil || kern.Arch() != model.I386 {
		t.Fatal(kern.Arch(), err)
	}
}

func TestI386GuestsBootWithBhyveload(t *testing.T) {
	dir, _, c := testController(t)
	seedI386(t, c, dir)
	vm, err := c.create(protocol.Request{
		Name:       "x86",
		Template:   "x86",
		Kernel:     "x86-debug",
		Disposable: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if vm.Hypervisor() != config.Bhyve || vm.Emulated || vm.ArchName != model.I386 || vm.Provisioning() != model.ProvisionMount {
		t.Fatalf("%+v", vm)
	}
	hypervisor := c.engineFor(vm)
	args, err := hypervisor.args(vm)
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(args, func(a string) bool { return strings.HasPrefix(a, "bootrom,") }) {
		t.Fatal("an i386 guest got UEFI firmware:", args)
	}
	flags := strings.Join(hypervisor.supervisorFlags(vm), " ")
	if want := "--loader-memory 2G --loader-console " + vm.ConsoleGuest() + " --loader-disk " + vm.Disk; flags != want {
		t.Fatal(flags)
	}
	amd := createTest(t, c, "amd", false, true)
	if flags := c.engineFor(amd).supervisorFlags(amd); len(flags) != 0 {
		t.Fatal("an amd64 guest got the loader:", flags)
	}
	if _, err = c.create(protocol.Request{
		Name:     "amd-on-x86",
		Template: "x86",
		Kernel:   "debug",
	}); err == nil || !strings.Contains(err.Error(), "is for i386 but kernel debug is for amd64") {
		t.Fatal(err)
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
		if _, err := c.create(r); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatal(want, err)
		}
	}
}

func TestI386GuestsNeedBhyve(t *testing.T) {
	_, _, c2 := qemuController(t, "zfs")
	if _, _, err := c2.selectEngine(model.I386, ""); err == nil || !strings.Contains(err.Error(), "need bhyve") {
		t.Fatal(err)
	}
	if got := c2.capabilities().Architectures; got[model.I386] != "" {
		t.Fatal(got)
	}
	for name, vm := range map[string]model.VM{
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
		if err := validateGuest(vm); err == nil {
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
	if _, err := c.create(protocol.Request{
		Name:     "x86",
		Template: "x86",
		Kernel:   "x86-debug",
	}); err != nil {
		t.Fatal(err)
	}
	createTest(t, c, "amd", false, false)
	c.Runner = splitlockRunner{Real: r, out: "1\n"}
	if _, err := c.start("x86"); err == nil || !strings.Contains(err.Error(), "hw.splitlock_force=0") {
		t.Fatal(err)
	}
	// If the setting can't be read, the start is refused rather than
	// risking the panic.
	c.Runner = splitlockRunner{Real: r, err: errors.New("/sbin/sysctl: signal: killed")}
	if _, err := c.start("x86"); err == nil || !strings.Contains(err.Error(), "checking hw.splitlock_force") {
		t.Fatal(err)
	}
	// An amd64 guest aligns its atomics and starts as before.
	if _, err := c.start("amd"); err != nil {
		t.Fatal(err)
	}
	// A host without split-lock detection has no such sysctl.
	c.Runner = splitlockRunner{Real: r, err: errors.New("/sbin/sysctl: exit status 1: sysctl: unknown oid 'hw.splitlock_force'")}
	if _, err := c.start("x86"); err != nil {
		t.Fatal(err)
	}
}
