//go:build lab && linux

package controller

import (
	"context"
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
type userNet struct{ real *runner.Real }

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
	cfg.StorageBackend = "file"
	cfg.DumpSize = "16M"
	cfg.DefaultMemory = "512M"
	cfg.AllowedImportRoots = []string{dir}
	c, e := New(cfg, userNet{&runner.Real{}})
	if e != nil {
		t.Fatal(e)
	}
	if e = c.initFileStorage(); e != nil {
		t.Fatal(e)
	}
	writeTest(t, filepath.Join(dir, "disk.raw"), strings.Repeat("\x00", 1<<20))
	if _, e = c.importTemplate(protocol.Request{Name: "debian", Source: filepath.Join(dir, "disk.raw"), GuestOS: model.Linux, RootDevice: "/dev/vda1"}); e != nil {
		t.Fatal(e)
	}
	kernel, e := os.ReadFile(kernelPath)
	if e != nil {
		t.Fatal(e)
	}
	writeTest(t, filepath.Join(dir, "k/bzImage"), string(kernel))
	writeTest(t, filepath.Join(dir, "k/vmlinux"), "not a real vmlinux")
	if _, e = c.registerSymbols(protocol.Request{Name: "deb", Source: filepath.Join(dir, "k"), Kind: "bundle", GuestOS: model.Linux}); e != nil {
		t.Fatal(e)
	}
	// panic=0 keeps the panicked kernel running so its memory can be dumped.
	r := c.Handle(context.Background(), protocol.Request{Version: protocol.Version, Operation: "run_start", Name: "smoke", Template: "debian", Symbols: "deb", KernelArgs: "panic=0"})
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
