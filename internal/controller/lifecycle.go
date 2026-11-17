package controller

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"vmlab/internal/model"
	"vmlab/internal/runner"
	"vmlab/internal/store"
)

type hostProcesses struct{ r runner.Runner }

func (p hostProcesses) Owned(ctx context.Context, pid uint32, program, identity string) bool {
	if !p.Live(pid) {
		return false
	}
	o, e := p.r.Run(ctx, "/usr/bin/procstat", []string{"-b", strconv.FormatUint(uint64(pid), 10)}, nil)
	if e != nil || !identityMatches(string(o.Stdout), program) {
		return false
	}
	o, e = p.r.Run(ctx, "/usr/bin/procstat", []string{"-c", strconv.FormatUint(uint64(pid), 10)}, nil)
	if e != nil {
		return false
	}
	for _, line := range strings.Split(string(o.Stdout), "\n") {
		for _, field := range strings.Fields(line) {
			if field == identity {
				return true
			}
		}
	}
	return false
}
func (hostProcesses) Live(pid uint32) bool {
	if pid <= 1 {
		return false
	}
	e := syscall.Kill(int(pid), 0)
	return e == nil || errors.Is(e, syscall.EPERM)
}
func (hostProcesses) Signal(pid uint32) error {
	if pid <= 1 {
		return fmt.Errorf("unsafe PID")
	}
	return syscall.Kill(int(pid), syscall.SIGTERM)
}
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
func (c *Controller) status(name string) (model.VM, error) {
	v, e := c.load(name)
	if e != nil {
		return v, e
	}
	pid, pe := readPID(filepath.Join(c.runtime(name), "hypervisor.pid"))
	if pe == nil && c.owned(&pid, name) {
		if v.Phase != model.Running || v.PID == nil || *v.PID != pid {
			v.Phase = model.Running
			v.PID = &pid
			v.StoppedAt = nil
			e = c.save(v)
		}
		return v, e
	}
	if v.Phase == model.Running && !c.owned(v.PID, name) {
		v.Phase = model.Stopped
		stamp := c.now()
		v.StoppedAt = &stamp
		v.PID = nil
		var exit model.ExitRecord
		exitPath := filepath.Join(c.runtime(name), "exit.json")
		if exists(exitPath) {
			if e = store.Read(exitPath, &exit); e != nil {
				return v, e
			}
			v.ExitStatus = exit.ExitStatus
		}
		if e = c.stopConsole(name); e != nil {
			return v, e
		}
		e = c.save(v)
	}
	return v, e
}
func (c *Controller) start(name string) (v model.VM, err error) {
	v, e := c.status(name)
	if e != nil {
		return v, e
	}
	if v.Phase == model.Running {
		return v, fmt.Errorf("VM is running")
	}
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
	if e = c.prepareGuest(v); e != nil {
		return v, e
	}
	if v.StorageBackend == "file" {
		for _, path := range []string{v.Disk, v.DumpDevice} {
			if e = c.releaseImage(path, filepath.Join(runtime, "mount")); e != nil {
				return v, e
			}
		}
	}
	createdTap, e := c.network(v)
	if e != nil {
		return v, e
	}
	// Undo what this start set up unless a supervisor may be running bhyve,
	// which would still be using the console and tap.
	consoleStarted, launched := false, false
	defer func() {
		if err == nil || launched {
			return
		}
		if consoleStarted {
			_ = c.stopConsole(name)
		}
		if createdTap {
			_, _ = c.run(ifconfig, v.Tap, "destroy")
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
	_, e = c.run(daemonProgram, "-f", "-p", filepath.Join(runtime, "console.pid"), "-o", filepath.Join(runtime, "console-broker.log"), c.helper(consoleProgram), "--device", v.ConsoleHost(), "--socket", filepath.Join(runtime, "console.sock"), "--log", filepath.Join(runtime, "serial.log"))
	if e != nil {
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
			return v, fmt.Errorf("console broker did not become ready")
		}
	}
	args := c.bhyveArgs(v)
	if e = store.Write(filepath.Join(runtime, "hypervisor-argv.json"), struct {
		model.Record
		Args []string `json:"args"`
	}{model.NewRecord(), args}); e != nil {
		return v, e
	}
	pidfile := filepath.Join(runtime, "hypervisor.pid")
	daemonArgs := []string{"-f", "-p", pidfile, "-o", filepath.Join(runtime, "hypervisor.log"), c.helper(supervisorProgram), "--status", exitPath, "--", bhyve}
	daemonArgs = append(daemonArgs, args...)
	if _, e = c.run(daemonProgram, daemonArgs...); e != nil {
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
			// daemon(8) removes its pidfile when the child exits, so a missing
			// or dead PID means bhyve is not running.
			if n, e := readPID(pidfile); e != nil || !c.Processes.Live(n) {
				launched = false
			}
			return v, fmt.Errorf("supervisor did not become ready; inspect %s", runtime)
		}
	}
	v.PID = &pid
	v.Phase = model.Running
	stamp := c.now()
	v.StartedAt = &stamp
	v.StoppedAt = nil
	v.ExitStatus = nil
	return v, c.save(v)
}
func (c *Controller) stop(name string, force bool) (model.VM, error) {
	v, e := c.status(name)
	if e != nil || v.Phase != model.Running {
		return v, e
	}
	if force {
		_, e = c.run(bhyvectl, "--vm="+name, "--force-poweroff")
	} else if !c.Config.DryRun {
		if !c.owned(v.PID, name) {
			return v, fmt.Errorf("supervisor identity mismatch")
		}
		e = c.Processes.Signal(*v.PID)
	}
	if e != nil {
		return v, e
	}
	if !c.Config.DryRun {
		for i := 0; i < 100 && c.owned(v.PID, name); i++ {
			c.Clock.Sleep(100 * time.Millisecond)
		}
		if c.owned(v.PID, name) {
			return v, fmt.Errorf("VM did not stop within 10 seconds")
		}
	}
	v.Phase = model.Stopped
	stamp := c.now()
	v.StoppedAt = &stamp
	v.PID = nil
	exitPath := filepath.Join(c.runtime(name), "exit.json")
	if exists(exitPath) {
		var exit model.ExitRecord
		if e = store.Read(exitPath, &exit); e != nil {
			return v, e
		}
		v.ExitStatus = exit.ExitStatus
	}
	if e = c.stopConsole(name); e != nil {
		return v, e
	}
	return v, c.save(v)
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
	// A reboot/reset exit can leave the kernel VMM object behind even after
	// bhyve has exited. Release it before disks/state so ownership is retained
	// if this step fails.
	if c.Config.DryRun || exists(filepath.Join("/dev/vmm", v.Name)) {
		if _, e = c.run(bhyvectl, "--vm="+v.Name, "--destroy"); e != nil {
			return e
		}
	}
	if e = c.removeDisks(v); e != nil {
		return e
	}
	// Leave a tap owned by someone else in place; the VM's disks are already
	// gone, so failing here would strand its state.
	if !c.Config.DryRun {
		if tapStatus, e := c.run(ifconfig, v.Tap); e == nil {
			bridgeStatus, _ := c.run(ifconfig, c.Config.Bridge)
			if c.tapOwned(v, tapStatus, bridgeStatus) {
				if _, e = c.run(ifconfig, v.Tap, "destroy"); e != nil {
					return e
				}
			}
		}
	}
	if e = os.RemoveAll(c.runtime(name)); e != nil {
		return e
	}
	if v.Share9P {
		if e = os.RemoveAll(c.share(name)); e != nil {
			return e
		}
	}
	return os.Remove(c.path("vms", name))
}
func (c *Controller) logs(name string, n uint64) (map[string][]string, error) {
	if _, e := c.load(name); e != nil {
		return nil, e
	}
	out := map[string][]string{}
	for key, file := range map[string]string{"serial": "serial.log", "hypervisor": "hypervisor.log", "console": "console-broker.log"} {
		lines, e := tail(filepath.Join(c.runtime(name), file), n)
		if e != nil {
			return nil, e
		}
		out[key] = lines
	}
	return out, nil
}
func (c *Controller) bhyveArgs(v model.VM) []string {
	args := []string{"-c", fmt.Sprint(v.CPUs), "-m", v.Memory, "-H", "-P", "-D", "-s", "0,hostbridge", "-s", "2,virtio-blk," + v.Disk, "-s", "3,virtio-blk," + v.DumpDevice, "-s", "4,virtio-net," + v.Tap, "-s", "31,lpc", "-l", "com1," + v.ConsoleGuest(), "-l", "bootrom," + c.Config.Firmware}
	if v.Share9P {
		args = append(args, "-s", "30,virtio-9p,labshare="+c.share(v.Name))
	}
	for i, p := range v.Passthrough {
		args = append(args, "-S", "-s", fmt.Sprintf("%d,passthru,%s", 5+i, p))
	}
	if v.GDBPort != nil {
		args = append(args, "-G", fmt.Sprintf("127.0.0.1:%d", *v.GDBPort))
	}
	return append(args, v.Name)
}

