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
	symbols, err := c.namedKernel("debug")
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(dir, "guest")
	for _, p := range []string{"etc/ssh", "boot/kernel"} {
		if err := os.MkdirAll(filepath.Join(root, p), 0700); err != nil {
			t.Fatal(err)
		}
	}
	writeTest(t, filepath.Join(root, "etc/ssh/sshd_config"), "PermitRootLogin no\n")
	// A copy left by a release that installed debug files, and a debug file
	// vmlab never delivered.
	writeTest(t, filepath.Join(root, "boot/kernel/kernel.debug"), "old")
	writeTest(t, filepath.Join(root, "boot/kernel/other.ko.debug"), "theirs")
	exists := func(p string) bool { _, err := os.Stat(filepath.Join(root, p)); return err == nil }

	vm := createTest(t, c, "plain", false, true)
	if err := c.configureGuest(vm, symbols, root); err != nil {
		t.Fatal(err)
	}
	if !exists("boot/kernel/kernel") || exists("boot/kernel/kernel.debug") || !exists("boot/kernel/other.ko.debug") {
		t.Fatal("default start must install kernel, remove the delivered debug file, and keep others")
	}

	vm, err = c.create(protocol.Request{
		Name:       "debugging",
		Template:   "base",
		Kernel:     "debug",
		Disposable: true,
		GuestDebug: true,
	})
	if err != nil || !vm.GuestDebug {
		t.Fatal(vm, err)
	}
	if err = c.configureGuest(vm, symbols, root); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(root, "boot/kernel/kernel.debug")); err != nil || string(b) != "debug" {
		t.Fatal(string(b), err)
	}
}

func TestSeedPayloadCarriesDebugFilesOnlyOnRequest(t *testing.T) {
	_, _, c := testController(t)
	files := []kernelFile{{rel: "kernel", abs: "/s/kernel"}, {rel: "kernel.debug", abs: "/s/kernel.debug"}, {rel: "modules/foo.ko", abs: "/s/foo.ko"}, {rel: "modules/foo.ko.debug", abs: "/s/foo.ko.debug"}}
	paths := func(vm model.VM) string {
		out, err := c.payloadFiles(vm, model.Kernel{}, files)
		if err != nil {
			t.Fatal(err)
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
	_, err := c.create(protocol.Request{
		Name:       "linux",
		Template:   "debian",
		Kernel:     "linux-debug",
		Disposable: true,
		GuestDebug: true,
	})
	if err == nil || !strings.Contains(err.Error(), "only to FreeBSD guests") {
		t.Fatal(err)
	}
}
