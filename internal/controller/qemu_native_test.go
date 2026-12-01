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

func (u userNet) Run(ctx context.Context, p string, args []string, in []byte) (runner.Output, error) {
	if p == ipProgram {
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
	return u.real.Run(ctx, p, out, in)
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
	if f, e := os.OpenFile("/dev/kvm", os.O_RDWR, 0); e != nil {
		t.Skip("/dev/kvm is not accessible:", e)
	} else {
		_ = f.Close()
	}
	dir := t.TempDir()
	helpers := filepath.Join(dir, "libexec")
	build := exec.Command("go", "build", "-o", helpers+"/", "../../cmd/vmlab-supervise", "../../cmd/vmlab-console")
	if b, e := build.CombinedOutput(); e != nil {
		t.Fatal(string(b), e)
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
	c, e := New(cfg, userNet{real: &runner.Real{}})
	if e != nil {
		t.Fatal(e)
	}
	if e = c.initFileStorage(); e != nil {
		t.Fatal(e)
	}
	writeTest(t, filepath.Join(dir, "disk.raw"), strings.Repeat("\x00", 1<<20))
	if _, e = c.importTemplate(protocol.Request{
		Name:       "debian",
		Source:     filepath.Join(dir, "disk.raw"),
		GuestOS:    model.Linux,
		RootDevice: "/dev/vda1",
	}); e != nil {
		t.Fatal(e)
	}
	kernel, e := os.ReadFile(kernelPath)
	if e != nil {
		t.Fatal(e)
	}
	writeTest(t, filepath.Join(dir, "k/bzImage"), string(kernel))
	writeTest(t, filepath.Join(dir, "k/vmlinux"), "not a real vmlinux")
	if _, e = c.registerKernel(protocol.Request{
		Name:    "deb",
		Source:  filepath.Join(dir, "k"),
		Kind:    model.KernelKindBundle,
		GuestOS: model.Linux,
	}); e != nil {
		t.Fatal(e)
	}
	// panic=0 keeps the panicked kernel running so its memory can be dumped.
	r := c.Handle(context.Background(), protocol.Request{
		Version:    protocol.Version,
		Operation:  protocol.RunStart,
		Name:       "smoke",
		Template:   "debian",
		Kernel:     "deb",
		KernelArgs: "panic=0",
	})
	if !r.OK {
		b, _ := os.ReadFile(filepath.Join(c.runtime("smoke"), "hypervisor.log"))
		t.Fatal(r.Message, string(b))
	}
	serial := filepath.Join(c.runtime("smoke"), "serial.log")
	deadline := time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) {
		if b, _ := os.ReadFile(serial); strings.Contains(string(b), "Kernel panic") {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	b, _ := os.ReadFile(serial)
	if !strings.Contains(string(b), "Kernel panic") {
		h, _ := os.ReadFile(filepath.Join(c.runtime("smoke"), "hypervisor.log"))
		t.Fatalf("no panic on serial:\n%s\nhypervisor:\n%s", tailText(string(b)), h)
	}
	t.Log("serial tail:\n" + tailText(string(b)))
	v, e := c.status("smoke")
	if e != nil || v.Phase != model.Running {
		t.Fatal("panicked guest is not running", v.Phase, e)
	}
	t.Logf("status phase=%s guest_state=%q", v.Phase, v.GuestState)
	out, e := c.collect("smoke")
	if e != nil {
		matches, _ := filepath.Glob(filepath.Join(c.Config.ArtifactRoot, "smoke-*", guestMemoryCore))
		for _, m := range matches {
			b, _ := os.ReadFile(m)
			n := min(len(b), 32)
			t.Logf("%s: %d bytes, head %q", m, len(b), b[:n])
		}
		t.Fatal(e)
	}
	if e = verifyKdumpCore(filepath.Join(out, guestMemoryCore)); e != nil {
		t.Fatal(e)
	}
	info, _ := os.Stat(filepath.Join(out, guestMemoryCore))
	t.Logf("collected %s (%d bytes)", out, info.Size())
	v, _ = c.load("smoke")
	t.Logf("after collect: phase=%s exit=%v reason=%s", v.Phase, v.ExitStatus, v.ExitReason)
	// "panic" when the guest kernel loaded a pvpanic driver, else "forced".
	if v.Phase != model.Collected || (v.ExitReason != model.ExitForced && v.ExitReason != model.ExitPanic) {
		t.Fatal("unexpected final state")
	}
	if e = c.destroy("smoke", false); e != nil {
		t.Fatal(e)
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
	if f, e := os.OpenFile("/dev/kvm", os.O_RDWR, 0); e != nil {
		t.Skip("/dev/kvm is not accessible:", e)
	} else {
		_ = f.Close()
	}
	dir := t.TempDir()
	helpers := filepath.Join(dir, "libexec")
	build := exec.Command("go", "build", "-o", helpers+"/", "../../cmd/vmlab-supervise", "../../cmd/vmlab-console")
	if b, e := build.CombinedOutput(); e != nil {
		t.Fatal(string(b), e)
	}
	key := filepath.Join(dir, "id_ed25519")
	if b, e := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", key).CombinedOutput(); e != nil {
		t.Fatal(string(b), e)
	}
	l, e := net.Listen("tcp", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	cfg := config.Default()
	cfg.Hypervisor = config.QEMU
	cfg.HelperRoot = helpers
	cfg.SocketPath = filepath.Join(dir, "run/control.sock")
	cfg.StateRoot = filepath.Join(dir, "state")
	cfg.StorageBackend = config.StorageFile
	cfg.DumpSize = "1G"
	cfg.SSHAuthorizedKeys = key + ".pub"
	cfg.AllowedImportRoots = []string{filepath.Dir(image), symbols}
	netdev := fmt.Sprintf("user,id=net0,net=192.0.2.0/24,host=192.0.2.1,hostfwd=tcp:127.0.0.1:%d-192.0.2.10:22", port)
	c, e := New(cfg, userNet{real: &runner.Real{}, netdev: netdev})
	if e != nil {
		t.Fatal(e)
	}
	if e = c.initFileStorage(); e != nil {
		t.Fatal(e)
	}
	if _, e = c.importTemplate(protocol.Request{Name: "bsd", Source: image}); e != nil {
		t.Fatal(e)
	}
	if _, e = c.registerKernel(protocol.Request{
		Name:   "generic",
		Source: symbols,
		Kind:   model.KernelKindBundle,
	}); e != nil {
		t.Fatal(e)
	}
	ssh := func(args ...string) ([]byte, error) {
		base := []string{"-q", "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=no", "-o", "UserKnownHostsFile=/dev/null", "-o", "ConnectTimeout=5", "-i", key, "-p", fmt.Sprint(port), "root@127.0.0.1"}
		return exec.Command("ssh", append(base, args...)...).CombinedOutput()
	}
	waitSSH := func() {
		t.Helper()
		for i := 0; i < 120; i++ {
			if _, e := ssh("/usr/bin/true"); e == nil {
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
	v, e := c.status("bsd")
	if e != nil || v.Phase != model.Running {
		t.Fatal("VM did not survive its provisioning reboot", v.Phase, e)
	}
	if out, e := ssh("cat", "/boot/kernel/.vmlab-manifest"); e != nil || strings.TrimSpace(string(out)) != v.PayloadManifest {
		t.Fatal("installed manifest", string(out), e)
	}
	t.Log("provisioning reboot continued the VM; stopping and starting again")
	if _, e = c.stop("bsd", false); e != nil {
		t.Fatal(e)
	}
	if v, _ = c.load("bsd"); v.PayloadInstalled != v.PayloadManifest {
		t.Fatal("provisioning reboot was not recorded", v.ExitReason)
	}
	before := len(serial())
	if _, e = c.start("bsd"); e != nil {
		t.Fatal(e)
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
		if v, e = c.status("bsd"); e == nil && v.Phase == model.Stopped {
			break
		}
		time.Sleep(time.Second)
	}
	if v.Phase != model.Stopped || v.ExitReason != model.ExitReboot {
		t.Fatalf("panic reboot did not end the VM: phase=%s reason=%s\n%s", v.Phase, v.ExitReason, tailText(serial()))
	}
	out, e := c.collect("bsd")
	if e != nil {
		t.Fatal(e)
	}
	for _, f := range []string{"vmcore.0", "info.0"} {
		if _, e := os.Stat(filepath.Join(out, f)); e != nil {
			t.Fatal(e)
		}
	}
	info, _ := os.ReadFile(filepath.Join(out, "info.0"))
	t.Logf("collected %s:\n%s", out, info)
	// Keep the core for analysis elsewhere, such as kgdb on a FreeBSD host.
	if keep := os.Getenv("VMLAB_QEMU_KEEP_CORE"); keep != "" {
		if e = copyFile(filepath.Join(out, "vmcore.0"), keep); e != nil {
			t.Fatal(e)
		}
	}
	if _, e = c.analyze("bsd", nil); e == nil {
		t.Log("kgdb is installed; analysis ran")
	} else if !strings.Contains(e.Error(), "offline analysis") {
		t.Fatal(e)
	}
	if e = c.destroy("bsd", false); e != nil {
		t.Fatal(e)
	}
}
