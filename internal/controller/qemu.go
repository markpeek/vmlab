package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"vmlab/internal/config"
	"vmlab/internal/flatdump"
	"vmlab/internal/model"
	"vmlab/internal/protocol"
	"vmlab/internal/qmp"
	"vmlab/internal/stats"
)

// Linux host programs, at their usrmerge locations.
const (
	ipProgram = "/usr/sbin/ip"
	losetup   = "/usr/sbin/losetup"
	findmnt   = "/usr/bin/findmnt"
	linuxMnt  = "/usr/bin/mount"
	linuxUmnt = "/usr/bin/umount"
)

// minQEMU is the oldest QEMU with -action, query-stats and -sandbox options
// as used here.
var minQEMU = [2]int{7, 2}

// dumpSerial is the virtio serial of the dump disk, so a Linux guest finds it
// as /dev/disk/by-id/virtio-vmlab-dump regardless of enumeration order.
const dumpSerial = "vmlab-dump"

// qemuHost drives QEMU with KVM through QMP, iproute2, losetup and /proc.
type qemuHost struct{ c *Controller }

func (h *qemuHost) name() string    { return config.QEMU }
func (h *qemuHost) program() string { return h.c.Config.QEMUBinary }

// private is the root-only runtime directory for QEMU's sockets.
func (h *qemuHost) private(v model.VM) string {
	return filepath.Join(h.c.runtime(v.Name), model.QEMUPrivateDir)
}
func (h *qemuHost) qmpSocket(v model.VM) string { return filepath.Join(h.private(v), "qmp.sock") }
func (h *qemuHost) eventSocket(v model.VM) string {
	return filepath.Join(h.private(v), "qmp-events.sock")
}
func (h *qemuHost) serialSocket(v model.VM) string {
	return filepath.Join(h.private(v), model.SerialSocket)
}

// vars is the VM's persistent UEFI variable store.
func (h *qemuHost) vars(v model.VM) string {
	return filepath.Join(h.c.Config.StateRoot, "nvram", v.Name+".fd")
}

func (h *qemuHost) doctor() []protocol.DoctorCheck {
	c := h.c
	paths := []string{c.Config.QEMUBinary, ipProgram, linuxMnt, linuxUmnt, c.helper(supervisorProgram), c.helper(consoleProgram)}
	if c.Config.StorageBackend == "file" {
		paths = append(paths, losetup, findmnt)
	} else {
		paths = append(paths, zfs)
	}
	checks := binaryChecks(paths...)
	checks = append(checks, optionalBinary("analyzer:crash", c.Config.Crash), optionalBinary("analyzer:kgdb", c.Config.KGDB))
	if runtime.GOOS != "linux" {
		checks = append(checks, protocol.DoctorCheck{Name: "host-os", OK: false, Detail: "qemu with KVM requires a Linux host; this is " + runtime.GOOS})
	}
	for _, dev := range []string{"/dev/kvm", "/dev/net/tun"} {
		info, e := os.Stat(dev)
		ok := e == nil && info.Mode()&os.ModeCharDevice != 0
		checks = append(checks, protocol.DoctorCheck{Name: "device:" + dev, OK: ok, Detail: map[bool]string{true: "present", false: "missing"}[ok]})
	}
	out, e := c.run(c.Config.QEMUBinary, "-version")
	version, ok := qemuVersion(out)
	detail := version
	if e != nil {
		detail = e.Error()
	} else if !ok {
		detail = fmt.Sprintf("%s; require %d.%d or later", version, minQEMU[0], minQEMU[1])
	}
	checks = append(checks, protocol.DoctorCheck{Name: "qemu-version", OK: e == nil && ok, Detail: detail})
	bridge := exists("/sys/module/bridge") || exists(filepath.Join("/sys/class/net", c.Config.Bridge))
	checks = append(checks, protocol.DoctorCheck{Name: "kernel:bridge", OK: true, Detail: map[bool]string{true: "available", false: "not loaded; loaded on demand when the lab bridge is created"}[bridge]})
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
		checks = append(checks, protocol.DoctorCheck{Name: name, OK: true, Detail: detail})
	}
	for name, p := range map[string]string{"firmware-vars": c.Config.FirmwareVars} {
		checks = append(checks, protocol.DoctorCheck{Name: name, OK: regularFile(p), Detail: p})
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
		return protocol.DoctorCheck{Name: name, OK: false, Detail: "device not present"}
	case e != nil:
		return protocol.DoctorCheck{Name: name, OK: false, Detail: "not bound to a driver; bind it to vfio-pci"}
	case filepath.Base(driver) != "vfio-pci":
		return protocol.DoctorCheck{Name: name, OK: false, Detail: "bound to " + filepath.Base(driver) + "; bind it to vfio-pci"}
	}
	return protocol.DoctorCheck{Name: name, OK: true, Detail: "bound to vfio-pci"}
}

