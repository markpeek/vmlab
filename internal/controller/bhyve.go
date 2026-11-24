package controller

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"

	"vmlab/internal/config"
	"vmlab/internal/model"
	"vmlab/internal/protocol"
	"vmlab/internal/runner"
	"vmlab/internal/stats"
)

// FreeBSD host programs.
const (
	zfs      = "/sbin/zfs"
	bhyve    = "/usr/sbin/bhyve"
	bhyvectl = "/usr/sbin/bhyvectl"
	savecore = "/sbin/savecore"
	ifconfig = "/sbin/ifconfig"
	mdconfig = "/sbin/mdconfig"
	gpart    = "/sbin/gpart"
	bsdMount = "/sbin/mount"
	bsdUmnt  = "/sbin/umount"
	kldstat  = "/sbin/kldstat"
	procstat = "/usr/bin/procstat"
)

// bhyveHost drives bhyve with FreeBSD's ifconfig, mdconfig and procstat.
type bhyveHost struct{ c *Controller }

func (h *bhyveHost) name() string    { return config.Bhyve }
func (h *bhyveHost) program() string { return bhyve }

func (h *bhyveHost) doctor() []protocol.DoctorCheck {
	c := h.c
	storageProgram := zfs
	if c.Config.StorageBackend == "file" {
		storageProgram = mdconfig
	}
	checks := binaryChecks(storageProgram, bhyve, bhyvectl, savecore, ifconfig, gpart, bsdMount, bsdUmnt, c.helper(supervisorProgram), c.helper(consoleProgram))
	checks = append(checks, optionalBinary("analyzer:kgdb", c.Config.KGDB), optionalBinary("analyzer:crash", c.Config.Crash))
	if runtime.GOOS != "freebsd" {
		checks = append(checks, protocol.DoctorCheck{Name: "host-os", OK: false, Detail: "bhyve requires a FreeBSD host; this is " + runtime.GOOS})
	}
	modules, _ := c.run(kldstat, "-v")
	for _, item := range []struct {
		name    string
		aliases []string
	}{{"vmm", []string{"vmm"}}, {"nmdm", []string{"nmdm"}}, {"tuntap", []string{"if_tuntap", "if_tap"}}, {"bridge", []string{"if_bridge"}}} {
		ok := kernelRegistered(modules, item.aliases)
		checks = append(checks, protocol.DoctorCheck{Name: "kernel:" + item.name, OK: ok, Detail: map[bool]string{true: "available (built-in or loaded)", false: "not available"}[ok]})
	}
	return checks
}

func (h *bhyveHost) capabilities() protocol.Capabilities {
	analyzers := []string{}
	if regularFile(h.c.Config.KGDB) {
		analyzers = append(analyzers, "kgdb")
	}
	if regularFile(h.c.Config.Crash) {
		analyzers = append(analyzers, "crash")
	}
	return protocol.Capabilities{Hypervisor: config.Bhyve, HostOS: "freebsd", Storage: h.c.Config.StorageBackend, GuestOS: []string{model.FreeBSD, model.Linux}, DumpMethods: []string{model.DumpDisk, model.DumpKdump}, Analyzers: analyzers, GDBStub: true}
}

func (h *bhyveHost) args(v model.VM) ([]string, error) {
	c := h.c
	dump := v.DumpDevice
	if v.GuestOS() == model.Linux {
		// A Linux guest finds its dump disk as /dev/disk/by-id/virtio-vmlab-dump.
		dump += ",ser=" + dumpSerial
	}
	net := v.Tap
	if v.MAC != "" {
		net += ",mac=" + v.MAC
	}
	// -u keeps the RTC in UTC. FreeBSD guests without /etc/wall_cmos_clock
	// and Linux guests both read it as UTC; bhyve's default of local time
	// puts their clocks off by the host's UTC offset.
	args := []string{"-c", fmt.Sprint(v.CPUs), "-m", v.Memory, "-u", "-H", "-P", "-D", "-s", "0,hostbridge", "-s", "2,virtio-blk," + v.Disk, "-s", "3,virtio-blk," + dump, "-s", "4,virtio-net," + net, "-s", "31,lpc", "-l", "com1," + v.ConsoleGuest(), "-l", "bootrom," + c.Config.Firmware}
	// Seed and payload disks are functions of the dump disk's slot, so the
	// guest still enumerates the dump disk second (vtbd1).
	if v.Seed != "" {
		args = append(args, "-s", "3:1,virtio-blk,"+v.Seed+",ro")
	}
	if v.Payload != "" {
		args = append(args, "-s", "3:2,virtio-blk,"+v.Payload+",ro")
	}
	if v.Share9P {
		args = append(args, "-s", "30,virtio-9p,labshare="+c.share(v.Name))
	}
	for i, p := range v.Passthrough {
		args = append(args, "-S", "-s", fmt.Sprintf("%d,passthru,%s", 5+i, p))
	}
	if v.GDBPort != nil {
		args = append(args, "-G", fmt.Sprintf("127.0.0.1:%d", *v.GDBPort))
	}
	if v.TPM != "" {
		// A TPM 2.0 CRB device with an ACPI TPM2 table on the LPC bridge,
		// served by the swtpm the supervisor starts first.
		args = append(args, "-l", "tpm,swtpm,"+c.tpmSocket(v.Name))
	}
	return append(args, v.Name), nil
}

