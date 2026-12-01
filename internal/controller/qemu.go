package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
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

// minQEMU is the oldest QEMU with -action, query-stats and -sandbox options
// as used here.
var minQEMU = [2]int{7, 2}

// dumpSerial is the virtio serial of the dump disk, so a Linux guest finds it
// as /dev/disk/by-id/virtio-vmlab-dump regardless of enumeration order.
const dumpSerial = "vmlab-dump"

// qemuEngine drives QEMU through QMP: with KVM as a Linux host's native
// hypervisor, or emulating guests of another architecture on any host.
type qemuEngine struct{ c *Controller }

func (h *qemuEngine) name() string { return config.QEMU }
func (h *qemuEngine) program(v model.VM) string {
	return h.machine(v).binary
}

// features: an emulated VM has no 9P share, passthrough or TPM, to keep what
// a guest can reach small where emulation is the only barrier, and QEMU
// reports statistics only for KVM.
func (h *qemuEngine) features(v model.VM) features {
	return features{
		share9P:     !v.Emulated,
		passthrough: !v.Emulated,
		tpm:         !v.Emulated,
		stats:       !v.Emulated,
	}
}

// machine is how QEMU runs a VM: its program, UEFI firmware, and machine,
// accelerator and CPU arguments.
type machine struct {
	binary, firmware, vars string
	args                   []string
}

// emulatedMachines are the machine arguments of each emulated architecture.
var emulatedMachines = map[string][]string{
	model.ARM64: {"-machine", "virt,gic-version=3", "-accel", "tcg,thread=multi", "-cpu", "cortex-a72"},
}

func (h *qemuEngine) machine(v model.VM) machine {
	c := h.c.Config
	if v.Emulated {
		return machine{c.ARM64QEMUBinary, c.ARM64Firmware, c.ARM64FirmwareVars, emulatedMachines[v.Arch()]}
	}
	return machine{c.QEMUBinary, c.Firmware, c.FirmwareVars, []string{"-machine", "q35,accel=kvm", "-cpu", "host"}}
}

// private is the root-only runtime directory for QEMU's sockets.
func (h *qemuEngine) private(v model.VM) string {
	return filepath.Join(h.c.runtime(v.Name), model.QEMUPrivateDir)
}
func (h *qemuEngine) qmpSocket(v model.VM) string { return filepath.Join(h.private(v), "qmp.sock") }
func (h *qemuEngine) eventSocket(v model.VM) string {
	return filepath.Join(h.private(v), "qmp-events.sock")
}
func (h *qemuEngine) serialSocket(v model.VM) string {
	return filepath.Join(h.private(v), model.SerialSocket)
}

// vars is the VM's persistent UEFI variable store.
func (h *qemuEngine) vars(v model.VM) string {
	return filepath.Join(h.c.Config.StateRoot, "nvram", v.Name+".fd")
}

func (h *qemuEngine) doctor() []protocol.DoctorCheck {
	c := h.c
	checks := binaryChecks(c.Config.QEMUBinary)
	if runtime.GOOS != "linux" {
		checks = append(checks, protocol.DoctorCheck{
			Name:   "host-os",
			OK:     false,
			Detail: "qemu with KVM requires a Linux host; this is " + runtime.GOOS,
		})
	}
	checks = append(checks, deviceChecks("/dev/kvm")...)
	checks = append(checks, h.versionCheck("qemu-version", c.Config.QEMUBinary))
	return append(checks, protocol.DoctorCheck{
		Name:   "firmware-vars",
		OK:     regularFile(c.Config.FirmwareVars),
		Detail: c.Config.FirmwareVars,
	})
}

func (h *qemuEngine) versionCheck(name, program string) protocol.DoctorCheck {
	out, e := h.c.run(program, "-version")
	version, ok := qemuVersion(out)
	detail := version
	if e != nil {
		detail = e.Error()
	} else if !ok {
		detail = fmt.Sprintf("%s; require %d.%d or later", version, minQEMU[0], minQEMU[1])
	}
	return protocol.DoctorCheck{
		Name:   name,
		OK:     e == nil && ok,
		Detail: detail,
	}
}