func qemuVersion(out string) (string, bool) {
	m := regexp.MustCompile(`version ([0-9]+)\.([0-9]+)(\.[0-9]+)?`).FindStringSubmatch(out)
	if m == nil {
		return "unknown", false
	}
	major, _ := strconv.Atoi(m[1])
	minor, _ := strconv.Atoi(m[2])
	v := m[1] + "." + m[2] + m[3]
	return v, major > minQEMU[0] || major == minQEMU[0] && minor >= minQEMU[1]
}

func (h *qemuHost) capabilities() protocol.Capabilities {
	analyzers := []string{}
	if regularFile(h.c.Config.KGDB) {
		analyzers = append(analyzers, "kgdb")
	}
	if regularFile(h.c.Config.Crash) {
		analyzers = append(analyzers, "crash")
	}
	return protocol.Capabilities{Hypervisor: config.QEMU, HostOS: "linux", Storage: h.c.Config.StorageBackend, GuestOS: []string{model.FreeBSD, model.Linux}, DumpMethods: []string{model.DumpDisk, model.DumpGuestMemory, model.DumpKdump}, Analyzers: analyzers, GDBStub: true}
}

// qemuValue escapes a QEMU option value: a comma is written as two commas.
func qemuValue(s string) string { return strings.ReplaceAll(s, ",", ",,") }

func (h *qemuHost) args(v model.VM) ([]string, error) {
	c := h.c
	q := qemuValue
	// Reboots end QEMU, as they end bhyve, so a panic that reboots is
	// observed; panics pause so the crashed guest can be dumped or debugged.
	// The supervisor starts QEMU again only for a marked provisioning reboot.
	action := "reboot=shutdown,shutdown=poweroff"
	if v.DumpMethodName() == model.DumpGuestMemory {
		action += ",panic=pause"
	}
	args := []string{
		"-name", "guest=" + q(v.Name) + ",debug-threads=on",
		"-machine", "q35,accel=kvm",
		"-cpu", "host",
		"-smp", fmt.Sprint(v.CPUs),
		"-m", v.Memory,
		"-nodefaults", "-no-user-config", "-display", "none",
		"-sandbox", "on,obsolete=deny,elevateprivileges=deny,spawn=deny,resourcecontrol=deny",
		"-qmp", "unix:" + q(h.qmpSocket(v)) + ",server=on,wait=off",
		"-qmp", "unix:" + q(h.eventSocket(v)) + ",server=on,wait=off",
		// The console broker listens before QEMU starts, so no output is lost.
		"-chardev", "socket,id=serial0,path=" + q(h.serialSocket(v)) + ",server=off",
		"-serial", "chardev:serial0",
		"-action", action,
		"-drive", "if=pflash,format=raw,unit=0,readonly=on,file=" + q(c.Config.Firmware),
		"-drive", "if=pflash,format=raw,unit=1,file=" + q(h.vars(v)),
		"-drive", "if=none,id=disk0,format=raw,file=" + q(v.Disk),
		"-device", "virtio-blk-pci,drive=disk0,bus=pcie.0,addr=0x3,bootindex=1",
		"-drive", "if=none,id=dump0,format=raw,file=" + q(v.DumpDevice),
		"-device", "virtio-blk-pci,drive=dump0,bus=pcie.0,addr=0x4,serial=" + dumpSerial,
	}
	if v.Seed != "" {
		args = append(args, "-drive", "if=none,id=seed0,format=raw,readonly=on,file="+q(v.Seed), "-device", "virtio-blk-pci,drive=seed0,bus=pcie.0,addr=0x5,serial=vmlab-seed")
	}
	if v.Payload != "" {
		args = append(args, "-drive", "if=none,id=payload0,format=raw,readonly=on,file="+q(v.Payload), "-device", "virtio-blk-pci,drive=payload0,bus=pcie.0,addr=0x6,serial=vmlab-payload")
	}
	args = append(args,
		"-netdev", "tap,id=net0,ifname="+v.Tap+",script=no,downscript=no",
		"-device", "virtio-net-pci,netdev=net0,bus=pcie.0,addr=0x7,mac="+v.MAC)
	if v.DumpMethodName() == model.DumpGuestMemory {
		args = append(args, "-device", "pvpanic")
	}
	boot, e := c.linuxBoot(v)
	if e != nil {
		return nil, e
	}
	if boot.kernel != "" {
		args = append(args, "-kernel", boot.kernel, "-append", boot.cmdline)
		if boot.initrd != "" {
			args = append(args, "-initrd", boot.initrd)
		}
	}
	if v.Share9P {
		args = append(args, "-fsdev", "local,id=labshare,path="+q(c.share(v.Name))+",security_model=mapped-xattr", "-device", "virtio-9p-pci,fsdev=labshare,mount_tag=labshare,bus=pcie.0,addr=0x8")
	}
	for _, p := range v.Passthrough {
		args = append(args, "-device", "vfio-pci,host="+p)
	}
	if v.GDBPort != nil {
		args = append(args, "-gdb", fmt.Sprintf("tcp:127.0.0.1:%d", *v.GDBPort))
	}
	if v.TPM != "" {
		// QEMU initialises the swtpm the supervisor starts first through its
		// control channel.
		args = append(args, "-chardev", "socket,id=chrtpm,path="+q(c.tpmSocket(v.Name)), "-tpmdev", "emulator,id=tpm0,chardev=chrtpm", "-device", "tpm-crb,tpmdev=tpm0")
	}
	return args, nil
}

