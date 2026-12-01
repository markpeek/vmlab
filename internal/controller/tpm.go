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
	"vmlab/internal/model"
	"vmlab/internal/protocol"
	"vmlab/internal/store"
	"vmlab/internal/supervisor"
)

// A VM's TPM is a swtpm process that vmlab-supervise starts before each
// hypervisor run and stops after it, on state kept under state_root. The
// TPM's identity (its endorsement key and NV storage) therefore persists
// across starts and guest reboots, its PCRs reset at every boot, and no two
// VMs share a state: each VM's directory is created empty, never cloned from
// a template, and destroyed with the VM.

// tpmState is the VM's persistent TPM state directory.
func (c *Controller) tpmState(name string) string {
	return filepath.Join(c.Config.StateRoot, "tpm", name)
}

// tpmRuntime is the root-only directory for the TPM's socket, PID file and
// log. The log is private because swtpm may write TPM data to it.
func (c *Controller) tpmRuntime(name string) string { return filepath.Join(c.runtime(name), "tpm") }
func (c *Controller) tpmSocket(name string) string {
	return filepath.Join(c.tpmRuntime(name), "swtpm.sock")
}
func (c *Controller) tpmLog(name string) string {
	return filepath.Join(c.tpmRuntime(name), "swtpm.log")
}

func (c *Controller) tpmOptions(vm model.VM) supervisor.TPM {
	dir := c.tpmRuntime(vm.Name)
	return supervisor.TPM{
		Program:      c.Config.Swtpm,
		State:        c.tpmState(vm.Name),
		Socket:       c.tpmSocket(vm.Name),
		Control:      vm.Hypervisor() == config.QEMU,
		Log:          c.tpmLog(vm.Name),
		PIDFile:      filepath.Join(dir, "swtpm.pid"),
		ExitedMarker: filepath.Join(dir, "exited"),
	}
}

// tpmFlags are the vmlab-supervise flags that run vm's TPM.
func (c *Controller) tpmFlags(vm model.VM) []string {
	if vm.TPM == "" {
		return nil
	}
	t := c.tpmOptions(vm)
	flags := []string{"--tpm-program", t.Program, "--tpm-state", t.State, "--tpm-socket", t.Socket, "--tpm-log", t.Log, "--tpm-pidfile", t.PIDFile, "--tpm-exited", t.ExitedMarker}
	if t.Control {
		flags = append(flags, "--tpm-control")
	}
	return flags
}

// tpmType validates a requested TPM: "swtpm", "none", or empty for the
// template's default.
func tpmType(requested, templateDefault string) (string, error) {
	if templateDefault != "" && templateDefault != model.TPMSwtpm {
		return "", fmt.Errorf("template has unknown TPM type %q", templateDefault)
	}
	switch requested {
	case "":
		return templateDefault, nil
	case model.TPMNone:
		return "", nil
	case model.TPMSwtpm:
		return model.TPMSwtpm, nil
	}
	return "", fmt.Errorf("--tpm must be swtpm or none")
}

// privateDir creates dir, mode 0700, refusing anything but a directory.
func privateDir(dir string) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	return os.Chmod(dir, 0700)
}

