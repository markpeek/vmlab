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
	pid, err := readPID(filepath.Join(c.runtime(name), "console.pid"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !c.Processes.Live(pid) {
		return nil
	}
	if !c.Processes.Owned(c.ctx, pid, c.helper(consoleProgram), filepath.Join(c.runtime(name), "console.sock")) {
		return fmt.Errorf("console PID %d is not owned by VM %s", pid, name)
	}
	if err = c.Processes.Signal(pid); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	for i := 0; i < 100; i++ {
		if !c.Processes.Live(pid) {
			return nil
		}
		c.Clock.Sleep(20 * time.Millisecond)
	}
	return fmt.Errorf("console broker did not stop")
}

// recordExit copies the supervisor's exit record into vm.
func (c *Controller) recordExit(vm *model.VM) error {
	exitPath := filepath.Join(c.runtime(vm.Name), "exit.json")
	if !exists(exitPath) {
		return nil
	}
	var exit model.ExitRecord
	if err := store.Read(exitPath, &exit); err != nil {
		return err
	}
	vm.ExitStatus = exit.ExitStatus
	vm.ExitReason = exit.Reason
	if exit.Reboots > 0 && vm.PayloadManifest != "" {
		vm.PayloadInstalled = vm.PayloadManifest
	}
	return nil
}

// list reports every VM, each refreshed through status so a phase reflects
// the hypervisor process rather than the last saved record. A VM whose record
// can't be loaded, for example because the configuration no longer allows
// its passthrough device, is listed by name with the reason, rather than
// failing the list for every lab user.
func (c *Controller) list() ([]model.VM, error) {
	entries, err := os.ReadDir(c.stateDir("vms"))
	if err != nil {
		return nil, err
	}
	vms := []model.VM{}
	for _, entry := range entries {
		name, ok := strings.CutSuffix(entry.Name(), ".json")
		// A name vmlab can't have created can't be addressed either.
		if !ok || config.Name(name) != nil {
			continue
		}
		vm, err := c.status(name)
		if err != nil {
			vm = model.VM{Name: name, Problem: err.Error()}
		}
		vms = append(vms, vm)
	}
	return vms, nil
}

// status reports a VM, refreshed from its hypervisor process.
func (c *Controller) status(name string) (model.VM, error) {
	vm, err := c.refresh(name)
	vm.TPMDevice = c.tpmDevice(vm)
	vm.PackageProxy = c.packageProxy(vm)
	return vm, err
}

func (c *Controller) refresh(name string) (model.VM, error) {
	vm, err := c.load(name)
	if err != nil {
		return vm, err
	}
	pid, pe := readPID(filepath.Join(c.runtime(name), "hypervisor.pid"))
	if pe == nil && c.owned(&pid, name) {
		state := ""
		if !c.Config.DryRun {
			state = c.engineFor(vm).guestState(vm)
		}
		if vm.Phase != model.Running || vm.PID == nil || *vm.PID != pid || vm.GuestState != state {
			vm.Phase = model.Running
			vm.PID = &pid
			vm.StoppedAt = nil
			vm.GuestState = state
			err = c.save(vm)
		}
		return vm, err
	}
	if vm.Phase == model.Running && !c.owned(vm.PID, name) {
		err = c.markStopped(&vm)
	}
	// A stopped VM gets the address its tap has in the current lab_cidr
	// at its next start, which saves it; a running one keeps the address
	// its guest was given.
	if vm.Phase != model.Running {
		if address, derr := c.labAddress(vm); derr == nil {
			vm.Address = address
		}
	}
	return vm, err
}

// markStopped records that vm's supervisor has exited and releases what the
// run held: its console broker, its TPM and, on bhyve, the VMM object.
// bhyve leaves that object behind after a guest reboot, and bhyveload
// creates one before bhyve starts, so it would otherwise keep the guest's
// memory wired until the next start or destroy.
func (c *Controller) markStopped(vm *model.VM) error {
	vm.Phase = model.Stopped
	stamp := c.now()
	vm.StoppedAt = &stamp
	vm.PID = nil
	vm.GuestState = ""
	if err := c.recordExit(vm); err != nil {
		return err
	}
	if err := c.stopConsole(vm.Name); err != nil {
		return err
	}
	if err := c.stopTPM(*vm); err != nil {
		return err
	}
	if err := c.engineFor(*vm).release(*vm); err != nil {
		return err
	}
	return c.save(*vm)
}

// helperCommand starts a detached helper with a pidfile and output log in
// the VM runtime directory.
func (c *Controller) helperCommand(program, pidfile, output string, args ...string) error {
	_, err := c.run(c.helper(program), append([]string{detach.Flag, "--pidfile", pidfile, "--output", output}, args...)...)
	return err
}

func (c *Controller) start(name string) (model.VM, error) { return c.startWith(name, false, nil) }

// startRefusal says why vm start refuses vm under the current settings,
// from its record alone. The upgrade report and host doctor run it too, so
// they name a VM that won't start before anyone tries; the memory other
// running VMs hold is checked only at the start.
func (c *Controller) startRefusal(vm model.VM) error {
	if err := c.checkSocketPaths(vm.Name); err != nil {
		return err
	}
	// A lab_cidr made smaller may have no address left for this VM's
	// tap; status then shows the old one, which the guest can't use.
	if _, err := c.labAddress(vm); err != nil {
		return fmt.Errorf("VM %s has no address in lab_cidr %s (%w); widen lab_cidr or recreate the VM", vm.Name, c.Config.LabCIDR, err)
	}
	if err := c.runnable(vm); err != nil {
		return err
	}
	if err := c.checkLimits(vm, fmt.Sprintf("; bring it within with vm set %s", vm.Name)); err != nil {
		return fmt.Errorf("VM %s: %w", vm.Name, err)
	}
	return c.checkOwnerOutbound(vm)
}

// startWith starts a VM, booting an earlier generation of its build if asked,
// and repairing a damaged root file system if asked.
func (c *Controller) startWith(name string, repair bool, generation *uint32) (vm model.VM, err error) {
	vm, err = c.status(name)
	if err != nil {
		return vm, err
	}
	if vm.Phase == model.Running {
		return vm, fmt.Errorf("VM %s is already running; stop it first", name)
	}
	if err = c.startRefusal(vm); err != nil {
		return vm, err
	}
	if err = c.checkRunningMemory(vm); err != nil {
		return vm, err
	}
	if repair && vm.Provisioning() != model.ProvisionMount && (vm.GuestOS() != model.Linux || vm.Hypervisor() != config.QEMU) {
		return vm, fmt.Errorf("--repair applies only to VMs whose root vmlab checks before boot: FreeBSD guests prepared by mounting their disk and Linux guests on QEMU")
	}
	if generation != nil {
		if err = c.selectGeneration(&vm, *generation); err != nil {
			return vm, err
		}
		if err = c.save(vm); err != nil {
			return vm, err
		}
	}
	kernel, err := c.kernelFor(vm)
	if err != nil {
		return vm, err
	}
	if err = c.checkKernelFits(vm, kernel); err != nil {
		return vm, err
	}
	engine := c.engineFor(vm)
	// Establish the group-accessible parent before the private mount directory
	// is created during guest preparation. MkdirAll does not repair an existing
	// parent mode, so creating the mount first would make console.sock unreachable
	// to unprivileged members of the lab group. Traversal is enough to connect to
	// the socket; group write would let members plant symlinks where root-owned
	// helpers open logs and mount the guest.
	runtime := c.runtime(name)
	if err = os.MkdirAll(runtime, 0750); err != nil {
		return vm, err
	}
	info, err := os.Lstat(runtime)
	if err != nil {
		return vm, err
	}
	if !info.IsDir() {
		return vm, fmt.Errorf("runtime path %s is not a directory", runtime)
	}
	if err = os.Chmod(runtime, 0750|(info.Mode()&os.ModeSetgid)); err != nil {
		return vm, err
	}
	// A new UEFI variable store's first boot may reset once to use the
	// boot entries it just wrote, which shim's fallback loader does only
	// with a TPM. Shim runs only for Linux guests the firmware loads from
	// disk, which on QEMU get the kernel directly. The supervisor allows
	// that reset on this start only, and only for them: anywhere else an
	// unused allowance would let a panic's reboot through.
	newVars := c.uefiVarsTemplate(vm) != "" && !exists(c.uefiVars(vm))
	freshVars := newVars && vm.TPM != "" && vm.GuestOS() == model.Linux && vm.Hypervisor() == config.Bhyve
	// launched is true once a supervisor may be running the hypervisor,
	// which would still be using the variable store, console and taps.
	launched := false
	vars := c.uefiVars(vm)
	defer func() {
		// A store this start made, but no hypervisor used, goes again,
		// so the next start still counts as its first boot.
		if err != nil && !launched && newVars {
			_ = os.Remove(vars)
		}
	}()
	if err = engine.beforeStart(vm); err != nil {
		return vm, err
	}
	if err = c.prepareTPM(vm); err != nil {
		return vm, err
	}
	if vm, err = c.prepareGuest(vm, repair); err != nil {
		return vm, err
	}
	if vm.StorageBackend == config.StorageFile {
		for _, path := range []string{vm.Disk, vm.DumpDevice} {
			if err = c.releaseImage(path, filepath.Join(runtime, "mount")); err != nil {
				return vm, err
			}
		}
	}
	createdTaps, err := c.attachNetwork(vm)
	if err != nil {
		return vm, err
	}
	// Undo what this start set up unless a supervisor may be running the
	// hypervisor.
	consoleStarted := false
	defer func() {
		if err == nil || launched {
			return
		}
		if consoleStarted {
			_ = c.stopConsole(name)
		}
		for _, tap := range createdTaps {
			_ = c.platform.destroyTap(tap)
		}
	}()
	exitPath := filepath.Join(runtime, "exit.json")
	if err = os.Remove(exitPath); err != nil && !os.IsNotExist(err) {
		return vm, err
	}
	// Reconcile a leftover broker before creating a new one.
	if err = c.stopConsole(name); err != nil {
		return vm, err
	}
	consoleArgs := append(engine.consoleFlags(vm), "--socket", filepath.Join(runtime, "console.sock"), "--log", filepath.Join(runtime, "serial.log"))
	if err = c.helperCommand(consoleProgram, filepath.Join(runtime, "console.pid"), filepath.Join(runtime, "console-broker.log"), consoleArgs...); err != nil {
		return vm, err
	}
	consoleStarted = true
	if !c.Config.DryRun {
		ready := false
		for i := 0; i < 200; i++ {
			var pid uint32
			pid, err = readPID(filepath.Join(runtime, "console.pid"))
			if err == nil && exists(filepath.Join(runtime, "console.sock")) && c.Processes.Owned(c.ctx, pid, c.helper(consoleProgram), filepath.Join(runtime, "console.sock")) {
				ready = true
				break
			}
			c.Clock.Sleep(10 * time.Millisecond)
		}
		if !ready {
			return vm, fmt.Errorf("console broker did not become ready%s", logTail(filepath.Join(runtime, "console-broker.log")))
		}
	}
	args, err := engine.args(vm)
	if err != nil {
		return vm, err
	}
	if err = store.Write(filepath.Join(runtime, "hypervisor-argv.json"), struct {
		model.Record
		Program string   `json:"program"`
		Args    []string `json:"args"`
	}{model.NewRecord(), engine.program(vm), args}); err != nil {
		return vm, err
	}
	pidfile := filepath.Join(runtime, "hypervisor.pid")
	// A pidfile left by a previous run must not be mistaken for this one.
	if err = os.Remove(pidfile); err != nil && !os.IsNotExist(err) {
		return vm, err
	}
	supervise := append(append([]string{"--status", exitPath}, engine.supervisorFlags(vm)...), c.tpmFlags(vm)...)
	if freshVars {
		supervise = append(supervise, "--firmware-resets", "1")
	}
	supervise = append(append(supervise, "--", engine.program(vm)), args...)
	if err = c.helperCommand(supervisorProgram, pidfile, filepath.Join(runtime, "hypervisor.log"), supervise...); err != nil {
		return vm, err
	}
	launched = true
	var pid uint32
	if c.Config.DryRun {
		pid = 1
	} else {
		for i := 0; i < 200; i++ {
			var n uint32
			n, err = readPID(pidfile)
			if err == nil && c.owned(&n, name) {
				pid = n
				break
			}
			c.Clock.Sleep(10 * time.Millisecond)
		}
		if pid == 0 {
			// A missing or dead PID means the hypervisor is not running.
			var n uint32
			if n, err = readPID(pidfile); err != nil || !c.Processes.Live(n) {
				launched = false
			}
			return vm, fmt.Errorf("supervisor did not become ready; inspect %s", runtime)
		}
		var failed bool
		if failed, err = c.waitTPM(vm, pid); err != nil {
			if failed {
				launched = false
				// Keep the supervisor's reason in the VM's record.
				err = errors.Join(err, c.recordExit(&vm), c.save(vm))
			}
			return vm, err
		}
	}
	vm.PID = &pid
	vm.Phase = model.Running
	stamp := c.now()
	vm.StartedAt = &stamp
	vm.StoppedAt = nil
	vm.ExitStatus = nil
	vm.ExitReason = ""
	vm.GuestState = ""
	vm.Booted = &model.Boot{
		Kernel:   kernel.Name,
		Manifest: kernel.ManifestSHA256,
		Release:  kernel.Release,
	}
	if err = c.save(vm); err != nil {
		return vm, err
	}
	vm.TPMDevice = c.tpmDevice(vm)
	return vm, nil
}

// stopSeconds is how long stop waits for the VM to end. The wait holds the
// controller's lock, so it stays short even for slow emulated guests.
func stopSeconds(vm model.VM) int {
	if vm.Emulated {
		return 30
	}
	return 10
}

func (c *Controller) stop(name string, force bool) (model.VM, error) {
	vm, err := c.status(name)
	if err != nil || vm.Phase != model.Running {
		return vm, err
	}
	if force {
		err = c.engineFor(vm).powerOff(vm)
	} else {
		err = c.engineFor(vm).requestStop(vm)
	}
	if err != nil {
		return vm, err
	}
	if !c.Config.DryRun {
		seconds := stopSeconds(vm)
		for i := 0; i < seconds*10 && c.owned(vm.PID, name); i++ {
			c.Clock.Sleep(100 * time.Millisecond)
		}
		if c.owned(vm.PID, name) {
			return vm, fmt.Errorf("VM did not stop within %d seconds; it may still be shutting down, so check vm status before using --force", seconds)
		}
	}
	return vm, c.markStopped(&vm)
}
func (c *Controller) destroy(name string, confirm bool) error {
	vm, err := c.status(name)
	if err != nil {
		return err
	}
	if vm.Phase == model.Running {
		return fmt.Errorf("stop VM before destroying it")
	}
	if !vm.Disposable && !confirm {
		return needsConfirm("non-disposable VM destruction requires --confirm")
	}
	if err = c.stopConsole(name); err != nil {
		return err
	}
	// Release hypervisor kernel state before disks/state so ownership is
	// retained if this step fails.
	if err = c.engineFor(vm).release(vm); err != nil {
		return err
	}
	if err = c.removeDisks(vm); err != nil {
		return err
	}
	if err = c.releaseTaps(vm); err != nil {
		return err
	}
	if err = c.removeTPM(vm); err != nil {
		return err
	}
	if err = os.RemoveAll(c.generationDir(name)); err != nil {
		return err
	}
	if err = os.RemoveAll(c.runtime(name)); err != nil {
		return err
	}
	if err = c.removeSeeds(vm); err != nil {
		return err
	}
	if err = os.Remove(filepath.Join(c.Config.StateRoot, "nvram", name+".fd")); err != nil && !os.IsNotExist(err) {
		return err
	}
	if vm.Share9P {
		if err = os.RemoveAll(c.share(name)); err != nil {
			return err
		}
	}
	if err = os.Remove(c.path("vms", name)); err != nil {
		return err
	}
	return c.collectGarbage()
}
func (c *Controller) logs(name string, count uint64) (map[string][]string, error) {
	vm, err := c.load(name)
	if err != nil {
		return nil, err
	}
	out := map[string][]string{}
	if exists(c.fsckLog(name)) {
		lines, err := tail(c.fsckLog(name), count)
		if err != nil {
			return nil, err
		}
		out["fsck"] = lines
	}
	if vm.TPM != "" {
		lines, err := tail(c.tpmLog(name), count)
		if err != nil {
			return nil, err
		}
		out["tpm"] = lines
	}
	for key, file := range map[string]string{"serial": "serial.log", "hypervisor": "hypervisor.log", "console": "console-broker.log"} {
		lines, err := tail(filepath.Join(c.runtime(name), file), count)
		if err != nil {
			return nil, err
		}
		out[key] = lines
	}
	return out, nil
}
