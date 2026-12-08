package controller

import (
	"context"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"testing"

	"vmlab/internal/config"
	"vmlab/internal/model"
	"vmlab/internal/peer"
	"vmlab/internal/protocol"
	"vmlab/internal/runner"
)

// outboundHost is a test controller offering slirp to uid 1001.
func outboundHost(t *testing.T) (string, *Controller) {
	t.Helper()
	dir, _, c := testController(t)
	seed(t, c, dir)
	c.Config.Outbound = config.OutboundSlirp
	allow, err := peer.ParseAllow([]string{"uid:1001"})
	if err != nil {
		t.Fatal(err)
	}
	c.outboundAllow = allow
	return dir, c
}

// as sends r as the user with uid.
func as(c *Controller, uid uint32, r protocol.Request) protocol.Response {
	r.Version = protocol.Version
	return c.Handle(peer.NewContext(context.Background(), peer.Identity{
		UID:  uid,
		GIDs: []uint32{uid},
	}), r)
}

func createRequest(name, network string) protocol.Request {
	r := request(protocol.VMCreate, name)
	r.Template, r.Kernel, r.Disposable, r.Network = "base", "debug", true, network
	return r
}

func TestOutboundNeedsTheHostAndTheCaller(t *testing.T) {
	_, c := outboundHost(t)
	if got := as(c, 1002, createRequest("nope", model.NetworkOutbound)); got.OK || !strings.Contains(got.Message, "outbound network is not allowed for user uid 1002 (outbound_allow)") {
		t.Fatalf("%+v", got)
	}
	if got := as(c, 1001, createRequest("bad", "internet")); got.OK || !strings.Contains(got.Message, "network must be lab or outbound") {
		t.Fatalf("%+v", got)
	}
	// Root is always allowed; uid 1001 is listed.
	for uid, name := range map[uint32]string{0: "root-vm", 1001: "user-vm"} {
		if got := as(c, uid, createRequest(name, model.NetworkOutbound)); !got.OK {
			t.Fatal(name, got.Message)
		}
		if vm, err := c.load(name); err != nil || vm.Network != model.NetworkOutbound {
			t.Fatal(name, vm.Network, err)
		}
	}
	// A lab VM needs no permission.
	if got := as(c, 1002, createRequest("lab-vm", "")); !got.OK {
		t.Fatal(got.Message)
	}
	c.Config.Outbound = config.OutboundNone
	if got := as(c, 1001, createRequest("off", model.NetworkOutbound)); got.OK || !strings.Contains(got.Message, `outbound = "none"`) {
		t.Fatalf("%+v", got)
	}
}

func TestOutboundVMGuestAndHypervisorSettings(t *testing.T) {
	_, c := outboundHost(t)
	if got := as(c, 1001, createRequest("out", model.NetworkOutbound)); !got.OK {
		t.Fatal(got.Message)
	}
	vm, err := c.load("out")
	if err != nil {
		t.Fatal(err)
	}
	args, err := (&bhyveEngine{c}).args(vm)
	if err != nil || !strings.Contains(strings.Join(args, " "), "-s 4:1,virtio-net,slirp,open,mac=02:76:6d:01:00:00") {
		t.Fatal(args, err)
	}
	if rc := c.freebsdRCConf(vm); !strings.Contains(rc, `ifconfig_vtnet1="SYNCDHCP"`) {
		t.Fatal(rc)
	}
	if cfg := c.networkConfig(vm, "24"); !strings.Contains(cfg, "outbound:\n    match:\n      macaddress: \"02:76:6d:01:00:00\"\n    dhcp4: true") {
		t.Fatal(cfg)
	}
	lab := vm
	lab.Network = ""
	if args, _ = (&bhyveEngine{c}).args(lab); strings.Contains(strings.Join(args, " "), "slirp") || strings.Contains(c.freebsdRCConf(lab), "vtnet1") || strings.Contains(c.networkConfig(lab, "24"), "outbound") {
		t.Fatal("a lab VM got the outbound NIC")
	}
	// Proxy: outbound sessions never get the variables; package managers
	// follow outbound_package_proxy.
	c.Config.GuestProxy = "http://10.231.0.1:3128"
	if c.proxySetEnv(vm) != "" || c.packageProxy(vm) != "http://10.231.0.1:3128" || c.proxySetEnv(lab) == "" {
		t.Fatal(c.proxySetEnv(vm), c.packageProxy(vm))
	}
	c.Config.OutboundPackageProxy = false
	if c.packageProxy(vm) != "" || c.aptHTTP(vm) || c.packageProxy(lab) == "" {
		t.Fatal("outbound_package_proxy = false still proxies packages")
	}
}

