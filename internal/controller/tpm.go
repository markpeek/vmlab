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

func (c *Controller) tpmOptions(v model.VM) supervisor.TPM {
	dir := c.tpmRuntime(v.Name)
	return supervisor.TPM{
		Program:      c.Config.Swtpm,
		State:        c.tpmState(v.Name),
		Socket:       c.tpmSocket(v.Name),
		Control:      v.Hypervisor() == config.QEMU,
		Log:          c.tpmLog(v.Name),
		PIDFile:      filepath.Join(dir, "swtpm.pid"),
		ExitedMarker: filepath.Join(dir, "exited"),
	}
}

// tpmFlags are the vmlab-supervise flags that run v's TPM.
func (c *Controller) tpmFlags(v model.VM) []string {
	if v.TPM == "" {
		return nil
	}
	t := c.tpmOptions(v)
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
	if e := os.MkdirAll(dir, 0700); e != nil {
		return e
	}
	info, e := os.Lstat(dir)
	if e != nil {
		return e
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	return os.Chmod(dir, 0700)
}

// prepareTPM readies v's TPM directories before a start and stops a swtpm a
// lost supervisor left running, which would hold the state's lock.
func (c *Controller) prepareTPM(v model.VM) error {
	if v.TPM == "" {
		return nil
	}
	if !c.Config.DryRun && !regularFile(c.Config.Swtpm) {
		return fmt.Errorf("VM %s has a TPM but %s is not installed; install swtpm", v.Name, c.Config.Swtpm)
	}
	for _, dir := range []string{filepath.Dir(c.tpmState(v.Name)), c.tpmState(v.Name), c.tpmRuntime(v.Name)} {
		if e := privateDir(dir); e != nil {
			return e
		}
	}
	if e := c.stopTPM(v); e != nil {
		return e
	}
	t := c.tpmOptions(v)
	for _, p := range []string{t.Socket, t.ExitedMarker} {
		if e := os.Remove(p); e != nil && !os.IsNotExist(e) {
			return e
		}
	}
	return nil
}

// waitTPM waits until a starting VM's swtpm serves its socket, or the
// supervisor gives up on it. failed reports that the supervisor has ended,
// so nothing of the start is running.
func (c *Controller) waitTPM(v model.VM, supervisorPID uint32) (failed bool, err error) {
	if v.TPM == "" {
		return false, nil
	}
	// The supervisor allows swtpm 5 seconds.
	for i := 0; i < 400; i++ {
		// An exit record, or a lost supervisor, is checked before the socket:
		// a run that already ended leaves neither swtpm nor socket.
		if exists(filepath.Join(c.runtime(v.Name), "exit.json")) || !c.owned(&supervisorPID, v.Name) {
			for j := 0; j < 100 && c.owned(&supervisorPID, v.Name); j++ {
				c.Clock.Sleep(20 * time.Millisecond)
			}
			lines, _ := tail(c.tpmLog(v.Name), 5)
			output, _ := tail(filepath.Join(c.runtime(v.Name), "hypervisor.log"), 5)
			return true, fmt.Errorf("VM %s ended while its TPM was starting: %s", v.Name, strings.TrimSpace(strings.Join(append(lines, output...), "\n")))
		}
		if _, ok := c.tpmPID(v); ok && exists(c.tpmSocket(v.Name)) {
			return false, nil
		}
		c.Clock.Sleep(20 * time.Millisecond)
	}
	return false, fmt.Errorf("the TPM of VM %s did not become ready; inspect %s", v.Name, c.tpmRuntime(v.Name))
}

// tpmPID returns the PID of v's swtpm when it is running and is v's.
func (c *Controller) tpmPID(v model.VM) (uint32, bool) {
	if c.Config.DryRun {
		return 0, false
	}
	t := c.tpmOptions(v)
	pid, e := readPID(t.PIDFile)
	if e != nil || !c.Processes.Owned(c.ctx, pid, t.Program, "dir="+t.State) {
		return 0, false
	}
	return pid, true
}

// stopTPM ends a swtpm of v's that outlived its supervisor. The supervisor
// stops swtpm itself whenever the hypervisor exits.
func (c *Controller) stopTPM(v model.VM) error {
	if v.TPM == "" {
		return nil
	}
	pid, ok := c.tpmPID(v)
	if !ok {
		return nil
	}
	if e := c.Processes.Signal(pid); e != nil && !errors.Is(e, syscall.ESRCH) {
		return e
	}
	for i := 0; i < 250; i++ {
		if !c.Processes.Live(pid) {
			return nil
		}
		c.Clock.Sleep(20 * time.Millisecond)
	}
	return fmt.Errorf("swtpm PID %d of VM %s did not stop", pid, v.Name)
}

// tpmDevice reports v's TPM for status.
func (c *Controller) tpmDevice(v model.VM) *model.TPMDevice {
	if v.TPM == "" {
		return nil
	}
	t := c.tpmOptions(v)
	d := &model.TPMDevice{
		Type:     v.TPM,
		StateDir: t.State,
		Socket:   t.Socket,
		Log:      t.Log,
	}
	if pid, ok := c.tpmPID(v); ok {
		d.PID = &pid
	}
	d.Exited = v.Phase == model.Running && exists(t.ExitedMarker)
	return d
}

// resetTPM returns a stopped VM's TPM to its manufactured state: a new
// endorsement key and empty NV storage at the next start.
func (c *Controller) resetTPM(name string, confirm bool) (model.VM, error) {
	v, e := c.status(name)
	if e != nil {
		return v, e
	}
	switch {
	case v.TPM == "":
		return v, fmt.Errorf("VM %s has no TPM", name)
	case v.Phase == model.Running:
		return v, fmt.Errorf("stop VM before resetting its TPM")
	case !v.Disposable && !confirm:
		return v, fmt.Errorf("resetting the TPM of a non-disposable VM requires --confirm")
	}
	if e = c.stopTPM(v); e != nil {
		return v, e
	}
	if e = os.RemoveAll(c.tpmState(name)); e != nil {
		return v, e
	}
	return v, privateDir(c.tpmState(name))
}

// removeTPM destroys a VM's TPM state.
func (c *Controller) removeTPM(v model.VM) error {
	if e := c.stopTPM(v); e != nil {
		return e
	}
	return os.RemoveAll(c.tpmState(v.Name))
}

// tpmCheck is host doctor's swtpm check. A missing swtpm fails only when a
// VM or template asks for a TPM.
func (c *Controller) tpmCheck() protocol.DoctorCheck {
	check := protocol.DoctorCheck{Name: "tpm:swtpm", OK: true}
	users := []string{}
	if vms, e := store.List[model.VM](c.stateDir("vms")); e == nil {
		for _, v := range vms {
			if v.TPM != "" {
				users = append(users, "VM "+v.Name)
			}
		}
	}
	if templates, e := store.List[model.Template](c.stateDir("templates")); e == nil {
		for _, t := range templates {
			if t.TPM != "" {
				users = append(users, "template "+t.Name)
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
	out, e := c.run(c.Config.Swtpm, "--version")
	version := strings.TrimSpace(strings.SplitN(out, "\n", 2)[0])
	switch {
	case e != nil:
		check.OK = false
		check.Detail = fmt.Sprintf("%s --version: %v", c.Config.Swtpm, e)
	case version == "":
		check.Detail = c.Config.Swtpm
	default:
		check.Detail = version
	}
	return check
}
