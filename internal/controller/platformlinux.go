package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"vmlab/internal/config"
	"vmlab/internal/model"
	"vmlab/internal/protocol"
	"vmlab/internal/runner"
)

// Linux host programs, at their usrmerge locations.
const (
	ipProgram = "/usr/sbin/ip"
	losetup   = "/usr/sbin/losetup"
	findmnt   = "/usr/bin/findmnt"
	linuxMnt  = "/usr/bin/mount"
	linuxUmnt = "/usr/bin/umount"
	e2fsck    = "/usr/sbin/e2fsck"
	debugfs   = "/usr/sbin/debugfs"
	depmod    = "/usr/sbin/depmod"
)

// linuxPlatform drives a Linux host with iproute2, losetup, mount and /proc.
type linuxPlatform struct{ c *Controller }

func (h *linuxPlatform) name() string      { return model.Linux }
func (h *linuxPlatform) hasSavecore() bool { return false }
func (h *linuxPlatform) seccomp() bool     { return true }
func (h *linuxPlatform) processes(runner.Runner) Processes {
	return procProcesses{root: "/proc", uid: os.Geteuid()}
}

func (h *linuxPlatform) doctor() []protocol.DoctorCheck {
	c := h.c
	paths := []string{ipProgram, linuxMnt, linuxUmnt}
	if c.Config.StorageBackend == config.StorageFile {
		paths = append(paths, losetup, findmnt)
	} else {
		paths = append(paths, zfs)
	}
	checks := append(binaryChecks(paths...), deviceChecks("/dev/net/tun")...)
	bridge := exists("/sys/module/bridge") || exists(filepath.Join("/sys/class/net", c.Config.Bridge))
	checks = append(checks, protocol.DoctorCheck{
		Name:   "kernel:bridge",
		OK:     true,
		Detail: map[bool]string{true: "available", false: "not loaded; loaded on demand when the lab bridge is created"}[bridge],
	})
	// Host forwarding and bridge netfilter change how lab traffic is
	// handled; they are reported, not fixed.
	for name, p := range map[string]string{"sysctl:ip_forward": "/proc/sys/net/ipv4/ip_forward", "sysctl:bridge-nf-call-iptables": "/proc/sys/net/bridge/bridge-nf-call-iptables"} {
		b, e := os.ReadFile(p)
		value := strings.TrimSpace(string(b))
		detail := "0"
		switch {
		case e != nil:
			detail = "unset"
		case value == "1" && name == "sysctl:ip_forward":
			detail = "1: the host routes; keep the lab subnet unrouted"
		case value == "1":
			detail = "1: firewall rules apply to bridged lab traffic"
		}
		checks = append(checks, protocol.DoctorCheck{
			Name:   name,
			OK:     true,
			Detail: detail,
		})
	}
	for _, dev := range c.Config.AllowedPassthrough {
		checks = append(checks, vfioCheck("/sys/bus/pci/devices", dev))
	}
	return checks
}

// vfioCheck reports whether an allowlisted PCI device is bound to vfio-pci,
// which QEMU needs to pass it through.
func vfioCheck(sysfs, dev string) protocol.DoctorCheck {
	driver, e := os.Readlink(filepath.Join(sysfs, dev, "driver"))
	name := "passthrough:" + dev
	switch {
	case e != nil && os.IsNotExist(e) && !exists(filepath.Join(sysfs, dev)):
		return protocol.DoctorCheck{
			Name:   name,
			OK:     false,
			Detail: "device not present",
		}
	case e != nil:
		return protocol.DoctorCheck{
			Name:   name,
			OK:     false,
			Detail: "not bound to a driver; bind it to vfio-pci",
		}
	case filepath.Base(driver) != "vfio-pci":
		return protocol.DoctorCheck{
			Name:   name,
			OK:     false,
			Detail: "bound to " + filepath.Base(driver) + "; bind it to vfio-pci",
		}
	}
	return protocol.DoctorCheck{
		Name:   name,
		OK:     true,
		Detail: "bound to vfio-pci",
	}
}

type ipLink struct {
	Name   string `json:"ifname"`
	Alias  string `json:"ifalias"`
	Master string `json:"master"`
}

func (h *linuxPlatform) links(args ...string) ([]ipLink, error) {
	out, e := h.c.run(ipProgram, append([]string{"-j"}, args...)...)
	if e != nil {
		return nil, e
	}
	links := []ipLink{}
	if strings.TrimSpace(out) == "" {
		return links, nil
	}
	return links, json.Unmarshal([]byte(out), &links)
}

