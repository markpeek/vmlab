package controller

import (
	"runtime"
	"strings"
	"testing"

	"vmlab/internal/config"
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