// tapOwned reports whether an existing tap belongs to v: it carries v's owner
// description, or it has no description because an earlier release created
// it, and is already a member of the lab bridge, which only the lab populates.
func (c *Controller) tapOwned(v model.VM, tapStatus, bridgeStatus string) bool {
	switch interfaceDescription(tapStatus) {
	case tapOwnerPrefix + v.Name, legacyTapOwnerPrefix + v.Name:
		return true
	case "":
		return bridgeMember(bridgeStatus, v.Tap)
	}
	return false
}

// network reports whether it created the tap, and destroys a tap it created
// if a later step fails.
func (c *Controller) network(v model.VM) (createdTap bool, err error) {
	defer func() {
		if err != nil && createdTap {
			_, _ = c.run(ifconfig, v.Tap, "destroy")
			createdTap = false
		}
	}()
	bridgeStatus := ""
	if !c.Config.DryRun {
		var e error
		bridgeStatus, e = c.run(ifconfig, c.Config.Bridge)
		if e != nil {
			if _, e = c.run(ifconfig, "bridge", "create", "name", c.Config.Bridge); e != nil {
				return false, e
			}
			gateway, e := addressFor(c.Config.LabCIDR, 1)
			if e != nil {
				return false, e
			}
			_, prefix, _ := strings.Cut(c.Config.LabCIDR, "/")
			if _, e = c.run(ifconfig, c.Config.Bridge, "inet", gateway+"/"+prefix); e != nil {
				return false, e
			}
		}
		tapStatus, e := c.run(ifconfig, v.Tap)
		if e != nil {
			if _, e = c.run(ifconfig, "tap", "create", "name", v.Tap); e != nil {
				return false, e
			}
			createdTap = true
		} else if !c.tapOwned(v, tapStatus, bridgeStatus) {
			return false, fmt.Errorf("%s exists and is not owned by VM %s", v.Tap, v.Name)
		}
		if _, e = c.run(ifconfig, v.Tap, "description", tapOwnerPrefix+v.Name); e != nil {
			return createdTap, e
		}
	}
	if !bridgeMember(bridgeStatus, v.Tap) {
		if _, e := c.run(ifconfig, c.Config.Bridge, "addm", v.Tap, "up"); e != nil {
			return createdTap, e
		}
	}
	_, e := c.run(ifconfig, v.Tap, "up")
	return createdTap, e
}