func (h *bhyveHost) supervisorFlags(v model.VM) []string { return rebootFlags(h.c, v) }
func (h *bhyveHost) consoleFlags(v model.VM) []string {
	return []string{"--device", v.ConsoleHost()}
}
func (h *bhyveHost) beforeStart(model.VM) error { return nil }

func (h *bhyveHost) reset(v model.VM) error {
	_, e := h.c.run(bhyvectl, "--vm="+v.Name, "--force-reset")
	return e
}
func (h *bhyveHost) powerOff(v model.VM) error {
	_, e := h.c.run(bhyvectl, "--vm="+v.Name, "--force-poweroff")
	return e
}

// requestStop sends SIGTERM to the supervisor, which forwards it to bhyve;
// bhyve turns it into an ACPI power button press.
func (h *bhyveHost) requestStop(v model.VM) error {
	c := h.c
	if c.Config.DryRun {
		return nil
	}
	if !c.owned(v.PID, v.Name) {
		return fmt.Errorf("supervisor identity mismatch")
	}
	return c.Processes.Signal(*v.PID)
}

// release destroys the kernel VMM object that a reboot or reset exit can
// leave behind even after bhyve has exited.
func (h *bhyveHost) release(v model.VM) error {
	c := h.c
	if c.Config.DryRun || exists(filepath.Join("/dev/vmm", v.Name)) {
		_, e := c.run(bhyvectl, "--vm="+v.Name, "--destroy")
		return e
	}
	return nil
}

func (h *bhyveHost) guestState(model.VM) string { return "" }
func (h *bhyveHost) stats(v model.VM) (stats.VMStats, error) {
	return h.c.Statistics.Read(v.Name, v.CPUs)
}
func (h *bhyveHost) dumpMemory(model.VM, string) error {
	return fmt.Errorf("bhyve cannot dump guest memory; use the guest's dump disk")
}

