package controller

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"vmlab/internal/model"
	"vmlab/internal/protocol"
)

func TestMountedGuestGetsDebugFilesOnlyOnRequest(t *testing.T) {
	dir, _, c := testController(t)
	seed(t, c, dir)
	symbols, e := c.namedKernel("debug")
	if e != nil {
		t.Fatal(e)
	}
	root := filepath.Join(dir, "guest")
	for _, p := range []string{"etc/ssh", "boot/kernel"} {
		if e := os.MkdirAll(filepath.Join(root, p), 0700); e != nil {
			t.Fatal(e)
		}
	}
	writeTest(t, filepath.Join(root, "etc/ssh/sshd_config"), "PermitRootLogin no\n")
	// A copy left by a release that installed debug files, and a debug file
	// vmlab never delivered.
	writeTest(t, filepath.Join(root, "boot/kernel/kernel.debug"), "old")
	writeTest(t, filepath.Join(root, "boot/kernel/other.ko.debug"), "theirs")
	exists := func(p string) bool { _, e := os.Stat(filepath.Join(root, p)); return e == nil }

	v := createTest(t, c, "plain", false, true)
	if e := c.configureGuest(v, symbols, root); e != nil {
		t.Fatal(e)
	}
	if !exists("boot/kernel/kernel") || exists("boot/kernel/kernel.debug") || !exists("boot/kernel/other.ko.debug") {
		t.Fatal("default start must install kernel, remove the delivered debug file, and keep others")
	}

	v, e = c.create(protocol.Request{
		Name:       "debugging",
		Template:   "base",
		Kernel:     "debug",
		Disposable: true,
		GuestDebug: true,
	})
	if e != nil || !v.GuestDebug {
		t.Fatal(v, e)
	}
	if e = c.configureGuest(v, symbols, root); e != nil {
		t.Fatal(e)
	}
	if b, e := os.ReadFile(filepath.Join(root, "boot/kernel/kernel.debug")); e != nil || string(b) != "debug" {
		t.Fatal(string(b), e)
	}
}

func TestSeedPayloadCarriesDebugFilesOnlyOnRequest(t *testing.T) {
	_, _, c := testController(t)
	files := []kernelFile{{rel: "kernel", abs: "/s/kernel"}, {rel: "kernel.debug", abs: "/s/kernel.debug"}, {rel: "modules/foo.ko", abs: "/s/foo.ko"}, {rel: "modules/foo.ko.debug", abs: "/s/foo.ko.debug"}}
	paths := func(v model.VM) string {
		out, e := c.payloadFiles(v, model.Kernel{}, files)
		if e != nil {
			t.Fatal(e)
		}
		names := []string{}
		for _, f := range out {
			names = append(names, f.Path)
		}
		return strings.Join(names, " ")
	}
	if got := paths(model.VM{}); got != "boot/kernel/kernel boot/kernel/foo.ko" {
		t.Fatal(got)
	}
	if got := paths(model.VM{GuestDebug: true}); got != "boot/kernel/kernel boot/kernel/kernel.debug boot/kernel/foo.ko boot/kernel/foo.ko.debug" {
		t.Fatal(got)
	}
}

func TestGuestDebugIsRefusedForLinuxGuests(t *testing.T) {
	dir, _, c := qemuController(t, "zfs")
	seedLinux(t, c, dir)
	_, e := c.create(protocol.Request{
		Name:       "linux",
		Template:   "debian",
		Kernel:     "linux-debug",
		Disposable: true,
		GuestDebug: true,
	})
	if e == nil || !strings.Contains(e.Error(), "only to FreeBSD guests") {
		t.Fatal(e)
	}
}