func (h *qemuHost) supervisorFlags(v model.VM) []string {
	return append([]string{"--qmp-events", h.eventSocket(v)}, rebootFlags(h.c, v)...)
}
func (h *qemuHost) consoleFlags(v model.VM) []string {
	return []string{"--serial-socket", h.serialSocket(v)}
}

// beforeStart creates the private socket directory and the VM's UEFI
// variable store. QEMU binds its QMP sockets with umask permissions, so they
// must never be in the group-traversable runtime directory itself.
func (h *qemuHost) beforeStart(v model.VM) error {
	dir := h.private(v)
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
	if e = os.Chmod(dir, 0700); e != nil {
		return e
	}
	if exists(h.vars(v)) {
		return nil
	}
	if e = os.MkdirAll(filepath.Dir(h.vars(v)), 0700); e != nil {
		return e
	}
	in, e := os.Open(h.c.Config.FirmwareVars)
	if e != nil {
		if h.c.Config.DryRun {
			return nil
		}
		return e
	}
	defer func() { _ = in.Close() }()
	_, _, e = copyFrom(in, h.vars(v))
	return e
}

// qmp runs fn on a fresh connection to the VM's control socket.
func (h *qemuHost) qmp(v model.VM, timeout time.Duration, fn func(context.Context, *qmp.Client) error) error {
	if h.c.Config.DryRun {
		return nil
	}
	ctx, cancel := context.WithTimeout(h.c.ctx, timeout)
	defer cancel()
	client, e := qmp.Dial(ctx, h.qmpSocket(v))
	if e != nil {
		return e
	}
	defer func() { _ = client.Close() }()
	return fn(ctx, client)
}

func (h *qemuHost) command(v model.VM, name string, args any) error {
	return h.qmp(v, 10*time.Second, func(ctx context.Context, c *qmp.Client) error {
		_, e := c.Execute(ctx, name, args)
		return e
	})
}

func (h *qemuHost) reset(v model.VM) error       { return h.command(v, "system_reset", nil) }
func (h *qemuHost) powerOff(v model.VM) error    { return h.command(v, "quit", nil) }
func (h *qemuHost) requestStop(v model.VM) error { return h.command(v, "system_powerdown", nil) }
func (h *qemuHost) release(model.VM) error       { return nil }

func (h *qemuHost) guestState(v model.VM) string {
	state := ""
	_ = h.qmp(v, 3*time.Second, func(ctx context.Context, c *qmp.Client) error {
		s, e := c.QueryStatus(ctx)
		state = s.Status
		return e
	})
	return state
}

func (h *qemuHost) stats(v model.VM) (stats.VMStats, error) {
	out := stats.VMStats{Name: v.Name, VCPUs: []stats.VCPUStats{}}
	if h.c.Config.DryRun {
		return out, nil
	}
	var raw json.RawMessage
	e := h.qmp(v, 5*time.Second, func(ctx context.Context, c *qmp.Client) error {
		var e error
		raw, e = c.Execute(ctx, "query-stats", map[string]any{"target": "vcpu"})
		return e
	})
	if e != nil {
		return out, e
	}
	return qemuStats(v.Name, raw, h.c.Clock.Now())
}

