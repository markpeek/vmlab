package controller

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"vmlab/internal/config"
	"vmlab/internal/detach"
	"vmlab/internal/model"
	"vmlab/internal/store"
)

func (c *Controller) owned(pid *uint32, name string) bool {
	if pid == nil {
		return false
	}
	if c.Config.DryRun {
		return true
	}
	return c.Processes.Owned(c.ctx, *pid, c.helper(supervisorProgram), filepath.Join(c.runtime(name), "exit.json"))
}
func (c *Controller) stopConsole(name string) error {
	if c.Config.DryRun {
		return nil
	}
	pid, e := readPID(filepath.Join(c.runtime(name), "console.pid"))
	if os.IsNotExist(e) {
		return nil
	}
	if e != nil {
		return e
	}
	if !c.Processes.Live(pid) {
		return nil
	}
	if !c.Processes.Owned(c.ctx, pid, c.helper(consoleProgram), filepath.Join(c.runtime(name), "console.sock")) {
		return fmt.Errorf("console PID %d is not owned by VM %s", pid, name)
	}
	if e = c.Processes.Signal(pid); e != nil && !errors.Is(e, syscall.ESRCH) {
		return e
	}
	for i := 0; i < 100; i++ {
		if !c.Processes.Live(pid) {
			return nil
		}
		c.Clock.Sleep(20 * time.Millisecond)
	}
	return fmt.Errorf("console broker did not stop")
}

// recordExit copies the supervisor's exit record into v.
func (c *Controller) recordExit(v *model.VM) error {
	exitPath := filepath.Join(c.runtime(v.Name), "exit.json")
	if !exists(exitPath) {
		return nil
	}
	var exit model.ExitRecord
	if e := store.Read(exitPath, &exit); e != nil {
		return e
	}
	v.ExitStatus = exit.ExitStatus
	v.ExitReason = exit.Reason
	if exit.Reboots > 0 && v.PayloadManifest != "" {
		v.PayloadInstalled = v.PayloadManifest
	}
	return nil
}

// list reports every VM, each refreshed through status so a phase reflects
// the hypervisor process rather than the last saved record. A VM whose record
// can't be loaded, for example because the configuration no longer allows
// its passthrough device, is listed by name with the reason, rather than
// failing the list for every lab user.
func (c *Controller) list() ([]model.VM, error) {
	entries, e := os.ReadDir(c.stateDir("vms"))
	if e != nil {
		return nil, e
	}
	vms := []model.VM{}
	for _, entry := range entries {
		name, ok := strings.CutSuffix(entry.Name(), ".json")
		// A name vmlab can't have created can't be addressed either.
		if !ok || config.Name(name) != nil {
			continue
		}
		v, e := c.status(name)
		if e != nil {
			v = model.VM{Name: name, Problem: e.Error()}
		}
		vms = append(vms, v)
	}
	return vms, nil
}

// status reports a VM, refreshed from its hypervisor process.
func (c *Controller) status(name string) (model.VM, error) {
	v, e := c.refresh(name)
	v.TPMDevice = c.tpmDevice(v)
	return v, e
}

func (c *Controller) refresh(name string) (model.VM, error) {
	v, e := c.load(name)
	if e != nil {
		return v, e
	}
	pid, pe := readPID(filepath.Join(c.runtime(name), "hypervisor.pid"))
	if pe == nil && c.owned(&pid, name) {
		state := ""
		if !c.Config.DryRun {
			state = c.engineFor(v).guestState(v)
		}
		if v.Phase != model.Running || v.PID == nil || *v.PID != pid || v.GuestState != state {
			v.Phase = model.Running
			v.PID = &pid
			v.StoppedAt = nil
			v.GuestState = state
			e = c.save(v)
		}
		return v, e
	}
	if v.Phase == model.Running && !c.owned(v.PID, name) {
		e = c.markStopped(&v)
	}
	return v, e
}

// markStopped records that v's supervisor has exited and releases what the
// run held: its console broker, its TPM and, on bhyve, the VMM object.
// bhyve leaves that object behind after a guest reboot, and bhyveload
// creates one before bhyve starts, so it would otherwise keep the guest's
// memory wired until the next start or destroy.
func (c *Controller) markStopped(v *model.VM) error {
	v.Phase = model.Stopped
	stamp := c.now()
	v.StoppedAt = &stamp
	v.PID = nil
	v.GuestState = ""
	if e := c.recordExit(v); e != nil {
		return e
	}
	if e := c.stopConsole(v.Name); e != nil {
		return e
	}
	if e := c.stopTPM(*v); e != nil {
		return e
	}
	if e := c.engineFor(*v).release(*v); e != nil {
		return e
	}
	return c.save(*v)
}

// helperCommand starts a detached helper with a pidfile and output log in
// the VM runtime directory.
func (c *Controller) helperCommand(program, pidfile, output string, args ...string) error {
	_, e := c.run(c.helper(program), append([]string{detach.Flag, "--pidfile", pidfile, "--output", output}, args...)...)
	return e
}

func (c *Controller) start(name string) (model.VM, error) { return c.startWith(name, false, nil) }