// emulationDoctor checks what emulated guests need.
func (h *qemuEngine) emulationDoctor() []protocol.DoctorCheck {
	c := h.c.Config
	checks := append(binaryChecks(c.ARM64QEMUBinary), h.versionCheck("emulation:arm64", c.ARM64QEMUBinary))
	for name, p := range map[string]string{"emulation:arm64-firmware": c.ARM64Firmware, "emulation:arm64-firmware-vars": c.ARM64FirmwareVars} {
		checks = append(checks, protocol.DoctorCheck{
			Name:   name,
			OK:     regularFile(p),
			Detail: p,
		})
	}
	return append(checks, protocol.DoctorCheck{
		Name:   "emulation:isolation",
		OK:     true,
		Detail: "allow_emulation is set: QEMU does not treat emulation as a security boundary; run only trusted kernels in emulated VMs",
		Warn:   true,
	})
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

func (h *qemuEngine) capabilities() protocol.Capabilities {
	return protocol.Capabilities{
		Hypervisor:  config.QEMU,
		GuestOS:     []string{model.FreeBSD, model.Linux},
		DumpMethods: []string{model.DumpDisk, model.DumpGuestMemory, model.DumpKdump},
		GDBStub:     true,
	}
}

// qemuValue escapes a QEMU option value: a comma is written as two commas.
func qemuValue(s string) string { return strings.ReplaceAll(s, ",", ",,") }

func (h *qemuEngine) args(v model.VM) ([]string, error) {
	c := h.c
	q := qemuValue
	// Reboots end QEMU, as they end bhyve, so a panic that reboots is
	// observed; panics pause so the crashed guest can be dumped or debugged.
	// The supervisor starts QEMU again only for a marked provisioning reboot.
	action := "reboot=shutdown,shutdown=poweroff"
	if v.DumpMethodName() == model.DumpGuestMemory {
		action += ",panic=pause"
	}
	m := h.machine(v)
	if len(m.args) == 0 {
		return nil, fmt.Errorf("no QEMU machine for %s", v.Arch())
	}
	args := append([]string{"-name", "guest=" + q(v.Name) + ",debug-threads=on"}, m.args...)
	args = append(args,
		"-smp", fmt.Sprint(v.CPUs),
		"-m", v.Memory,
		"-nodefaults", "-no-user-config", "-display", "none")
	if c.platform.seccomp() {
		args = append(args, "-sandbox", "on,obsolete=deny,elevateprivileges=deny,spawn=deny,resourcecontrol=deny")
	}
	args = append(args,
		"-qmp", "unix:"+q(h.qmpSocket(v))+",server=on,wait=off",
		"-qmp", "unix:"+q(h.eventSocket(v))+",server=on,wait=off",
		// The console broker listens before QEMU starts, so no output is lost.
		"-chardev", "socket,id=serial0,path="+q(h.serialSocket(v))+",server=off",
		"-serial", "chardev:serial0",
		"-action", action,
		"-drive", "if=pflash,format=raw,unit=0,readonly=on,file="+q(m.firmware),
		"-drive", "if=pflash,format=raw,unit=1,file="+q(h.vars(v)),
		"-drive", "if=none,id=disk0,format=raw,file="+q(v.Disk),
		"-device", "virtio-blk-pci,drive=disk0,bus=pcie.0,addr=0x3,bootindex=1",
		"-drive", "if=none,id=dump0,format=raw,file="+q(v.DumpDevice),
		"-device", "virtio-blk-pci,drive=dump0,bus=pcie.0,addr=0x4,serial="+dumpSerial)
	if v.Seed != "" {
		args = append(args, "-drive", "if=none,id=seed0,format=raw,readonly=on,file="+q(v.Seed), "-device", "virtio-blk-pci,drive=seed0,bus=pcie.0,addr=0x5,serial=vmlab-seed")
	}
	if v.Payload != "" {
		args = append(args, "-drive", "if=none,id=payload0,format=raw,readonly=on,file="+q(v.Payload), "-device", "virtio-blk-pci,drive=payload0,bus=pcie.0,addr=0x6,serial=vmlab-payload")
	}
	for i, path := range c.dataDiskPaths(v) {
		id := dataDiskName(i)
		args = append(args, "-drive", "if=none,id="+id+",format=raw,file="+q(path), "-device", fmt.Sprintf("virtio-blk-pci,drive=%s,bus=pcie.0,addr=0x%x,serial=%s", id, 0x10+i, dataDiskSerial(i)))
	}
	nic := "virtio-net-pci,netdev=net0,bus=pcie.0,addr=0x7,mac=" + v.MAC
	if v.Emulated {
		// The card's option ROM is x86 code, which other firmware rejects.
		nic += ",romfile="
	}
	args = append(args,
		"-netdev", "tap,id=net0,ifname="+v.Tap+",script=no,downscript=no",
		"-device", nic)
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

func (h *qemuEngine) supervisorFlags(v model.VM) []string {
	return append([]string{"--qmp-events", h.eventSocket(v)}, rebootFlags(h.c, v)...)
}
func (h *qemuEngine) consoleFlags(v model.VM) []string {
	return []string{"--serial-socket", h.serialSocket(v)}
}

// beforeStart creates the private socket directory and the VM's UEFI
// variable store. QEMU binds its QMP sockets with umask permissions, so they
// must never be in the group-traversable runtime directory itself.
func (h *qemuEngine) beforeStart(v model.VM) error {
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
	in, e := os.Open(h.machine(v).vars)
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
func (h *qemuEngine) qmp(v model.VM, timeout time.Duration, fn func(context.Context, *qmp.Client) error) error {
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

func (h *qemuEngine) command(v model.VM, name string, args any) error {
	return h.qmp(v, 10*time.Second, func(ctx context.Context, c *qmp.Client) error {
		_, e := c.Execute(ctx, name, args)
		return e
	})
}

func (h *qemuEngine) reset(v model.VM) error       { return h.command(v, "system_reset", nil) }
func (h *qemuEngine) powerOff(v model.VM) error    { return h.command(v, "quit", nil) }
func (h *qemuEngine) requestStop(v model.VM) error { return h.command(v, "system_powerdown", nil) }
func (h *qemuEngine) release(model.VM) error       { return nil }

func (h *qemuEngine) guestState(v model.VM) string {
	state := ""
	_ = h.qmp(v, 3*time.Second, func(ctx context.Context, c *qmp.Client) error {
		s, e := c.QueryStatus(ctx)
		state = s.Status
		return e
	})
	return state
}

func (h *qemuEngine) stats(v model.VM) (stats.VMStats, error) {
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
		v := stats.VCPUStats{
			ID:        uint16(i),
			SampledAt: sample,
			Counters:  []stats.Counter{},
		}
		for j, s := range r.Stats {
			var n uint64
			if json.Unmarshal(s.Value, &n) == nil {
				v.Counters = append(v.Counters, stats.Counter{
					Index:       uint64(j),
					Description: r.Provider + ":" + s.Name,
					Value:       n,
				})
			}
		}
		out.VCPUs = append(out.VCPUs, v)
	}
	return out, nil
}

func (h *qemuEngine) dumpMemory(v model.VM, path string) error {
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
		limit, e := dumpLimit(v)
		if e != nil {
			return e
		}
		return flatdump.Reassemble(flat, path, limit)
	})
}