func (h *bhyveHost) hostTaps() (map[uint16]bool, error) {
	list, e := h.c.run(ifconfig, "-l")
	if e != nil {
		return nil, e
	}
	return tapUnits(list), nil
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

func (h *bhyveHost) destroyTap(tap string) error {
	_, e := h.c.run(ifconfig, tap, "destroy")
	return e
}

func (h *bhyveHost) network(v model.VM) (createdTap bool, err error) {
	c := h.c
	defer func() {
		if err != nil && createdTap {
			_ = h.destroyTap(v.Tap)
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

// releaseTap leaves a tap owned by someone else in place; the VM's disks are
// already gone, so failing here would strand its state.
func (h *bhyveHost) releaseTap(v model.VM) error {
	c := h.c
	if c.Config.DryRun {
		return nil
	}
	tapStatus, e := c.run(ifconfig, v.Tap)
	if e != nil {
		return nil
	}
	bridgeStatus, _ := c.run(ifconfig, c.Config.Bridge)
	if c.tapOwned(v, tapStatus, bridgeStatus) {
		return h.destroyTap(v.Tap)
	}
	return nil
}

// attachedImages queries md devices by backing file; units are reused, so a
// saved unit is never trusted.
func (h *bhyveHost) attachedImages(path string) ([]string, error) {
	text, err := h.c.run(mdconfig, "-l", "-v")
	if err != nil {
		return nil, err
	}
	out := []string{}
	for _, line := range strings.Split(text, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 4 || fields[1] != "vnode" || fields[3] != path {
			continue
		}
		unit := fields[0]
		n, e := strconv.ParseUint(strings.TrimPrefix(unit, "md"), 10, 32)
		if !strings.HasPrefix(unit, "md") || e != nil || unit != fmt.Sprintf("md%d", n) {
			return nil, fmt.Errorf("unexpected md device %q", unit)
		}
		out = append(out, unit)
	}
	return out, nil
}

func (h *bhyveHost) mounts() ([]mountEntry, error) {
	text, err := h.c.run(bsdMount, "-p")
	if err != nil {
		return nil, err
	}
	out := []mountEntry{}
	for _, line := range strings.Split(text, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 {
			out = append(out, mountEntry{strings.TrimPrefix(fields[0], "/dev/"), fields[1]})
		}
	}
	return out, nil
}

func (h *bhyveHost) attachImage(path string, readOnly bool) (string, error) {
	args := []string{"-a", "-t", "vnode"}
	if readOnly {
		args = append(args, "-o", "readonly")
	}
	args = append(args, "-f", path)
	unit, err := h.c.run(mdconfig, args...)
	if err != nil {
		return "", err
	}
	unit = strings.TrimSpace(unit)
	n, e := strconv.ParseUint(strings.TrimPrefix(unit, "md"), 10, 32)
	if e != nil || unit != fmt.Sprintf("md%d", n) {
		return "", fmt.Errorf("unexpected mdconfig response %q", unit)
	}
	return "/dev/" + unit, nil
}

func (h *bhyveHost) detachImage(device string) error {
	_, e := h.c.run(mdconfig, "-d", "-u", strings.TrimPrefix(device, "/dev/"))
	return e
}

func (h *bhyveHost) mount(fstype, device, mountpoint string, readOnly bool) error {
	args := []string{"-t", fstype}
	if readOnly {
		args = append(args, "-o", "ro")
	}
	_, e := h.c.run(bsdMount, append(args, device, mountpoint)...)
	return e
}
func (h *bhyveHost) unmount(mountpoint string) error {
	_, e := h.c.run(bsdUmnt, mountpoint)
	return e
}
func (h *bhyveHost) fsType(name string) string {
	return map[string]string{"ufs": "ufs", "ext4": "ext2fs", "msdos": "msdosfs"}[name]
}

// procstatProcesses verifies process identity with procstat(1). uid is the
// controller's user, which every helper it starts runs as.
type procstatProcesses struct {
	r   runner.Runner
	uid int
}

func (p procstatProcesses) Owned(ctx context.Context, pid uint32, program, identity string) bool {
	if !p.Live(pid) {
		return false
	}
	o, e := p.r.Run(ctx, procstat, []string{"-b", strconv.FormatUint(uint64(pid), 10)}, nil)
	if e != nil {
		return false
	}
	binary := string(o.Stdout)
	o, e = p.r.Run(ctx, procstat, []string{"-c", strconv.FormatUint(uint64(pid), 10)}, nil)
	if e != nil {
		return false
	}
	args := string(o.Stdout)
	// An upgrade replaces the helper binary under running helpers, and the
	// kernel then cannot report its path. Accept the command name and argv[0]
	// in that case only.
	replaced := pathUnavailable(binary) && argvProgram(args, program)
	if !identityMatches(binary, program) && !replaced {
		return false
	}
	// Helpers run as the controller's user (root in production), so a lab
	// user's process never passes as one, even with a reused PID and copied
	// arguments.
	o, e = p.r.Run(ctx, procstat, []string{"-s", strconv.FormatUint(uint64(pid), 10)}, nil)
	if e != nil || !credentialsMatch(string(o.Stdout), p.uid) {
		return false
	}
	for _, line := range strings.Split(args, "\n") {
		for _, field := range strings.Fields(line) {
			if field == identity {
				return true
			}
		}
	}
	return false
}

// credentialsMatch reports procstat -s output whose effective and real user
// are uid.
func credentialsMatch(text string, uid int) bool {
	want := strconv.Itoa(uid)
	for _, line := range strings.Split(text, "\n")[1:] {
		f := strings.Fields(line)
		if len(f) >= 4 {
			return f[2] == want && f[3] == want
		}
	}
	return false
}

// pathUnavailable reports procstat -b output with a header but no process
// row, as for a process whose executable was replaced.
func pathUnavailable(text string) bool {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	return len(lines) == 1 && strings.HasPrefix(strings.TrimSpace(lines[0]), "PID")
}

// argvProgram reports procstat -c output whose command name and argv[0]
// are program.
func argvProgram(text, program string) bool {
	for _, line := range strings.Split(text, "\n")[1:] {
		f := strings.Fields(line)
		if len(f) >= 3 && f[1] == filepath.Base(program) && f[2] == program {
			return true
		}
	}
	return false
}
func (procstatProcesses) Live(pid uint32) bool { return processLive(pid) }
func (procstatProcesses) Signal(pid uint32) error {
	return signalProcess(pid)
}

func processLive(pid uint32) bool {
	if pid <= 1 {
		return false
	}
	e := syscall.Kill(int(pid), 0)
	return e == nil || errors.Is(e, syscall.EPERM)
}
func signalProcess(pid uint32) error {
	if pid <= 1 {
		return fmt.Errorf("unsafe PID")
	}
	return syscall.Kill(int(pid), syscall.SIGTERM)
}

func regularFile(p string) bool {
	info, e := os.Stat(p)
	return e == nil && info.Mode().IsRegular()
}
func binaryChecks(paths ...string) []protocol.DoctorCheck {
	checks := []protocol.DoctorCheck{}
	for _, p := range paths {
		ok := regularFile(p)
		checks = append(checks, protocol.DoctorCheck{Name: "binary:" + p, OK: ok, Detail: map[bool]string{true: "present", false: "missing"}[ok]})
	}
	return checks
}

// optionalBinary reports a tool that only some workflows need; its absence
// is reported but does not fail the doctor.
func optionalBinary(name, p string) protocol.DoctorCheck {
	if regularFile(p) {
		return protocol.DoctorCheck{Name: name, OK: true, Detail: p}
	}
	return protocol.DoctorCheck{Name: name, OK: true, Detail: p + " not installed; analysis on this host is unavailable"}
}