// startWith starts a VM, booting an earlier generation of its build if asked,
// and repairing a damaged root file system if asked.
func (c *Controller) startWith(name string, repair bool, generation *uint32) (v model.VM, err error) {
	v, e := c.status(name)
	if e != nil {
		return v, e
	}
	if v.Phase == model.Running {
		return v, fmt.Errorf("VM %s is already running; stop it first", name)
	}
	if e = c.checkSocketPaths(name); e != nil {
		return v, e
	}
	if e = c.runnable(v); e != nil {
		return v, e
	}
	if e = c.checkLimits(v, fmt.Sprintf("; bring it within with vm set %s", v.Name)); e != nil {
		return v, fmt.Errorf("VM %s: %w", v.Name, e)
	}
	if e = c.checkRunningMemory(v); e != nil {
		return v, e
	}
	if repair && v.Provisioning() != model.ProvisionMount && (v.GuestOS() != model.Linux || v.Hypervisor() != config.QEMU) {
		return v, fmt.Errorf("--repair applies only to VMs whose root vmlab checks before boot: FreeBSD guests prepared by mounting their disk and Linux guests on QEMU")
	}
	if generation != nil {
		if e = c.selectGeneration(&v, *generation); e != nil {
			return v, e
		}
		if e = c.save(v); e != nil {
			return v, e
		}
	}
	kernel, e := c.kernelFor(v)
	if e != nil {
		return v, e
	}
	if e = c.checkKernelFits(v, kernel); e != nil {
		return v, e
	}
	engine := c.engineFor(v)
	// Establish the group-accessible parent before the private mount directory
	// is created during guest preparation. MkdirAll does not repair an existing
	// parent mode, so creating the mount first would make console.sock unreachable
	// to unprivileged members of the lab group. Traversal is enough to connect to
	// the socket; group write would let members plant symlinks where root-owned
	// helpers open logs and mount the guest.
	runtime := c.runtime(name)
	if e = os.MkdirAll(runtime, 0750); e != nil {
		return v, e
	}
	info, e := os.Lstat(runtime)
	if e != nil {
		return v, e
	}
	if !info.IsDir() {
		return v, fmt.Errorf("runtime path %s is not a directory", runtime)
	}
	if e = os.Chmod(runtime, 0750|(info.Mode()&os.ModeSetgid)); e != nil {
		return v, e
	}
	if e = engine.beforeStart(v); e != nil {
		return v, e
	}
	if e = c.prepareTPM(v); e != nil {
		return v, e
	}
	if v, e = c.prepareGuest(v, repair); e != nil {
		return v, e
	}
	if v.StorageBackend == config.StorageFile {
		for _, path := range []string{v.Disk, v.DumpDevice} {
			if e = c.releaseImage(path, filepath.Join(runtime, "mount")); e != nil {
				return v, e
			}
		}
	}
	createdTap, e := c.platform.network(v)
	if e != nil {
		return v, e
	}
	// Undo what this start set up unless a supervisor may be running the
	// hypervisor, which would still be using the console and tap.
	consoleStarted, launched := false, false
	defer func() {
		if err == nil || launched {
			return
		}
		if consoleStarted {
			_ = c.stopConsole(name)
		}
		if createdTap {
			_ = c.platform.destroyTap(v.Tap)
		}
	}()
	exitPath := filepath.Join(runtime, "exit.json")
	if e = os.Remove(exitPath); e != nil && !os.IsNotExist(e) {
		return v, e
	}
	// Reconcile a leftover broker before creating a new one.
	if e = c.stopConsole(name); e != nil {
		return v, e
	}
	consoleArgs := append(engine.consoleFlags(v), "--socket", filepath.Join(runtime, "console.sock"), "--log", filepath.Join(runtime, "serial.log"))
	if e = c.helperCommand(consoleProgram, filepath.Join(runtime, "console.pid"), filepath.Join(runtime, "console-broker.log"), consoleArgs...); e != nil {
		return v, e
	}
	consoleStarted = true
	if !c.Config.DryRun {
		ready := false
		for i := 0; i < 200; i++ {
			pid, e := readPID(filepath.Join(runtime, "console.pid"))
			if e == nil && exists(filepath.Join(runtime, "console.sock")) && c.Processes.Owned(c.ctx, pid, c.helper(consoleProgram), filepath.Join(runtime, "console.sock")) {
				ready = true
				break
			}
			c.Clock.Sleep(10 * time.Millisecond)
		}
		if !ready {
			return v, fmt.Errorf("console broker did not become ready%s", logTail(filepath.Join(runtime, "console-broker.log")))
		}
	}
	args, e := engine.args(v)
	if e != nil {
		return v, e
	}
	if e = store.Write(filepath.Join(runtime, "hypervisor-argv.json"), struct {
		model.Record
		Program string   `json:"program"`
		Args    []string `json:"args"`
	}{model.NewRecord(), engine.program(v), args}); e != nil {
		return v, e
	}
	pidfile := filepath.Join(runtime, "hypervisor.pid")
	// A pidfile left by a previous run must not be mistaken for this one.
	if e = os.Remove(pidfile); e != nil && !os.IsNotExist(e) {
		return v, e
	}
	supervise := append(append([]string{"--status", exitPath}, engine.supervisorFlags(v)...), c.tpmFlags(v)...)
	supervise = append(append(supervise, "--", engine.program(v)), args...)
	if e = c.helperCommand(supervisorProgram, pidfile, filepath.Join(runtime, "hypervisor.log"), supervise...); e != nil {
		return v, e
	}
	launched = true
	var pid uint32
	if c.Config.DryRun {
		pid = 1
	} else {
		for i := 0; i < 200; i++ {
			n, err := readPID(pidfile)
			if err == nil && c.owned(&n, name) {
				pid = n
				break
			}
			c.Clock.Sleep(10 * time.Millisecond)
		}
		if pid == 0 {
			// A missing or dead PID means the hypervisor is not running.
			if n, e := readPID(pidfile); e != nil || !c.Processes.Live(n) {
				launched = false
			}
			return v, fmt.Errorf("supervisor did not become ready; inspect %s", runtime)
		}
		if failed, e := c.waitTPM(v, pid); e != nil {
			if failed {
				launched = false
				// Keep the supervisor's reason in the VM's record.
				e = errors.Join(e, c.recordExit(&v), c.save(v))
			}
			return v, e
		}
	}
	v.PID = &pid
	v.Phase = model.Running
	stamp := c.now()
	v.StartedAt = &stamp
	v.StoppedAt = nil
	v.ExitStatus = nil
	v.ExitReason = ""
	v.GuestState = ""
	v.Booted = &model.Boot{
		Kernel:   kernel.Name,
		Manifest: kernel.ManifestSHA256,
		Release:  kernel.Release,
	}
	if e = c.save(v); e != nil {
		return v, e
	}
	v.TPMDevice = c.tpmDevice(v)
	return v, nil
}