func (h *linuxPlatform) hostTaps() (map[uint16]bool, error) {
	links, e := h.links("link", "show")
	if e != nil {
		return nil, e
	}
	names := []string{}
	for _, l := range links {
		names = append(names, l.Name)
	}
	return tapUnits(strings.Join(names, " ")), nil
}

func (h *linuxPlatform) link(name string) (ipLink, bool) {
	links, e := h.links("-d", "link", "show", "dev", name)
	if e != nil || len(links) != 1 || links[0].Name != name {
		return ipLink{}, false
	}
	return links[0], true
}

// tapOwnedLinux mirrors tapOwned: an owner alias for v, or no alias and
// membership of the lab bridge.
func (h *linuxPlatform) tapOwned(v model.VM, tap ipLink) bool {
	switch tap.Alias {
	case tapOwnerPrefix + v.Name, legacyTapOwnerPrefix + v.Name:
		return true
	case "":
		return tap.Master == h.c.Config.Bridge
	}
	return false
}

func (h *linuxPlatform) destroyTap(tap string) error {
	_, e := h.c.run(ipProgram, "link", "del", "dev", tap)
	return e
}

func (h *linuxPlatform) network(v model.VM) (createdTap bool, err error) {
	c := h.c
	defer func() {
		if err != nil && createdTap {
			_ = h.destroyTap(v.Tap)
			createdTap = false
		}
	}()
	member := false
	if !c.Config.DryRun {
		if _, ok := h.link(c.Config.Bridge); !ok {
			if _, e := c.run(ipProgram, "link", "add", "name", c.Config.Bridge, "type", "bridge"); e != nil {
				return false, e
			}
			gateway, e := addressFor(c.Config.LabCIDR, 1)
			if e != nil {
				return false, e
			}
			_, prefix, _ := strings.Cut(c.Config.LabCIDR, "/")
			if _, e = c.run(ipProgram, "addr", "add", gateway+"/"+prefix, "dev", c.Config.Bridge); e != nil {
				return false, e
			}
		}
		if _, e := c.run(ipProgram, "link", "set", "dev", c.Config.Bridge, "up"); e != nil {
			return false, e
		}
		tap, ok := h.link(v.Tap)
		if !ok {
			if _, e := c.run(ipProgram, "tuntap", "add", "dev", v.Tap, "mode", "tap"); e != nil {
				return false, e
			}
			createdTap = true
		} else if !h.tapOwned(v, tap) {
			return false, fmt.Errorf("%s exists and is not owned by VM %s", v.Tap, v.Name)
		}
		member = tap.Master == c.Config.Bridge
		if _, e := c.run(ipProgram, "link", "set", "dev", v.Tap, "alias", tapOwnerPrefix+v.Name); e != nil {
			return createdTap, e
		}
	}
	if !member {
		if _, e := c.run(ipProgram, "link", "set", "dev", v.Tap, "master", c.Config.Bridge); e != nil {
			return createdTap, e
		}
	}
	_, e := c.run(ipProgram, "link", "set", "dev", v.Tap, "up")
	return createdTap, e
}

func (h *linuxPlatform) releaseTap(v model.VM) error {
	if h.c.Config.DryRun {
		return nil
	}
	tap, ok := h.link(v.Tap)
	if ok && h.tapOwned(v, tap) {
		return h.destroyTap(v.Tap)
	}
	return nil
}

func (h *linuxPlatform) attachedImages(path string) ([]string, error) {
	out, err := h.c.run(losetup, "--list", "--json", "--output", "NAME,BACK-FILE")
	if err != nil {
		return nil, err
	}
	var list struct {
		Devices []struct {
			Name string `json:"name"`
			Back string `json:"back-file"`
		} `json:"loopdevices"`
	}
	if strings.TrimSpace(out) != "" {
		if err = json.Unmarshal([]byte(out), &list); err != nil {
			return nil, err
		}
	}
	devices := []string{}
	for _, d := range list.Devices {
		if strings.TrimSuffix(d.Back, " (deleted)") != path {
			continue
		}
		name := strings.TrimPrefix(d.Name, "/dev/")
		n, e := strconv.ParseUint(strings.TrimPrefix(name, "loop"), 10, 32)
		if !strings.HasPrefix(name, "loop") || e != nil || name != fmt.Sprintf("loop%d", n) {
			return nil, fmt.Errorf("unexpected loop device %q", d.Name)
		}
		devices = append(devices, name)
	}
	return devices, nil
}

