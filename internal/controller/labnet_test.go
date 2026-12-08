package controller

import (
	"context"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"vmlab/internal/config"
	"vmlab/internal/model"
	"vmlab/internal/protocol"
	"vmlab/internal/runner"
)

func TestLabCIDRCheck(t *testing.T) {
	_, _, c := testController(t)
	for cidr, warn := range map[string]bool{
		config.DefaultLabCIDR: false,
		"192.0.2.0/24":        true,
		"10.0.0.0/16":         true, // contains slirp's 10.0.2.0/24
		"172.30.9.0/24":       false,
	} {
		c.Config.LabCIDR = cidr
		if got := c.labCIDRCheck(); !got.OK || got.Warn != warn {
			t.Errorf("%s: %+v", cidr, got)
		}
	}
}

func TestLabBridgeCheck(t *testing.T) {
	_, _, c := testController(t)
	c.Config.Bridge = "vmlabnone0"
	if got := c.labBridgeCheck(); !got.OK || got.Warn || !strings.Contains(got.Detail, "doesn't exist yet") {
		t.Fatalf("%+v", got)
	}
	// Loopback has 127.0.0.1, the gateway of 127.0.0.0/8 but not of the
	// default lab subnet.
	c.Config.Bridge = map[string]string{"linux": "lo"}[runtime.GOOS]
	if c.Config.Bridge == "" {
		c.Config.Bridge = "lo0"
	}
	c.Config.LabCIDR = "127.0.0.0/8"
	if got := c.labBridgeCheck(); !got.OK || got.Warn {
		t.Fatalf("%+v", got)
	}
	c.Config.LabCIDR = config.DefaultLabCIDR
	if got := c.labBridgeCheck(); !got.OK || !got.Warn || !strings.Contains(got.Detail, "10.231.0.1/24") {
		t.Fatalf("%+v", got)
	}
}

// A changed lab_cidr moves a stopped VM to its tap's address in the new
// subnet: status shows it, and the next start saves it.
func TestChangedLabCIDRMovesVMs(t *testing.T) {
	dir, _, c := testController(t)
	seed(t, c, dir)
	vm := createTest(t, c, "case", false, true)
	if vm.Address != "10.231.0.10" {
		t.Fatal(vm.Address)
	}
	c.Config.LabCIDR = "172.30.9.0/24"
	got, err := c.status("case")
	if err != nil || got.Address != "172.30.9.10" {
		t.Fatal(got.Address, err)
	}
	if _, err = c.start("case"); err != nil {
		t.Fatal(err)
	}
	if saved, err := c.load("case"); err != nil || saved.Address != "172.30.9.10" {
		t.Fatal(saved.Address, err)
	}
	if _, err = c.stop("case", true); err != nil {
		t.Fatal(err)
	}
	// A subnet too small for the VM's tap refuses the start rather than
	// keep an address outside it.
	c.Config.LabCIDR = "172.30.9.0/28"
	vm.Tap = "tap5"
	if err = c.save(vm); err != nil {
		t.Fatal(err)
	}
	if _, err = c.start("case"); err == nil || !strings.Contains(err.Error(), "no address in lab_cidr 172.30.9.0/28") {
		t.Fatal("started outside lab_cidr:", err)
	}
}

// A bhyve VM gets its own UEFI variable store at its first start, which is
// the only start whose supervisor may continue after an unmarked reset, and
// keeps it until destroyed. Only a Linux VM with a TPM gets that reset:
// shim's fallback loader resets only with one, FreeBSD's loader never, and
// an unused allowance would let a panic's reboot through.
func TestBhyveVMsKeepUEFIVariables(t *testing.T) {
	dir, r, c := testController(t)
	seed(t, c, dir)
	seedLinux(t, c, dir)
	createTest(t, c, "plain", false, true)
	if _, err := c.start("plain"); err != nil {
		t.Fatal(err)
	}
	if !exists(filepath.Join(c.Config.StateRoot, "nvram", "plain.fd")) || strings.Contains(commandLines(r.Records()), "--firmware-resets") {
		t.Fatal("a VM without a TPM was allowed a firmware reset")
	}
	if _, err := c.create(protocol.Request{
		Name:       "bsd",
		Template:   "base",
		Kernel:     "debug",
		Disposable: true,
		TPM:        model.TPMSwtpm,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.start("bsd"); err != nil || strings.Contains(commandLines(r.Records()), "--firmware-resets") {
		t.Fatal("a FreeBSD VM was allowed a firmware reset", err)
	}
	created, err := c.create(protocol.Request{
		Name:       "case",
		Template:   "debian",
		Kernel:     "linux-debug",
		Disposable: true,
		TPM:        model.TPMSwtpm,
	})
	if err != nil || created.TPM != model.TPMSwtpm {
		t.Fatal(created.TPM, err)
	}
	resets := func() int {
		return strings.Count(commandLines(r.Records()), "--firmware-resets 1")
	}
	if _, err := c.start("case"); err != nil {
		t.Fatal(err)
	}
	vars := filepath.Join(c.Config.StateRoot, "nvram", "case.fd")
	if !exists(vars) || resets() != 1 {
		t.Fatal(exists(vars), resets())
	}
	if _, err := c.stop("case", true); err != nil {
		t.Fatal(err)
	}
	if _, err := c.start("case"); err != nil || resets() != 1 {
		t.Fatal("a later start allowed a firmware reset", err, resets())
	}
	if _, err := c.stop("case", true); err != nil {
		t.Fatal(err)
	}
	if err := c.destroy("case", false); err != nil || exists(vars) {
		t.Fatal("the variable store outlived its VM", err)
	}
}

// A start that fails before its hypervisor runs takes back the variable
// store it made, so the next start still allows the first boot's reset.
func TestFailedStartKeepsTheFirstBootReset(t *testing.T) {
	dir, r, c := testController(t)
	seedLinux(t, c, dir)
	if _, err := c.create(protocol.Request{
		Name:       "case",
		Template:   "debian",
		Kernel:     "linux-debug",
		Disposable: true,
		TPM:        model.TPMSwtpm,
	}); err != nil {
		t.Fatal(err)
	}
	c.Runner = functionRunner(func(ctx context.Context, program string, args []string, input []byte) (runner.Output, error) {
		if program == c.helper(supervisorProgram) {
			return runner.Output{}, fmt.Errorf("supervisor failed")
		}
		return r.Run(ctx, program, args, input)
	})
	vars := filepath.Join(c.Config.StateRoot, "nvram", "case.fd")
	if _, err := c.start("case"); err == nil || exists(vars) {
		t.Fatal("kept the variable store of a failed start", err)
	}
	c.Runner = r
	if _, err := c.start("case"); err != nil || !strings.Contains(commandLines(r.Records()), "--firmware-resets 1") {
		t.Fatal("the first real boot wasn't allowed its reset", err)
	}
}