// stopSeconds is how long stop waits for the VM to end. The wait holds the
// controller's lock, so it stays short even for slow emulated guests.
func stopSeconds(v model.VM) int {
	if v.Emulated {
		return 30
	}
	return 10
}

func (c *Controller) stop(name string, force bool) (model.VM, error) {
	v, e := c.status(name)
	if e != nil || v.Phase != model.Running {
		return v, e
	}
	if force {
		e = c.engineFor(v).powerOff(v)
	} else {
		e = c.engineFor(v).requestStop(v)
	}
	if e != nil {
		return v, e
	}
	if !c.Config.DryRun {
		seconds := stopSeconds(v)
		for i := 0; i < seconds*10 && c.owned(v.PID, name); i++ {
			c.Clock.Sleep(100 * time.Millisecond)
		}
		if c.owned(v.PID, name) {
			return v, fmt.Errorf("VM did not stop within %d seconds; it may still be shutting down, so check vm status before using --force", seconds)
		}
	}
	return v, c.markStopped(&v)
}
func (c *Controller) destroy(name string, confirm bool) error {
	v, e := c.status(name)
	if e != nil {
		return e
	}
	if v.Phase == model.Running {
		return fmt.Errorf("stop VM before destroying it")
	}
	if !v.Disposable && !confirm {
		return fmt.Errorf("non-disposable VM destruction requires --confirm")
	}
	if e = c.stopConsole(name); e != nil {
		return e
	}
	// Release hypervisor kernel state before disks/state so ownership is
	// retained if this step fails.
	if e = c.engineFor(v).release(v); e != nil {
		return e
	}
	if e = c.removeDisks(v); e != nil {
		return e
	}
	if e = c.platform.releaseTap(v); e != nil {
		return e
	}
	if e = c.removeTPM(v); e != nil {
		return e
	}
	if e = os.RemoveAll(c.generationDir(name)); e != nil {
		return e
	}
	if e = os.RemoveAll(c.runtime(name)); e != nil {
		return e
	}
	if e = c.removeSeeds(v); e != nil {
		return e
	}
	if e = os.Remove(filepath.Join(c.Config.StateRoot, "nvram", name+".fd")); e != nil && !os.IsNotExist(e) {
		return e
	}
	if v.Share9P {
		if e = os.RemoveAll(c.share(name)); e != nil {
			return e
		}
	}
	if e = os.Remove(c.path("vms", name)); e != nil {
		return e
	}
	return c.collectGarbage()
}
func (c *Controller) logs(name string, n uint64) (map[string][]string, error) {
	v, e := c.load(name)
	if e != nil {
		return nil, e
	}
	out := map[string][]string{}
	if exists(c.fsckLog(name)) {
		lines, e := tail(c.fsckLog(name), n)
		if e != nil {
			return nil, e
		}
		out["fsck"] = lines
	}
	if v.TPM != "" {
		lines, e := tail(c.tpmLog(name), n)
		if e != nil {
			return nil, e
		}
		out["tpm"] = lines
	}
	for key, file := range map[string]string{"serial": "serial.log", "hypervisor": "hypervisor.log", "console": "console-broker.log"} {
		lines, e := tail(filepath.Join(c.runtime(name), file), n)
		if e != nil {
			return nil, e
		}
		out[key] = lines
	}
	return out, nil
}