// prepareTPM readies vm's TPM directories before a start and stops a swtpm a
// lost supervisor left running, which would hold the state's lock.
func (c *Controller) prepareTPM(vm model.VM) error {
	if vm.TPM == "" {
		return nil
	}
	if !c.Config.DryRun && !regularFile(c.Config.Swtpm) {
		return fmt.Errorf("VM %s has a TPM but %s is not installed; install swtpm", vm.Name, c.Config.Swtpm)
	}
	for _, dir := range []string{filepath.Dir(c.tpmState(vm.Name)), c.tpmState(vm.Name), c.tpmRuntime(vm.Name)} {
		if err := privateDir(dir); err != nil {
			return err
		}
	}
	if err := c.stopTPM(vm); err != nil {
		return err
	}
	t := c.tpmOptions(vm)
	for _, p := range []string{t.Socket, t.ExitedMarker} {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

// waitTPM waits until a starting VM's swtpm serves its socket, or the
// supervisor gives up on it. failed reports that the supervisor has ended,
// so nothing of the start is running.
func (c *Controller) waitTPM(vm model.VM, supervisorPID uint32) (failed bool, err error) {
	if vm.TPM == "" {
		return false, nil
	}
	// The supervisor allows swtpm 5 seconds.
	for i := 0; i < 400; i++ {
		// An exit record, or a lost supervisor, is checked before the socket:
		// a run that already ended leaves neither swtpm nor socket.
		if exists(filepath.Join(c.runtime(vm.Name), "exit.json")) || !c.owned(&supervisorPID, vm.Name) {
			for j := 0; j < 100 && c.owned(&supervisorPID, vm.Name); j++ {
				c.Clock.Sleep(20 * time.Millisecond)
			}
			lines, _ := tail(c.tpmLog(vm.Name), 5)
			output, _ := tail(filepath.Join(c.runtime(vm.Name), "hypervisor.log"), 5)
			return true, fmt.Errorf("VM %s ended while its TPM was starting: %s", vm.Name, strings.TrimSpace(strings.Join(append(lines, output...), "\n")))
		}
		if _, ok := c.tpmPID(vm); ok && exists(c.tpmSocket(vm.Name)) {
			return false, nil
		}
		c.Clock.Sleep(20 * time.Millisecond)
	}
	return false, fmt.Errorf("the TPM of VM %s did not become ready; inspect %s", vm.Name, c.tpmRuntime(vm.Name))
}

// tpmPID returns the PID of vm's swtpm when it is running and is vm's.
func (c *Controller) tpmPID(vm model.VM) (uint32, bool) {
	if c.Config.DryRun {
		return 0, false
	}
	t := c.tpmOptions(vm)
	pid, err := readPID(t.PIDFile)
	if err != nil || !c.Processes.Owned(c.ctx, pid, t.Program, "dir="+t.State) {
		return 0, false
	}
	return pid, true
}

// stopTPM ends a swtpm of vm's that outlived its supervisor. The supervisor
// stops swtpm itself whenever the hypervisor exits.
func (c *Controller) stopTPM(vm model.VM) error {
	if vm.TPM == "" {
		return nil
	}
	pid, ok := c.tpmPID(vm)
	if !ok {
		return nil
	}
	if err := c.Processes.Signal(pid); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	for i := 0; i < 250; i++ {
		if !c.Processes.Live(pid) {
			return nil
		}
		c.Clock.Sleep(20 * time.Millisecond)
	}
	return fmt.Errorf("swtpm PID %d of VM %s did not stop", pid, vm.Name)
}

// tpmDevice reports vm's TPM for status.
func (c *Controller) tpmDevice(vm model.VM) *model.TPMDevice {
	if vm.TPM == "" {
		return nil
	}
	t := c.tpmOptions(vm)
	d := &model.TPMDevice{
		Type:     vm.TPM,
		StateDir: t.State,
		Socket:   t.Socket,
		Log:      t.Log,
	}
	if pid, ok := c.tpmPID(vm); ok {
		d.PID = &pid
	}
	d.Exited = vm.Phase == model.Running && exists(t.ExitedMarker)
	return d
}

// resetTPM returns a stopped VM's TPM to its manufactured state: a new
// endorsement key and empty NV storage at the next start.
func (c *Controller) resetTPM(name string, confirm bool) (model.VM, error) {
	vm, err := c.status(name)
	if err != nil {
		return vm, err
	}
	switch {
	case vm.TPM == "":
		return vm, fmt.Errorf("VM %s has no TPM", name)
	case vm.Phase == model.Running:
		return vm, fmt.Errorf("stop VM before resetting its TPM")
	case !vm.Disposable && !confirm:
		return vm, needsConfirm("resetting the TPM of a non-disposable VM requires --confirm")
	}
	if err = c.stopTPM(vm); err != nil {
		return vm, err
	}
	if err = os.RemoveAll(c.tpmState(name)); err != nil {
		return vm, err
	}
	return vm, privateDir(c.tpmState(name))
}

// removeTPM destroys a VM's TPM state.
func (c *Controller) removeTPM(vm model.VM) error {
	if err := c.stopTPM(vm); err != nil {
		return err
	}
	return os.RemoveAll(c.tpmState(vm.Name))
}

// tpmCheck is host doctor's swtpm check. A missing swtpm fails only when a
// VM or template asks for a TPM.
func (c *Controller) tpmCheck() protocol.DoctorCheck {
	check := protocol.DoctorCheck{Name: "tpm:swtpm", OK: true}
	users := []string{}
	if vms, err := store.List[model.VM](c.stateDir("vms")); err == nil {
		for _, vm := range vms {
			if vm.TPM != "" {
				users = append(users, "VM "+vm.Name)
			}
		}
	}
	if templates, err := store.List[model.Template](c.stateDir("templates")); err == nil {
		for _, tmpl := range templates {
			if tmpl.TPM != "" {
				users = append(users, "template "+tmpl.Name)
			}
		}
	}
	if !regularFile(c.Config.Swtpm) {
		check.Detail = c.Config.Swtpm + " not installed; --tpm swtpm is unavailable"
		if len(users) > 0 {
			check.OK = false
			check.Detail = fmt.Sprintf("%s not installed; needed by %s", c.Config.Swtpm, strings.Join(users, ", "))
		}
		return check
	}
	out, err := c.run(c.Config.Swtpm, "--version")
	version := strings.TrimSpace(strings.SplitN(out, "\n", 2)[0])
	switch {
	case err != nil:
		check.OK = false
		check.Detail = fmt.Sprintf("%s --version: %v", c.Config.Swtpm, err)
	case version == "":
		check.Detail = c.Config.Swtpm
	default:
		check.Detail = version
	}
	return check
}