func (h *linuxPlatform) mounts() ([]mountEntry, error) {
	out, err := h.c.run(findmnt, "--raw", "--noheadings", "--output", "SOURCE,TARGET")
	if err != nil {
		return nil, err
	}
	entries := []mountEntry{}
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) >= 2 {
			entries = append(entries, mountEntry{strings.TrimPrefix(f[0], "/dev/"), f[1]})
		}
	}
	return entries, nil
}

func (h *linuxPlatform) attachImage(path string, readOnly bool) (string, error) {
	args := []string{"--find", "--show", "--partscan"}
	if readOnly {
		args = append(args, "--read-only")
	}
	out, err := h.c.run(losetup, append(args, path)...)
	if err != nil {
		return "", err
	}
	device := strings.TrimSpace(out)
	name := strings.TrimPrefix(device, "/dev/")
	n, e := strconv.ParseUint(strings.TrimPrefix(name, "loop"), 10, 32)
	if !strings.HasPrefix(device, "/dev/loop") || e != nil || name != fmt.Sprintf("loop%d", n) {
		return "", fmt.Errorf("unexpected losetup response %q", device)
	}
	return device, nil
}

func (h *linuxPlatform) detachImage(device string) error {
	_, e := h.c.run(losetup, "--detach", "/dev/"+strings.TrimPrefix(device, "/dev/"))
	return e
}

func (h *linuxPlatform) mount(fstype, device, mountpoint string, readOnly bool) error {
	args := []string{"-t", fstype}
	if readOnly {
		opts := "ro"
		if fstype == "ext4" {
			// Never replay a guest journal from the host.
			opts += ",noload"
		}
		args = append(args, "-o", opts+",nosuid,nodev,noexec")
	} else {
		args = append(args, "-o", "nosuid,nodev,noexec")
	}
	_, e := h.c.run(linuxMnt, append(args, device, mountpoint)...)
	return e
}
func (h *linuxPlatform) unmount(mountpoint string) error {
	_, e := h.c.run(linuxUmnt, mountpoint)
	return e
}
func (h *linuxPlatform) checkUFS(string, bool) (string, error) {
	return "", fmt.Errorf("a Linux host can't check UFS file systems")
}

func (h *linuxPlatform) ext4Tools() ext4Tools { return ext4Tools{e2fsck, debugfs, depmod} }

// partitionDevice follows the kernel's names for loop devices (loop0p1) and
// udev's for ZFS volumes (disk-part1).
func (h *linuxPlatform) partitionDevice(disk string, n int) string {
	switch {
	case n == 0:
		return disk
	case strings.HasPrefix(disk, "/dev/zvol/"):
		return fmt.Sprintf("%s-part%d", disk, n)
	}
	return fmt.Sprintf("%sp%d", disk, n)
}

func (h *linuxPlatform) fsType(name string) string {
	return map[string]string{"ufs": "ufs", "ext4": "ext4", "msdos": "vfat"}[name]
}

// procProcesses verifies process identity through /proc. uid is the
// controller's user, which every helper it starts runs as.
type procProcesses struct {
	root string
	uid  int
}

func (p procProcesses) Owned(_ context.Context, pid uint32, program, identity string) bool {
	if !p.Live(pid) {
		return false
	}
	dir := filepath.Join(p.root, strconv.FormatUint(uint64(pid), 10))
	exe, e := os.Readlink(filepath.Join(dir, "exe"))
	if e != nil {
		return false
	}
	want, e := filepath.EvalSymlinks(program)
	if e != nil {
		want = program
	}
	if strings.TrimSuffix(exe, " (deleted)") != want {
		return false
	}
	// Helpers run as the controller's user (root in production).
	status, e := os.ReadFile(filepath.Join(dir, "status"))
	if e != nil || !statusUID(string(status), p.uid) {
		return false
	}
	f, e := os.Open(filepath.Join(dir, "cmdline"))
	if e != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	b, e := io.ReadAll(io.LimitReader(f, 1<<20))
	if e != nil {
		return false
	}
	return slices.Contains(strings.Split(string(b), "\x00"), identity)
}

// statusUID reports /proc/PID/status whose real and effective UIDs are uid.
func statusUID(text string, uid int) bool {
	want := strconv.Itoa(uid)
	for _, line := range strings.Split(text, "\n") {
		if rest, ok := strings.CutPrefix(line, "Uid:"); ok {
			f := strings.Fields(rest)
			return len(f) >= 2 && f[0] == want && f[1] == want
		}
	}
	return false
}

func (procProcesses) Live(pid uint32) bool    { return processLive(pid) }
func (procProcesses) Signal(pid uint32) error { return signalProcess(pid) }
