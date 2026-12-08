package controller

import (
	"context"
	"strings"
	"testing"

	"vmlab/internal/config"
	"vmlab/internal/model"
	"vmlab/internal/peer"
	"vmlab/internal/protocol"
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

// An outbound_allow name that doesn't resolve allows nobody, which host
// doctor says rather than vmlabd refusing to start.
func TestOutboundDoctorWarnsOfUnresolvedNames(t *testing.T) {
	_, c := outboundHost(t)
	c.outboundAllow, _ = peer.ParseAllow([]string{"user:vmlab-no-such-user"})
	if got := c.outboundCheck(); !got.Warn || !strings.Contains(got.Detail, "outbound_allow names user:vmlab-no-such-user, which don't resolve") {
		t.Fatalf("%+v", got)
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
