package controller

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"vmlab/internal/config"
	"vmlab/internal/model"
	"vmlab/internal/protocol"
	"vmlab/internal/runner"
)

// FreeBSD host programs. The ZFS program's path is the same on Linux.
const (
	zfs      = "/sbin/zfs"
	savecore = "/sbin/savecore"
	ifconfig = "/sbin/ifconfig"
	mdconfig = "/sbin/mdconfig"
	gpart    = "/sbin/gpart"
	fsckFFS  = "/sbin/fsck_ffs"
	bsdMount = "/sbin/mount"
	bsdUmnt  = "/sbin/umount"
	kldstat  = "/sbin/kldstat"
	procstat = "/usr/bin/procstat"
)

// freebsdPlatform drives a FreeBSD host with ifconfig, mdconfig, mount and
// procstat.
type freebsdPlatform struct{ c *Controller }

func (h *freebsdPlatform) name() string      { return model.FreeBSD }
func (h *freebsdPlatform) hasSavecore() bool { return true }
func (h *freebsdPlatform) seccomp() bool     { return false }
func (h *freebsdPlatform) processes(r runner.Runner) Processes {
	return procstatProcesses{r: r, uid: os.Geteuid()}
}

func (h *freebsdPlatform) doctor() []protocol.DoctorCheck {
	storageProgram := zfs
	if h.c.Config.StorageBackend == config.StorageFile {
		storageProgram = mdconfig
	}
	checks := binaryChecks(storageProgram, savecore, ifconfig, gpart, fsckFFS, bsdMount, bsdUmnt)
	return append(checks, h.c.kernelChecks("tuntap", "bridge")...)
}

// kernelModules are the names a FreeBSD kernel facility can have in kldstat.
var kernelModules = map[string][]string{"vmm": {"vmm"}, "nmdm": {"nmdm"}, "tuntap": {"if_tuntap", "if_tap"}, "bridge": {"if_bridge"}}

// kernelChecks reports whether the FreeBSD kernel has the named facilities.
func (c *Controller) kernelChecks(names ...string) []protocol.DoctorCheck {
	modules, _ := c.run(kldstat, "-v")
	checks := []protocol.DoctorCheck{}
	for _, name := range names {
		ok := kernelRegistered(modules, kernelModules[name])
		checks = append(checks, protocol.DoctorCheck{
			Name:   "kernel:" + name,
			OK:     ok,
			Detail: map[bool]string{true: "available (built-in or loaded)", false: "not available"}[ok],
		})
	}
	return checks
}

func (h *freebsdPlatform) hostTaps() (map[uint16]bool, error) {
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

func (h *freebsdPlatform) destroyTap(tap string) error {
	_, e := h.c.run(ifconfig, tap, "destroy")
	return e
}

func (h *freebsdPlatform) network(v model.VM) (createdTap bool, err error) {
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
func (h *freebsdPlatform) releaseTap(v model.VM) error {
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
func (h *freebsdPlatform) attachedImages(path string) ([]string, error) {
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

func (h *freebsdPlatform) mounts() ([]mountEntry, error) {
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

func (h *freebsdPlatform) attachImage(path string, readOnly bool) (string, error) {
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

func (h *freebsdPlatform) detachImage(device string) error {
	_, e := h.c.run(mdconfig, "-d", "-u", strings.TrimPrefix(device, "/dev/"))
	return e
}

// mount mounts a guest file system. While it is mounted, its own root mode
// replaces the mount point's 0700, so lab users may be able to reach it:
// nosuid and noexec keep a binary planted in the guest from running as
// root on the host.
func (h *freebsdPlatform) mount(fstype, device, mountpoint string, readOnly bool) error {
	options := "nosuid,noexec"
	if readOnly {
		options = "ro," + options
	}
	args := []string{"-t", fstype, "-o", options}
	_, e := h.c.run(bsdMount, append(args, device, mountpoint)...)
	return e
}
func (h *freebsdPlatform) unmount(mountpoint string) error {
	_, e := h.c.run(bsdUmnt, mountpoint)
	return e
}

// checkUFS preens: fsck_ffs -p skips a clean file system, fixes what an
// interrupted soft-updates file system is expected to need, and fails on
// anything else. The kernel would mount such a file system read-write as it
// is, and allocate from metadata a crashing guest left behind.
func (h *freebsdPlatform) checkUFS(device string, repair bool) (string, error) {
	out := ""
	if repair {
		text, e := h.c.run(fsckFFS, "-y", device)
		if out = text; e != nil {
			return out, e
		}
	}
	text, e := h.c.run(fsckFFS, "-p", device)
	return out + text, e
}

// ext4Tools are e2fsprogs from packages. FreeBSD has no depmod, so a Linux
// kernel delivered without modules.dep is left to the guest's seed script.
func (h *freebsdPlatform) ext4Tools() ext4Tools {
	return ext4Tools{fsck: "/usr/local/sbin/e2fsck", debugfs: "/usr/local/sbin/debugfs"}
}

// partitionDevice follows GEOM's names: md0p1, and diskp1 for a volume.
func (h *freebsdPlatform) partitionDevice(disk string, n int) string {
	if n == 0 {
		return disk
	}
	return fmt.Sprintf("%sp%d", disk, n)
}

func (h *freebsdPlatform) fsType(name string) string {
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
