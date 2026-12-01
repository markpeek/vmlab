//go:build lab && linux

package controller

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"vmlab/internal/config"
	"vmlab/internal/model"
	"vmlab/internal/protocol"
	"vmlab/internal/runner"
)

// userNet runs real commands, but fakes iproute2 and swaps the tap netdev
// for user networking so the smoke test needs no root.
type userNet struct {
	real *runner.Real
	// netdev replaces the tap netdev; the default is plain user networking.
	netdev string
}

func (u userNet) Run(ctx context.Context, program string, args []string, in []byte) (runner.Output, error) {
	if program == ipProgram {
		if len(args) > 0 && args[0] == "-j" {
			return runner.Output{Stdout: []byte("[]")}, nil
		}
		return runner.Output{}, nil
	}
	out := append([]string{}, args...)
	for i := range out {
		if strings.HasPrefix(out[i], "tap,id=net0") {
			out[i] = "user,id=net0"
			if u.netdev != "" {
				out[i] = u.netdev
			}
		}
	}
	return u.real.Run(ctx, program, out, in)
}

// TestNativeQEMULinuxPanic boots a real Linux kernel under KVM through the
// controller, console broker and supervisor, lets it panic for lack of a
// root file system, and collects its memory with QMP. It needs read access
// to a bzImage and /dev/kvm, but not root: iproute2 is faked and the tap is
// replaced by QEMU user networking.
//
//	VMLAB_QEMU_KERNEL=/boot/vmlinuz-$(uname -r) make test-qemu-smoke
func TestNativeQEMULinuxPanic(t *testing.T) {
	kernelPath := os.Getenv("VMLAB_QEMU_KERNEL")
	if kernelPath == "" {
		t.Skip("set VMLAB_QEMU_KERNEL to a readable bzImage")
	}
	if f, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0); err != nil {
		t.Skip("/dev/kvm is not accessible:", err)
	} else {
		_ = f.Close()
	}
	dir := t.TempDir()
	helpers := filepath.Join(dir, "libexec")
	build := exec.Command("go", "build", "-o", helpers+"/", "../../cmd/vmlab-supervise", "../../cmd/vmlab-console")
	if b, err := build.CombinedOutput(); err != nil {
		t.Fatal(string(b), err)
	}
	cfg := config.Default()
	cfg.Hypervisor = config.QEMU
	cfg.HelperRoot = helpers
	cfg.SocketPath = filepath.Join(dir, "run/control.sock")
	cfg.StateRoot = filepath.Join(dir, "state")
	cfg.StorageBackend = config.StorageFile
	cfg.DumpSize = "16M"
	cfg.DefaultMemory = "512M"
	cfg.AllowedImportRoots = []string{dir}
	c, err := New(cfg, userNet{real: &runner.Real{}})
	if err != nil {
		t.Fatal(err)
	}
	if err = c.initFileStorage(); err != nil {
		t.Fatal(err)
	}
	writeTest(t, filepath.Join(dir, "disk.raw"), strings.Repeat("\x00", 1<<20))
	if _, err = c.importTemplate(protocol.Request{
		Name:       "debian",
		Source:     filepath.Join(dir, "disk.raw"),
		GuestOS:    model.Linux,
		RootDevice: "/dev/vda1",
	}); err != nil {
		t.Fatal(err)
	}
	kernel, err := os.ReadFile(kernelPath)
	if err != nil {
		t.Fatal(err)
	}
	writeTest(t, filepath.Join(dir, "k/bzImage"), string(kernel))
	writeTest(t, filepath.Join(dir, "k/vmlinux"), "not a real vmlinux")
	if _, err = c.registerKernel(protocol.Request{
		Name:    "deb",
		Source:  filepath.Join(dir, "k"),
		Kind:    model.KernelKindBundle,
		GuestOS: model.Linux,
	}); err != nil {
		t.Fatal(err)
	}
	// panic=0 keeps the panicked kernel running so its memory can be dumped.
	response := c.Handle(context.Background(), protocol.Request{
		Version:    protocol.Version,
		Operation:  protocol.RunStart,
		Name:       "smoke",
		Template:   "debian",
		Kernel:     "deb",
		KernelArgs: "panic=0",
	})
	if !response.OK {
		b, _ := os.ReadFile(filepath.Join(c.runtime("smoke"), "hypervisor.log"))
		t.Fatal(response.Message, string(b))
	}
	serial := filepath.Join(c.runtime("smoke"), "serial.log")
	deadline := time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) {
		if b, _ := os.ReadFile(serial); strings.Contains(string(b), "Kernel panic") {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	data, _ := os.ReadFile(serial)
	if !strings.Contains(string(data), "Kernel panic") {
		h, _ := os.ReadFile(filepath.Join(c.runtime("smoke"), "hypervisor.log"))
		t.Fatalf("no panic on serial:\n%s\nhypervisor:\n%s", tailText(string(data)), h)
	}
	t.Log("serial tail:\n" + tailText(string(data)))
	vm, err := c.status("smoke")
	if err != nil || vm.Phase != model.Running {
		t.Fatal("panicked guest is not running", vm.Phase, err)
	}
	t.Logf("status phase=%s guest_state=%q", vm.Phase, vm.GuestState)
	out, err := c.collect("smoke")
	if err != nil {
		matches, _ := filepath.Glob(filepath.Join(c.Config.ArtifactRoot, "smoke-*", guestMemoryCore))
		for _, m := range matches {
			b, _ := os.ReadFile(m)
			n := min(len(b), 32)
			t.Logf("%s: %d bytes, head %q", m, len(b), b[:n])
		}
		t.Fatal(err)
	}
	if err = verifyKdumpCore(filepath.Join(out, guestMemoryCore)); err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(filepath.Join(out, guestMemoryCore))
	t.Logf("collected %s (%d bytes)", out, info.Size())
	vm, _ = c.load("smoke")
	t.Logf("after collect: phase=%s exit=%v reason=%s", vm.Phase, vm.ExitStatus, vm.ExitReason)
	// "panic" when the guest kernel loaded a pvpanic driver, else "forced".
	if vm.Phase != model.Collected || (vm.ExitReason != model.ExitForced && vm.ExitReason != model.ExitPanic) {
		t.Fatal("unexpected final state")
	}
	if err = c.destroy("smoke", false); err != nil {
		t.Fatal(err)
	}
}

func tailText(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > 8 {
		lines = lines[len(lines)-8:]
	}
	return strings.Join(lines, "\n")
}

// TestNativeQEMUFreeBSDGuest runs a FreeBSD guest on QEMU without root, as
// TestNativeQEMULinuxPanic does: QEMU user networking on the lab subnet
// replaces the tap and forwards a local port to the guest's SSH. The template
// must contain the vmlab rc.d hook (guest/freebsd/README.md). It verifies:
//
//   - seed provisioning and the marked provisioning reboot: the payload
//     kernel is installed and QEMU restarted once, with the console log
//     continuing across both boots, while the VM stays running;
//
//   - a later start installs nothing and needs no reboot;
//
//   - a panic dump to vtbd1 ends the VM (the reboot is unmarked) and is
//     collected without savecore.
//
//     VMLAB_QEMU_FREEBSD_IMAGE=/path/freebsd-seed.raw \
//     VMLAB_QEMU_FREEBSD_KERNEL=/path/dir-with-kernel-and-kernel.debug \
//     make test-qemu-freebsd
func TestNativeQEMUFreeBSDGuest(t *testing.T) {
	image, symbols := os.Getenv("VMLAB_QEMU_FREEBSD_IMAGE"), os.Getenv("VMLAB_QEMU_FREEBSD_KERNEL")
	if image == "" || symbols == "" {
		t.Skip("set VMLAB_QEMU_FREEBSD_IMAGE and VMLAB_QEMU_FREEBSD_KERNEL")
	}
	if f, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0); err != nil {
		t.Skip("/dev/kvm is not accessible:", err)
	} else {
		_ = f.Close()
	}
	dir := t.TempDir()
	helpers := filepath.Join(dir, "libexec")
	build := exec.Command("go", "build", "-o", helpers+"/", "../../cmd/vmlab-supervise", "../../cmd/vmlab-console")
	if b, err := build.CombinedOutput(); err != nil {
		t.Fatal(string(b), err)
	}
	key := filepath.Join(dir, "id_ed25519")
	if b, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", key).CombinedOutput(); err != nil {
		t.Fatal(string(b), err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	cfg := config.Default()
	cfg.Hypervisor = config.QEMU
	cfg.HelperRoot = helpers
	cfg.SocketPath = filepath.Join(dir, "run/control.sock")
	cfg.StateRoot = filepath.Join(dir, "state")
	cfg.StorageBackend = config.StorageFile
	cfg.DumpSize = "1G"
	cfg.SSHAuthorizedKeys = key + ".pub"
	cfg.AllowedImportRoots = []string{filepath.Dir(image), symbols}
	netdev := fmt.Sprintf("user,id=net0,net=10.231.0.0/24,host=10.231.0.1,hostfwd=tcp:127.0.0.1:%d-10.231.0.10:22", port)
	c, err := New(cfg, userNet{real: &runner.Real{}, netdev: netdev})
	if err != nil {
		t.Fatal(err)
	}
	if err = c.initFileStorage(); err != nil {
		t.Fatal(err)
	}
	if _, err = c.importTemplate(protocol.Request{Name: "bsd", Source: image}); err != nil {
		t.Fatal(err)
	}
	if _, err = c.registerKernel(protocol.Request{
		Name:   "generic",
		Source: symbols,
		Kind:   model.KernelKindBundle,
	}); err != nil {
		t.Fatal(err)
	}
	ssh := func(args ...string) ([]byte, error) {
		base := []string{"-q", "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=no", "-o", "UserKnownHostsFile=/dev/null", "-o", "ConnectTimeout=5", "-i", key, "-p", fmt.Sprint(port), "root@127.0.0.1"}
		return exec.Command("ssh", append(base, args...)...).CombinedOutput()
	}
	waitSSH := func() {
		t.Helper()
		for i := 0; i < 120; i++ {
			if _, err := ssh("/usr/bin/true"); err == nil {
				return
			}
			time.Sleep(2 * time.Second)
		}
		t.Fatal("guest SSH did not become ready")
	}
	serial := func() string {
		b, _ := os.ReadFile(filepath.Join(c.runtime("bsd"), "serial.log"))
		return string(b)
	}
	if r := c.Handle(context.Background(), protocol.Request{
		Version:   protocol.Version,
		Operation: protocol.RunStart,
		Name:      "bsd",
		Template:  "bsd",
		Kernel:    "generic",
	}); !r.OK {
		t.Fatal(r.Message)
	}
	waitSSH()
	log := serial()
	if !strings.Contains(log, "vmlab: installing kernel") {
		t.Fatalf("payload kernel was not installed:\n%s", tailText(log))
	}
	if n := strings.Count(log, "FreeBSD/amd64"); n < 2 {
		t.Logf("serial shows %d kernel banners; console may be on the loader only", n)
	}
	vm, err := c.status("bsd")
	if err != nil || vm.Phase != model.Running {
		t.Fatal("VM did not survive its provisioning reboot", vm.Phase, err)
	}
	if out, err := ssh("cat", "/boot/kernel/.vmlab-manifest"); err != nil || strings.TrimSpace(string(out)) != vm.PayloadManifest {
		t.Fatal("installed manifest", string(out), err)
	}
	t.Log("provisioning reboot continued the VM; stopping and starting again")
	if _, err = c.stop("bsd", false); err != nil {
		t.Fatal(err)
	}
	if vm, _ = c.load("bsd"); vm.PayloadInstalled != vm.PayloadManifest {
		t.Fatal("provisioning reboot was not recorded", vm.ExitReason)
	}
	before := len(serial())
	if _, err = c.start("bsd"); err != nil {
		t.Fatal(err)
	}
	waitSSH()
	if strings.Contains(serial()[before:], "vmlab: installing kernel") {
		t.Fatal("reinstalled an installed kernel")
	}
	t.Log("second start needed no reboot; panicking the guest")
	_, _ = ssh("/sbin/sysctl", "debug.debugger_on_panic=0")
	_, _ = ssh("/bin/sync")
	_, _ = ssh("/sbin/sysctl", "debug.kdb.panic=1")
	for i := 0; i < 180; i++ {
		if vm, err = c.status("bsd"); err == nil && vm.Phase == model.Stopped {
			break
		}
		time.Sleep(time.Second)
	}
	if vm.Phase != model.Stopped || vm.ExitReason != model.ExitReboot {
		t.Fatalf("panic reboot did not end the VM: phase=%s reason=%s\n%s", vm.Phase, vm.ExitReason, tailText(serial()))
	}
	out, err := c.collect("bsd")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"vmcore.0", "info.0"} {
		if _, err := os.Stat(filepath.Join(out, f)); err != nil {
			t.Fatal(err)
		}
	}
	info, _ := os.ReadFile(filepath.Join(out, "info.0"))
	t.Logf("collected %s:\n%s", out, info)
	// Keep the core for analysis elsewhere, such as kgdb on a FreeBSD host.
	if keep := os.Getenv("VMLAB_QEMU_KEEP_CORE"); keep != "" {
		if err = copyFile(filepath.Join(out, "vmcore.0"), keep); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = c.analyze("bsd", nil); err == nil {
		t.Log("kgdb is installed; analysis ran")
	} else if !strings.Contains(err.Error(), "offline analysis") {
		t.Fatal(err)
	}
	if err = c.destroy("bsd", false); err != nil {
		t.Fatal(err)
	}
}
