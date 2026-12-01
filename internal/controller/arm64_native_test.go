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
	dir, e := os.MkdirTemp("/tmp", "vmlab-arm64-")
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	helpers := filepath.Join(dir, "libexec")
	if b, e := exec.Command("go", "build", "-o", helpers+"/", "../../cmd/vmlab-supervise", "../../cmd/vmlab-console").CombinedOutput(); e != nil {
		t.Fatal(string(b), e)
	}
	cfg := config.Default()
	cfg.Hypervisor, cfg.AllowEmulation = config.Bhyve, true
	cfg.HelperRoot, cfg.StateRoot = helpers, filepath.Join(dir, "state")
	cfg.SocketPath, cfg.StorageBackend = filepath.Join(dir, "run/c.sock"), "file"
	cfg.DumpSize, cfg.AllowedImportRoots = "64M", []string{dir, filepath.Dir(image)}
	cfg.Normalize()
	if e = cfg.Validate(); e != nil {
		t.Fatal(e)
	}
	c, e := New(cfg, userNetBSD{&runner.Real{}})
	if e != nil {
		t.Fatal(e)
	}
	if e = c.initFileStorage(); e != nil {
		t.Fatal(e)
	}
	if _, e = c.importTemplate(protocol.Request{
		Name:   "arm",
		Source: image,
		Arch:   model.ARM64,
	}); e != nil {
		t.Fatal(e)
	}
	if _, e = registerKernel(c, t, dir, "arm-debug", machineARM64, machineARM64); e != nil {
		t.Fatal(e)
	}
	v, e := c.create(protocol.Request{
		Name:       "arm",
		Template:   "arm",
		Kernel:     "arm-debug",
		Disposable: true,
	})
	if e != nil {
		t.Fatal(e)
	}
	v.ProvisionMode = model.ProvisionSeed
	if e = store.Write(c.path("vms", "arm"), v); e != nil {
		t.Fatal(e)
	}
	began := time.Now()
	if v, e = c.start("arm"); e != nil {
		log, _ := os.ReadFile(filepath.Join(c.runtime("arm"), "hypervisor.log"))
		t.Fatal(e, string(log))
	}
	defer func() {
		if v, e := c.status("arm"); e == nil && v.Phase == model.Running {
			_, _ = c.stop("arm", true)
		}
	}()
	for {
		log, _ := os.ReadFile(filepath.Join(c.runtime("arm"), "serial.log"))
		if strings.Contains(string(log), "login:") {
			break
		}
		v, e := c.status("arm")
		hypervisor, _ := os.ReadFile(filepath.Join(c.runtime("arm"), "hypervisor.log"))
		if e != nil || v.Phase != model.Running {
			t.Fatal(v.Phase, v.ExitReason, e, string(hypervisor))
		}
		if time.Since(began) > 10*time.Minute {
			t.Fatal("no login prompt", string(log[max(0, len(log)-500):]))
		}
		time.Sleep(time.Second)
	}
	v, e = c.status("arm")
	t.Log("login after", time.Since(began).Round(time.Second), v.Phase, v.GuestState)
	if e != nil || v.GuestState != "running" {
		t.Fatal(v.GuestState, e)
	}
	began = time.Now()
	_, e = c.stop("arm", false)
	t.Log("vm stop:", e)
	for v, e = c.status("arm"); v.Phase == model.Running && time.Since(began) < 2*time.Minute; v, e = c.status("arm") {
		time.Sleep(time.Second)
	}
	t.Log("stopped after", time.Since(began).Round(time.Second), v.ExitReason)
	if e != nil || v.ExitReason != model.ExitPoweroff {
		t.Fatal(v.Phase, v.ExitReason, e)
	}
	if e = c.destroy("arm", false); e != nil {
		t.Fatal(e)
	}
}
