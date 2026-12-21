//go:build lab && freebsd

package controller

import (
	"context"
	"errors"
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
	"vmlab/internal/store"
)

// userNetBSD runs real commands, but fakes ifconfig and mdconfig and swaps
// the tap netdev for user networking so the test needs no root.
type userNetBSD struct{ real *runner.Real }

func (u userNetBSD) Run(ctx context.Context, p string, args []string, in []byte) (runner.Output, error) {
	if p == ifconfig && len(args) == 1 && args[0] != "-l" {
		return runner.Output{}, errors.New("no such interface")
	}
	if p == ifconfig || p == mdconfig {
		return runner.Output{}, nil
	}
	out := append([]string{}, args...)
	for i := range out {
		if strings.HasPrefix(out[i], "tap,id=net0") {
			out[i] = "user,id=net0,restrict=on"
		}
	}
	return u.real.Run(ctx, p, out, in)
}

// TestNativeEmulatedARM64 boots a FreeBSD/arm64 image under emulation through
// the controller, supervisor and console broker, then powers it off. The
// guest isn't provisioned, since mounting its disk needs root.
//
//	VMLAB_ARM64_IMAGE=/path/FreeBSD-arm64-aarch64-ufs.raw make test-arm64
func TestNativeEmulatedARM64(t *testing.T) {
	image := os.Getenv("VMLAB_ARM64_IMAGE")
	if image == "" {
		t.Skip("set VMLAB_ARM64_IMAGE to a FreeBSD/arm64 raw image")
	}
	// UNIX socket paths are short; t.TempDir can exceed the limit.
	dir, err := os.MkdirTemp("/tmp", "vmlab-arm64-")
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
	if _, err = c.importTemplate(protocol.Request{
		Name:   "arm",
		Source: image,
		Arch:   model.ARM64,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err = registerKernel(c, t, dir, "arm-debug", machineARM64, machineARM64); err != nil {
		t.Fatal(err)
	}
	vm, err := c.create(protocol.Request{
		Name:       "arm",
		Template:   "arm",
		Kernel:     "arm-debug",
		Disposable: true,
		// The test watches the console and never logs in.
		NoSSHKey: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	vm.ProvisionMode = model.ProvisionSeed
	if err = store.Write(c.path("vms", "arm"), vm); err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	if vm, err = c.start("arm"); err != nil {
		log, _ := os.ReadFile(filepath.Join(c.runtime("arm"), "hypervisor.log"))
		t.Fatal(err, string(log))
	}
	defer func() {
		if vm, err := c.status("arm"); err == nil && vm.Phase == model.Running {
			_, _ = c.stop("arm", true)
		}
	}()
	for {
		log, _ := os.ReadFile(filepath.Join(c.runtime("arm"), "serial.log"))
		if strings.Contains(string(log), "login:") {
			break
		}
		vm, err := c.status("arm")
		hypervisor, _ := os.ReadFile(filepath.Join(c.runtime("arm"), "hypervisor.log"))
		if err != nil || vm.Phase != model.Running {
			t.Fatal(vm.Phase, vm.ExitReason, err, string(hypervisor))
		}
		if time.Since(began) > 10*time.Minute {
			t.Fatal("no login prompt", string(log[max(0, len(log)-500):]))
		}
		time.Sleep(time.Second)
	}
	vm, err = c.status("arm")
	t.Log("login after", time.Since(began).Round(time.Second), vm.Phase, vm.GuestState)
	if err != nil || vm.GuestState != "running" {
		t.Fatal(vm.GuestState, err)
	}
	began = time.Now()
	_, err = c.stop("arm", false)
	t.Log("vm stop:", err)
	for vm, err = c.status("arm"); vm.Phase == model.Running && time.Since(began) < 2*time.Minute; vm, err = c.status("arm") {
		time.Sleep(time.Second)
	}
	t.Log("stopped after", time.Since(began).Round(time.Second), vm.ExitReason)
	if err != nil || vm.ExitReason != model.ExitPoweroff {
		t.Fatal(vm.Phase, vm.ExitReason, err)
	}
	if err = c.destroy("arm", false); err != nil {
		t.Fatal(err)
	}
}
