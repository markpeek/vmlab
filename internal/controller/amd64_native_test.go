//go:build lab && freebsd

package controller

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"vmlab/internal/config"
	"vmlab/internal/model"
	"vmlab/internal/protocol"
	"vmlab/internal/runner"
	"vmlab/internal/store"
)

// TestNativeEmulatedAMD64 boots a FreeBSD/amd64 image under QEMU's emulation
// through the controller, supervisor and console broker, logs in on the
// console, and reads and writes the VM's 9P share, which QEMU's 9P server
// serves. Like the arm64 test, it needs no root: the guest isn't
// provisioned, and it uses QEMU's user network.
//
//	VMLAB_AMD64_IMAGE=/path/FreeBSD-amd64-ufs.raw make test-amd64-emulated
//
// With VMLAB_EMULATED_9P=passthrough, run as root with a QEMU that has the
// FreeBSD fix, the share uses passthrough, and the test also checks that a
// guest chown and symlink reach the host files.
func TestNativeEmulatedAMD64(t *testing.T) {
	image := os.Getenv("VMLAB_AMD64_IMAGE")
	if image == "" {
		t.Skip("set VMLAB_AMD64_IMAGE to a FreeBSD/amd64 raw image whose root logs in without a password")
	}
	passthrough := os.Getenv("VMLAB_EMULATED_9P") == config.Passthrough
	if passthrough && os.Geteuid() != 0 {
		t.Skip("VMLAB_EMULATED_9P=passthrough needs root: QEMU sets the guest's owners on host files")
	}
	// UNIX socket paths are short; t.TempDir can exceed the limit.
	dir, err := os.MkdirTemp("/tmp", "vmlab-amd64-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	helpers := filepath.Join(dir, "libexec")
	if b, err := exec.Command("go", "build", "-o", helpers+"/", "../../cmd/vmlab-supervise", "../../cmd/vmlab-console").CombinedOutput(); err != nil {
		t.Fatal(string(b), err)
	}
	cfg := config.Default()
	cfg.Hypervisor, cfg.AllowEmulation = config.Bhyve, true
	cfg.HelperRoot, cfg.StateRoot = helpers, filepath.Join(dir, "state")
	cfg.SocketPath, cfg.StorageBackend = filepath.Join(dir, "run/c.sock"), "file"
	cfg.DumpSize, cfg.AllowedImportRoots = "64M", []string{dir, filepath.Dir(image)}
	cfg.Normalize()
	if passthrough {
		cfg.Emulated9P = config.Passthrough
	}
	if err = cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	c, err := New(cfg, userNetBSD{&runner.Real{}})
	if err != nil {
		t.Fatal(err)
	}
	if err = c.initFileStorage(); err != nil {
		t.Fatal(err)
	}
	if _, err = c.importTemplate(protocol.Request{Name: "amd", Source: image}); err != nil {
		t.Fatal(err)
	}
	if _, err = registerKernel(c, t, dir, "amd-debug", machineAMD64, machineAMD64); err != nil {
		t.Fatal(err)
	}
	vm, err := c.create(protocol.Request{
		Name:       "emu",
		Template:   "amd",
		Kernel:     "amd-debug",
		Disposable: true,
		Hypervisor: config.QEMU,
		Share9P:    true,
		// The test logs in on the console.
		NoSSHKey: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if vm.Hypervisor() != config.QEMU || !vm.Emulated {
		t.Fatalf("%+v", vm)
	}
	vm.ProvisionMode = model.ProvisionSeed
	if err = store.Write(c.path("vms", "emu"), vm); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(c.share("emu"), "from-host"), []byte("host wrote this\n"), 0644); err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	if _, err = c.start("emu"); err != nil {
		log, _ := os.ReadFile(filepath.Join(c.runtime("emu"), "hypervisor.log"))
		t.Fatal(err, string(log))
	}
	defer func() {
		if vm, err := c.status("emu"); err == nil && vm.Phase == model.Running {
			_, _ = c.stop("emu", true)
		}
	}()
	serial := filepath.Join(c.runtime("emu"), "serial.log")
	// await waits for text to appear in the serial log after offset.
	await := func(text string, offset int, limit time.Duration) int {
		t.Helper()
		deadline := time.Now().Add(limit)
		for {
			log, _ := os.ReadFile(serial)
			if i := strings.Index(string(log[min(offset, len(log)):]), text); i >= 0 {
				return offset + i + len(text)
			}
			if vm, err := c.status("emu"); err != nil || vm.Phase != model.Running {
				hypervisor, _ := os.ReadFile(filepath.Join(c.runtime("emu"), "hypervisor.log"))
				t.Fatal(vm.Phase, vm.ExitReason, err, string(hypervisor))
			}
			if time.Now().After(deadline) {
				t.Fatalf("no %q in the serial log:\n%s", text, log[max(0, len(log)-800):])
			}
			time.Sleep(time.Second)
		}
	}
	at := await("login:", 0, 10*time.Minute)
	t.Log("login after", time.Since(began).Round(time.Second))
	console, err := net.Dial("unix", filepath.Join(c.runtime("emu"), "console.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = console.Close() }()
	send := func(line string) {
		t.Helper()
		if _, err := console.Write([]byte(line + "\r")); err != nil {
			t.Fatal(err)
		}
	}
	send("root")
	at = await("# ", at, time.Minute)
	// The markers are split so the echoed command lines don't match them.
	command := "mount -t p9fs labshare /mnt && cat /mnt/from-host && echo guest wrote this > /mnt/from-guest && chmod 640 /mnt/from-guest && stat -f %Lp /mnt/from-guest"
	if passthrough {
		command += " && chown 123:45 /mnt/from-guest && ln -s from-guest /mnt/link"
	}
	send(command + " && echo 9P-''OK")
	at = await("host wrote this", at, 2*time.Minute)
	// After the echoed command line, so its "chmod 640" doesn't match.
	at = await("640", at, 2*time.Minute)
	await("9P-OK", at, 2*time.Minute)
	share := c.share("emu")
	if b, err := os.ReadFile(filepath.Join(share, "from-guest")); err != nil || string(b) != "guest wrote this\n" {
		t.Fatal(string(b), err)
	}
	if passthrough {
		info, err := os.Stat(filepath.Join(share, "from-guest"))
		if err != nil {
			t.Fatal(err)
		}
		if st := info.Sys().(*syscall.Stat_t); st.Uid != 123 || st.Gid != 45 || info.Mode().Perm() != 0640 {
			t.Fatalf("host file %d:%d %v, not 123:45 -rw-r-----", st.Uid, st.Gid, info.Mode())
		}
		if target, err := os.Readlink(filepath.Join(share, "link")); err != nil || target != "from-guest" {
			t.Fatal("symlink:", target, err)
		}
	}
	send("umount /mnt")
	began = time.Now()
	_, err = c.stop("emu", false)
	t.Log("vm stop:", err)
	for vm, err = c.status("emu"); vm.Phase == model.Running && time.Since(began) < 2*time.Minute; vm, err = c.status("emu") {
		time.Sleep(time.Second)
	}
	t.Log("stopped after", time.Since(began).Round(time.Second), vm.ExitReason)
	if err != nil || vm.ExitReason != model.ExitPoweroff {
		t.Fatal(vm.Phase, vm.ExitReason, err)
	}
	if err = c.destroy("emu", false); err != nil {
		t.Fatal(err)
	}
}