// A VM keeps outbound access only while its owner may have it: a start is
// refused once the owner is removed from outbound_allow, until vm set
// moves the VM to the lab network.
func TestStartRechecksTheOwner(t *testing.T) {
	_, c := outboundHost(t)
	if got := as(c, 1001, createRequest("out", model.NetworkOutbound)); !got.OK {
		t.Fatal(got.Message)
	}
	c.outboundAllow, _ = peer.ParseAllow(nil)
	if _, err := c.start("out"); err == nil || !strings.Contains(err.Error(), "vm set out --network lab") {
		t.Fatal(err)
	}
	set := request(protocol.VMSet, "out")
	set.Network = model.NetworkLab
	if got := as(c, 1002, set); !got.OK {
		t.Fatal(got.Message)
	}
	if _, err := c.start("out"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.stop("out", true); err != nil {
		t.Fatal(err)
	}
	// Asking for outbound again is checked against the caller.
	set.Network = model.NetworkOutbound
	if got := as(c, 1001, set); got.OK || !strings.Contains(got.Message, "not allowed") {
		t.Fatalf("%+v", got)
	}
}

func TestNetworkCapabilities(t *testing.T) {
	_, c := outboundHost(t)
	c.ctx = peer.NewContext(context.Background(), peer.Identity{UID: 1001})
	if got := c.networkCapabilities(); !got.Outbound.Allowed || len(got.Modes) != 2 || got.Outbound.Mode != config.OutboundSlirp {
		t.Fatalf("%+v", got)
	}
	c.ctx = peer.NewContext(context.Background(), peer.Identity{UID: 1002})
	if got := c.networkCapabilities(); got.Outbound.Allowed {
		t.Fatalf("%+v", got)
	}
	c.Config.Outbound = config.OutboundNone
	if got := c.networkCapabilities(); len(got.Modes) != 1 || got.Outbound.Allowed {
		t.Fatalf("%+v", got)
	}
}

// i386 guests run on bhyve like amd64 ones, booted by bhyveload, so slirp
// serves them too.
func TestI386GuestsCanHaveOutbound(t *testing.T) {
	dir, _, c := testController(t)
	seedI386(t, c, dir)
	c.Config.Outbound = config.OutboundSlirp
	r := request(protocol.VMCreate, "x86-out")
	r.Template, r.Kernel, r.Disposable, r.Network = "x86", "x86-debug", true, model.NetworkOutbound
	if got := as(c, 0, r); !got.OK {
		t.Fatal(got.Message)
	}
	vm, err := c.load("x86-out")
	if err != nil || vm.Arch() != model.I386 {
		t.Fatal(vm.Arch(), err)
	}
	args, err := (&bhyveEngine{c}).args(vm)
	if err != nil || !strings.Contains(strings.Join(args, " "), "-s 4:1,virtio-net,slirp,open,mac=") {
		t.Fatal(args, err)
	}
}

// bridgeHost is outboundHost in bridge mode on bridge1.
func bridgeHost(t *testing.T) (string, *Controller) {
	t.Helper()
	dir, c := outboundHost(t)
	c.Config.Outbound = config.OutboundBridge
	c.Config.OutboundBridge = "bridge1"
	return dir, c
}

func TestOutboundTapName(t *testing.T) {
	for tap, want := range map[string]string{"tap0": "tap16384", "tap7": "tap16391", "vmnet1": "", "": ""} {
		if got := outboundTap(model.VM{Tap: tap}); got != want {
			t.Errorf("%s: %q, want %q", tap, got, want)
		}
	}
}

func TestBridgeModeHypervisorArguments(t *testing.T) {
	_, c := bridgeHost(t)
	if got := as(c, 1001, createRequest("out", model.NetworkOutbound)); !got.OK {
		t.Fatal(got.Message)
	}
	vm, err := c.load("out")
	if err != nil {
		t.Fatal(err)
	}
	args, err := c.engineFor(vm).args(vm)
	joined := strings.Join(args, " ")
	if err != nil || !strings.Contains(joined, "-s 4:1,virtio-net,"+outboundTap(vm)+",mac=02:76:6d:01:00:00") || strings.Contains(joined, "slirp") {
		t.Fatal(args, err)
	}
	// Guests are configured as for slirp: DHCP on the second NIC.
	if rc := c.freebsdRCConf(vm); !strings.Contains(rc, `ifconfig_vtnet1="SYNCDHCP"`) {
		t.Fatal(rc)
	}
	lab := vm
	lab.Network = ""
	if args, _ = c.engineFor(lab).args(lab); strings.Contains(strings.Join(args, " "), "4:1,") {
		t.Fatal("a lab VM got the outbound NIC", args)
	}
}

// Bridge mode serves emulated guests, which slirp can't: QEMU gets a
// second tap at PCI address 0x9.
func TestBridgeModeServesEmulatedGuests(t *testing.T) {
	dir, _, c := emulatedController(t)
	seedARM64(t, c, dir)
	r := request(protocol.VMCreate, "arm-out")
	r.Template, r.Kernel, r.Disposable, r.Network = "arm", "arm-debug", true, model.NetworkOutbound
	c.Config.Outbound = config.OutboundSlirp
	if got := as(c, 0, r); got.OK || !strings.Contains(got.Message, "emulated guests can't have it") {
		t.Fatalf("%+v", got)
	}
	c.Config.Outbound, c.Config.OutboundBridge = config.OutboundBridge, "bridge1"
	if got := as(c, 0, r); !got.OK {
		t.Fatal(got.Message)
	}
	vm, err := c.load("arm-out")
	if err != nil || !vm.Emulated {
		t.Fatal(vm.Emulated, err)
	}
	args, err := c.engineFor(vm).args(vm)
	joined := strings.Join(args, " ")
	if err != nil || !strings.Contains(joined, "-netdev tap,id=net1,ifname="+outboundTap(vm)+",script=no,downscript=no -device virtio-net-pci,netdev=net1,bus=pcie.0,addr=0x9,mac="+outboundMAC(vm)+",romfile=") {
		t.Fatal(args, err)
	}
}

func TestBridgeModeQEMUArguments(t *testing.T) {
	dir, _, c := qemuController(t, "zfs")
	seedLinux(t, c, dir)
	c.Config.Outbound, c.Config.OutboundBridge = config.OutboundBridge, "bridge1"
	r := request(protocol.VMCreate, "lin-out")
	r.Template, r.Kernel, r.Disposable, r.Network = "debian", "linux-debug", true, model.NetworkOutbound
	if got := as(c, 0, r); !got.OK {
		t.Fatal(got.Message)
	}
	vm, err := c.load("lin-out")
	if err != nil {
		t.Fatal(err)
	}
	args, err := c.engineFor(vm).args(vm)
	joined := strings.Join(args, " ")
	if err != nil || !strings.Contains(joined, "-netdev tap,id=net1,ifname=tap16384,script=no,downscript=no -device virtio-net-pci,netdev=net1,bus=pcie.0,addr=0x9,mac=02:76:6d:01:00:00") || strings.Contains(joined, "romfile") {
		t.Fatal(args, err)
	}
	if cfg := c.networkConfig(vm, "24"); !strings.Contains(cfg, "macaddress: \"02:76:6d:01:00:00\"\n    dhcp4: true") {
		t.Fatal(cfg)
	}
}

// The outbound tap is created on the administrator's bridge, released at
// destroy, and refused without the bridge: vmlab never creates it, and a
// failed start removes the lab tap it made.
func TestBridgeModeTaps(t *testing.T) {
	_, c := bridgeHost(t)
	if got := as(c, 1001, createRequest("out", model.NetworkOutbound)); !got.OK {
		t.Fatal(got.Message)
	}
	vm, err := c.load("out")
	if err != nil {
		t.Fatal(err)
	}
	tap := outboundTap(vm)
	c.Config.DryRun = false

	missing := &hostNetwork{interfaces: []string{"bridge99"}}
	c.Runner = missing
	if _, err = c.attachNetwork(vm); err == nil || !strings.Contains(err.Error(), "outbound bridge bridge1 doesn't exist") {
		t.Fatal(err)
	}
	if !slices.Contains(missing.calls, vm.Tap+" destroy") || slices.Contains(missing.calls, "bridge create name bridge1") || slices.Contains(missing.calls, tap+" create") {
		t.Fatal("missing bridge:", missing.calls)
	}

	h := &hostNetwork{interfaces: []string{"bridge99", "bridge1"}}
	c.Runner = h
	created, err := c.attachNetwork(vm)
	if err != nil || !slices.Equal(created, []string{vm.Tap, tap}) {
		t.Fatal(created, err)
	}
	for _, call := range []string{tap + " create", tap + " description vmlab:out", "bridge1 addm " + tap + " up", tap + " up"} {
		if !slices.Contains(h.calls, call) {
			t.Fatal(call, h.calls)
		}
	}
	// Another tool's interface by that name is left alone.
	foreign := &hostNetwork{interfaces: []string{"bridge99", "bridge1", tap}, descriptions: map[string]string{tap: "other"}}
	c.Runner = foreign
	if _, err = c.attachNetwork(vm); err == nil || !strings.Contains(err.Error(), tap+" exists and is not owned by VM out") {
		t.Fatal(err)
	}

	owned := &hostNetwork{interfaces: []string{"bridge99", "bridge1", vm.Tap, tap}, descriptions: map[string]string{vm.Tap: "vmlab:out", tap: "vmlab:out"}}
	c.Runner = owned
	if err = c.destroy("out", false); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(owned.calls, vm.Tap+" destroy") || !slices.Contains(owned.calls, tap+" destroy") {
		t.Fatal("destroy:", owned.calls)
	}
}

// A VM that no longer uses its bridge-mode tap gives it up: vm set
// --network lab releases it at once, and a start after the host switched to
// slirp releases it too.
func TestBridgeModeReleasesUnusedTaps(t *testing.T) {
	_, c := bridgeHost(t)
	if got := as(c, 1001, createRequest("out", model.NetworkOutbound)); !got.OK {
		t.Fatal(got.Message)
	}
	vm, err := c.load("out")
	if err != nil {
		t.Fatal(err)
	}
	tap := outboundTap(vm)
	c.Config.DryRun = false
	h := &hostNetwork{interfaces: []string{"bridge99", "bridge1", vm.Tap, tap}, descriptions: map[string]string{vm.Tap: "vmlab:out", tap: "vmlab:out"}}
	c.Runner = h
	set := request(protocol.VMSet, "out")
	set.Network = model.NetworkLab
	if got := as(c, 1001, set); !got.OK {
		t.Fatal(got.Message)
	}
	if !slices.Contains(h.calls, tap+" destroy") || slices.Contains(h.calls, vm.Tap+" destroy") {
		t.Fatal("vm set:", h.calls)
	}

	vm.Network = model.NetworkOutbound
	c.Config.Outbound = config.OutboundSlirp
	h.calls = nil
	created, err := c.attachNetwork(vm)
	if err != nil || len(created) != 0 || !slices.Contains(h.calls, tap+" destroy") || slices.Contains(h.calls, "bridge1 addm "+tap+" up") {
		t.Fatal(created, err, h.calls)
	}
}

func TestOutboundDoctorByMode(t *testing.T) {
	_, c := bridgeHost(t)
	c.Config.DryRun = false
	c.Config.OutboundHostBlocked = true
	c.Runner = &hostNetwork{}
	c.IPForwarding = func() (bool, bool) { return true, true }
	loopback := map[string]string{"linux": "lo"}[runtime.GOOS]
	if loopback == "" {
		loopback = "lo0"
	}

	c.Config.OutboundBridge = "vmlabnone1"
	if got := c.outboundCheck(); got.OK || !strings.Contains(got.Detail, "vmlabnone1 doesn't exist") {
		t.Fatalf("missing: %+v", got)
	}
	// Loopback stands in for the bridge: it exists with 127.0.0.1/8.
	c.Config.OutboundBridge = loopback
	if got := c.outboundCheck(); !got.OK || got.Warn && runtime.GOOS == "linux" {
		t.Fatalf("present: %+v", got)
	}
	c.IPForwarding = func() (bool, bool) { return false, true }
	c.Config.LabCIDR = "127.0.0.0/24"
	got := c.outboundCheck()
	if !got.OK || !got.Warn || !strings.Contains(got.Detail, "overlaps lab_cidr") || !strings.Contains(got.Detail, "forwarding is off") {
		t.Fatalf("warnings: %+v", got)
	}
	// An outbound_allow name that doesn't resolve allows nobody, which
	// host doctor says rather than vmlabd refusing to start.
	c.outboundAllow, _ = peer.ParseAllow([]string{"user:vmlab-no-such-user"})
	if got = c.outboundCheck(); !got.Warn || !strings.Contains(got.Detail, "outbound_allow names user:vmlab-no-such-user, which don't resolve") {
		t.Fatalf("unresolved: %+v", got)
	}
	// A slirp host never looks at outbound_bridge.
	c.Config.Outbound = config.OutboundSlirp
	c.Config.DryRun = true
	c.Config.OutboundBridge = "vmlabnone1"
	if got := c.outboundCheck(); !got.OK || strings.Contains(got.Detail, "vmlabnone1") {
		t.Fatalf("slirp: %+v", got)
	}
}

// A VM made before owners were recorded can't be given outbound network:
// start checks the owner, so vm set would save a VM that never starts.
func TestVMSetRefusesOutboundWithoutAnOwner(t *testing.T) {
	_, c := outboundHost(t)
	vm := createTest(t, c, "old", false, true)
	vm.Owner = nil
	if err := c.save(vm); err != nil {
		t.Fatal(err)
	}
	set := request(protocol.VMSet, "old")
	set.Network = model.NetworkOutbound
	if got := as(c, 1001, set); got.OK || !strings.Contains(got.Message, "VM old has no recorded owner") {
		t.Fatalf("%+v", got)
	}
	if after, err := c.load("old"); err != nil || after.Network != "" {
		t.Fatal("saved", after.Network, err)
	}
}

// A lab tap made for a start goes again when the outbound tap fails, as
// the start only removes taps attachNetwork returned.
func TestAttachNetworkRemovesItsTapOnFailure(t *testing.T) {
	_, c := bridgeHost(t)
	if got := as(c, 1001, createRequest("out", model.NetworkOutbound)); !got.OK {
		t.Fatal(got.Message)
	}
	vm, err := c.load("out")
	if err != nil {
		t.Fatal(err)
	}
	tap := outboundTap(vm)
	c.Config.DryRun = false
	// After a switch to slirp, the stale outbound tap can't be destroyed.
	c.Config.Outbound = config.OutboundSlirp
	h := &hostNetwork{interfaces: []string{"bridge99", "bridge1", tap}, descriptions: map[string]string{tap: "vmlab:out"}}
	c.Runner = functionRunner(func(ctx context.Context, program string, args []string, input []byte) (runner.Output, error) {
		if program == ifconfig && slices.Equal(args, []string{tap, "destroy"}) {
			return runner.Output{}, fmt.Errorf("%s busy", tap)
		}
		return h.Run(ctx, program, args, input)
	})
	created, err := c.attachNetwork(vm)
	if err == nil || created != nil || !slices.Contains(h.calls, vm.Tap+" create") || !slices.Contains(h.calls, vm.Tap+" destroy") {
		t.Fatal(created, err, h.calls)
	}
}