// qemuStats converts query-stats results to the controller's statistics
// shape; histogram values are omitted.
func qemuStats(name string, raw json.RawMessage, now time.Time) (stats.VMStats, error) {
	var result []struct {
		Provider string `json:"provider"`
		QOMPath  string `json:"qom-path"`
		Stats    []struct {
			Name  string          `json:"name"`
			Value json.RawMessage `json:"value"`
		} `json:"stats"`
	}
	out := stats.VMStats{Name: name, VCPUs: []stats.VCPUStats{}}
	if e := json.Unmarshal(raw, &result); e != nil {
		return out, e
	}
	sample := stats.SampleTime{Seconds: now.Unix(), Microseconds: int64(now.Nanosecond() / 1000)}
	for i, r := range result {
		v := stats.VCPUStats{ID: uint16(i), SampledAt: sample, Counters: []stats.Counter{}}
		for j, s := range r.Stats {
			var n uint64
			if json.Unmarshal(s.Value, &n) == nil {
				v.Counters = append(v.Counters, stats.Counter{Index: uint64(j), Description: r.Provider + ":" + s.Name, Value: n})
			}
		}
		out.VCPUs = append(out.VCPUs, v)
	}
	return out, nil
}

func (h *qemuHost) dumpMemory(v model.VM, path string) error {
	if h.c.Config.DryRun {
		return os.WriteFile(path, []byte("KDUMP   dry run"), 0640)
	}
	// Large guests take minutes to dump; QEMU replies when it is complete.
	// QEMU 8.2 and later write a seekable kdump that crash reads directly;
	// older releases write makedumpfile's flattened format, reassembled here.
	return h.qmp(v, 30*time.Minute, func(ctx context.Context, c *qmp.Client) error {
		dump := func(format, file string) error {
			_, e := c.Execute(ctx, "dump-guest-memory", map[string]any{"paging": false, "protocol": "file:" + file, "format": format})
			return e
		}
		e := dump("kdump-raw-zlib", path)
		var qe *qmp.Error
		if !errors.As(e, &qe) || qe.Class != "GenericError" || !strings.Contains(qe.Desc, "kdump-raw-zlib") {
			return e
		}
		flat := path + ".flat"
		if e = dump("kdump-zlib", flat); e != nil {
			return e
		}
		defer func() { _ = os.Remove(flat) }()
		return flatdump.Reassemble(flat, path)
	})
}

type ipLink struct {
	Name   string `json:"ifname"`
	Alias  string `json:"ifalias"`
	Master string `json:"master"`
}

func (h *qemuHost) links(args ...string) ([]ipLink, error) {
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

func (h *qemuHost) hostTaps() (map[uint16]bool, error) {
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

func (h *qemuHost) link(name string) (ipLink, bool) {
	links, e := h.links("-d", "link", "show", "dev", name)
	if e != nil || len(links) != 1 || links[0].Name != name {
		return ipLink{}, false
	}
	return links[0], true
}

// tapOwnedLinux mirrors tapOwned: an owner alias for v, or no alias and
// membership of the lab bridge.
func (h *qemuHost) tapOwned(v model.VM, tap ipLink) bool {
	switch tap.Alias {
	case tapOwnerPrefix + v.Name, legacyTapOwnerPrefix + v.Name:
		return true
	case "":
		return tap.Master == h.c.Config.Bridge
	}
	return false
}

func (h *qemuHost) destroyTap(tap string) error {
	_, e := h.c.run(ipProgram, "link", "del", "dev", tap)
	return e
}

func (h *qemuHost) network(v model.VM) (createdTap bool, err error) {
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

func (h *qemuHost) releaseTap(v model.VM) error {
	if h.c.Config.DryRun {
		return nil
	}
	tap, ok := h.link(v.Tap)
	if ok && h.tapOwned(v, tap) {
		return h.destroyTap(v.Tap)
	}
	return nil
}

func (h *qemuHost) attachedImages(path string) ([]string, error) {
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

func (h *qemuHost) mounts() ([]mountEntry, error) {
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

func (h *qemuHost) attachImage(path string, readOnly bool) (string, error) {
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

func (h *qemuHost) detachImage(device string) error {
	_, e := h.c.run(losetup, "--detach", "/dev/"+strings.TrimPrefix(device, "/dev/"))
	return e
}

func (h *qemuHost) mount(fstype, device, mountpoint string, readOnly bool) error {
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
func (h *qemuHost) unmount(mountpoint string) error {
	_, e := h.c.run(linuxUmnt, mountpoint)
	return e
}
func (h *qemuHost) fsType(name string) string {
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
