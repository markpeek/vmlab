package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
func (h *qemuEngine) program(vm model.VM) string {
	return h.machine(vm).binary
}

// features: an emulated VM has no passthrough or TPM, to keep what a guest
// can reach small where emulation is the only barrier, and QEMU reports
// statistics only for KVM. It can have a 9P share, served by QEMU's own 9P
// server, so a guest's 9P client can be tried against a second server.
func (h *qemuEngine) features(vm model.VM) features {
	return features{
		share9P:     true,
		passthrough: !vm.Emulated,
		tpm:         !vm.Emulated,
		stats:       !vm.Emulated,
	}
}

// machine is how QEMU runs a VM: its program, UEFI firmware, and machine,
// accelerator and CPU arguments.
type machine struct {
	binary, firmware, vars string
	args                   []string
}

// emulatedMachines are the machine arguments of each emulated architecture.
// An emulated amd64 guest gets the q35 machine KVM guests have, with every
// CPU feature QEMU's emulation offers.
var emulatedMachines = map[string][]string{
	model.AMD64: {"-machine", "q35", "-accel", "tcg,thread=multi", "-cpu", "max"},
	model.ARM64: {"-machine", "virt,gic-version=3", "-accel", "tcg,thread=multi", "-cpu", "cortex-a72"},
}

func (h *qemuEngine) machine(vm model.VM) machine {
	c := h.c.Config
	if vm.Emulated {
		e := c.Emulator(vm.Arch())
		return machine{e.Binary, e.Firmware, e.FirmwareVars, emulatedMachines[vm.Arch()]}
	}
	return machine{c.QEMUBinary, c.Firmware, c.FirmwareVars, []string{"-machine", "q35,accel=kvm", "-cpu", "host"}}
}

// private is the root-only runtime directory for QEMU's sockets.
func (h *qemuEngine) private(vm model.VM) string {
	return filepath.Join(h.c.runtime(vm.Name), model.QEMUPrivateDir)
}
func (h *qemuEngine) qmpSocket(vm model.VM) string { return filepath.Join(h.private(vm), "qmp.sock") }
func (h *qemuEngine) eventSocket(vm model.VM) string {
	return filepath.Join(h.private(vm), "qmp-events.sock")
}
func (h *qemuEngine) serialSocket(vm model.VM) string {
	return filepath.Join(h.private(vm), model.SerialSocket)
}

// vars is the VM's persistent UEFI variable store.
func (h *qemuEngine) vars(vm model.VM) string { return h.c.uefiVars(vm) }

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
	out, err := h.c.run(program, "-version")
	version, ok := qemuVersion(out)
	detail := version
	if err != nil {
		detail = err.Error()
	} else if !ok {
		detail = fmt.Sprintf("%s; require %d.%d or later", version, minQEMU[0], minQEMU[1])
	}
	return protocol.DoctorCheck{
		Name:   name,
		OK:     err == nil && ok,
		Detail: detail,
	}
}

// emulationDoctor checks what emulated guests need, for each architecture
// QEMU emulates.
func (h *qemuEngine) emulationDoctor() []protocol.DoctorCheck {
	checks := []protocol.DoctorCheck{}
	for _, arch := range model.Arches {
		if _, ok := emulatedMachines[arch]; !ok {
			continue
		}
		e := h.c.Config.Emulator(arch)
		checks = append(checks, binaryChecks(e.Binary)...)
		checks = append(checks, h.versionCheck("emulation:"+arch, e.Binary))
		for _, f := range []struct{ name, path string }{{"-firmware", e.Firmware}, {"-firmware-vars", e.FirmwareVars}} {
			checks = append(checks, protocol.DoctorCheck{
				Name:   "emulation:" + arch + f.name,
				OK:     regularFile(f.path),
				Detail: f.path,
			})
		}
	}
	if h.c.Config.Emulated9P == config.Passthrough && h.c.Config.Hypervisor == config.Bhyve {
		checks = append(checks, h.passthroughCheck())
	}
	return append(checks, protocol.DoctorCheck{
		Name:   "emulation:isolation",
		OK:     true,
		Detail: "allow_emulation is set: QEMU does not treat emulation as a security boundary; run only trusted kernels in emulated VMs",
		Warn:   true,
	})
}

// procFDChmod is in a QEMU that sets a 9P file's mode by chmod on
// /proc/self/fd/N, which FreeBSD lacks.
const procFDChmod = "/proc/self/fd/%d"

// passthroughCheck reports whether each emulator QEMU can serve a
// passthrough 9P share on this FreeBSD host: one built without the fix
// fails every create in the share.
func (h *qemuEngine) passthroughCheck() protocol.DoctorCheck {
	check := protocol.DoctorCheck{
		Name:   "emulation:9p",
		OK:     true,
		Detail: "passthrough",
	}
	seen := map[string]bool{}
	for _, arch := range model.Arches {
		binary := h.c.Config.Emulator(arch).Binary
		if binary == "" || seen[binary] {
			continue
		}
		seen[binary] = true
		found, err := fileContains(binary, []byte(procFDChmod))
		switch {
		case err != nil:
			check.OK, check.Detail = false, fmt.Sprintf("can't read %s: %v", binary, err)
		case found:
			check.OK, check.Detail = false, binary+" sets 9P modes through /proc/self/fd, which FreeBSD lacks, so emulated VMs can't create files in their shares; install a QEMU with the fix or set emulated_9p = \""+config.MappedXattr+"\""
		}
		if !check.OK {
			return check
		}
	}
	return check
}

// fileContains reports whether the file at path contains needle, reading
// it in pieces, since a QEMU binary is tens of megabytes.
func fileContains(path string, needle []byte) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	buf := make([]byte, 1<<20+len(needle))
	kept, n := 0, 0
	for {
		n, err = io.ReadFull(f, buf[kept:])
		if bytes.Contains(buf[:kept+n], needle) {
			return true, nil
		}
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		// Keep the end, in case needle spans two pieces.
		kept = copy(buf, buf[kept+n-(len(needle)-1):kept+n])
	}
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

func (h *qemuEngine) args(vm model.VM) ([]string, error) {
	c := h.c
	quote := qemuValue
	// Reboots end QEMU, as they end bhyve, so a panic that reboots is
	// observed; panics pause so the crashed guest can be dumped or debugged.
	// The supervisor starts QEMU again only for a marked provisioning reboot.
	action := "reboot=shutdown,shutdown=poweroff"
	if vm.DumpMethodName() == model.DumpGuestMemory {
		action += ",panic=pause"
	}
	board := h.machine(vm)
	if len(board.args) == 0 {
		return nil, fmt.Errorf("no QEMU machine for %s", vm.Arch())
	}
	args := append([]string{"-name", "guest=" + quote(vm.Name) + ",debug-threads=on"}, board.args...)
	args = append(args,
		"-smp", fmt.Sprint(vm.CPUs),
		"-m", vm.Memory,
		"-nodefaults", "-no-user-config", "-display", "none")
	if c.platform.seccomp() {
		args = append(args, "-sandbox", "on,obsolete=deny,elevateprivileges=deny,spawn=deny,resourcecontrol=deny")
	}
	args = append(args,
		"-qmp", "unix:"+quote(h.qmpSocket(vm))+",server=on,wait=off",
		"-qmp", "unix:"+quote(h.eventSocket(vm))+",server=on,wait=off",
		// The console broker listens before QEMU starts, so no output is lost.
		"-chardev", "socket,id=serial0,path="+quote(h.serialSocket(vm))+",server=off",
		"-serial", "chardev:serial0",
		"-action", action,
		"-drive", "if=pflash,format=raw,unit=0,readonly=on,file="+quote(board.firmware),
		"-drive", "if=pflash,format=raw,unit=1,file="+quote(h.vars(vm)),
		"-drive", "if=none,id=disk0,format=raw,file="+quote(vm.Disk),
		"-device", "virtio-blk-pci,drive=disk0,bus=pcie.0,addr=0x3,bootindex=1",
		"-drive", "if=none,id=dump0,format=raw,file="+quote(vm.DumpDevice),
		"-device", "virtio-blk-pci,drive=dump0,bus=pcie.0,addr=0x4,serial="+dumpSerial)
	if vm.Seed != "" {
		args = append(args, "-drive", "if=none,id=seed0,format=raw,readonly=on,file="+quote(vm.Seed), "-device", "virtio-blk-pci,drive=seed0,bus=pcie.0,addr=0x5,serial=vmlab-seed")
	}
	if vm.Payload != "" {
		args = append(args, "-drive", "if=none,id=payload0,format=raw,readonly=on,file="+quote(vm.Payload), "-device", "virtio-blk-pci,drive=payload0,bus=pcie.0,addr=0x6,serial=vmlab-payload")
	}
	for i, path := range c.dataDiskPaths(vm) {
		id := dataDiskName(i)
		args = append(args, "-drive", "if=none,id="+id+",format=raw,file="+quote(path), "-device", fmt.Sprintf("virtio-blk-pci,drive=%s,bus=pcie.0,addr=0x%x,serial=%s", id, 0x10+i, dataDiskSerial(i)))
	}
	// The card's option ROM is x86 code, which other firmware rejects.
	noROM := vm.Emulated && vm.Arch() != model.AMD64
	nic := "virtio-net-pci,netdev=net0,bus=pcie.0,addr=0x7,mac=" + vm.MAC
	if noROM {
		nic += ",romfile="
	}
	args = append(args,
		"-netdev", "tap,id=net0,ifname="+vm.Tap+",script=no,downscript=no",
		"-device", nic)
	// QEMU's own slirp runs as root inside QEMU, beyond any firewall rule,
	// so outbound guests here have only bridge mode's tap.
	if c.bridgedOutbound(vm) {
		outbound := "virtio-net-pci,netdev=net1,bus=pcie.0,addr=0x9,mac=" + outboundMAC(vm)
		if noROM {
			outbound += ",romfile="
		}
		args = append(args,
			"-netdev", "tap,id=net1,ifname="+outboundTap(vm)+",script=no,downscript=no",
			"-device", outbound)
	}
	if vm.DumpMethodName() == model.DumpGuestMemory {
		args = append(args, "-device", "pvpanic")
	}
	boot, err := c.linuxBoot(vm)
	if err != nil {
		return nil, err
	}
	if boot.kernel != "" {
		args = append(args, "-kernel", boot.kernel, "-append", boot.cmdline)
		if boot.initrd != "" {
			args = append(args, "-initrd", boot.initrd)
		}
	}
	if vm.Share9P {
		// emulated_9p = passthrough lets an emulated VM's share match
		// bhyve's lib9p, which applies the guest's owners and modes to the
		// host files, for comparing the two servers. It isn't the default
		// because stock QEMU on FreeBSD sets modes through /proc/self/fd,
		// which FreeBSD lacks, so creating any file fails. mapped-xattr
		// keeps owners and modes in user.virtfs.* attributes instead; on
		// FreeBSD it loses group changes, and it stores a symlink as a
		// regular file.
		security := config.MappedXattr
		if vm.Emulated && c.Config.Emulated9P == config.Passthrough {
			security = config.Passthrough
		}
		args = append(args, "-fsdev", "local,id=labshare,path="+quote(c.share(vm.Name))+",security_model="+security, "-device", "virtio-9p-pci,fsdev=labshare,mount_tag=labshare,bus=pcie.0,addr=0x8")
	}
	for _, p := range vm.Passthrough {
		args = append(args, "-device", "vfio-pci,host="+p)
	}
	if vm.GDBPort != nil {
		args = append(args, "-gdb", fmt.Sprintf("tcp:127.0.0.1:%d", *vm.GDBPort))
	}
	if vm.TPM != "" {
		// QEMU initialises the swtpm the supervisor starts first through its
		// control channel.
		args = append(args, "-chardev", "socket,id=chrtpm,path="+quote(c.tpmSocket(vm.Name)), "-tpmdev", "emulator,id=tpm0,chardev=chrtpm", "-device", "tpm-crb,tpmdev=tpm0")
	}
	return args, nil
}

func (h *qemuEngine) supervisorFlags(vm model.VM) []string {
	return append([]string{"--qmp-events", h.eventSocket(vm)}, rebootFlags(h.c, vm)...)
}
func (h *qemuEngine) consoleFlags(vm model.VM) []string {
	return []string{"--serial-socket", h.serialSocket(vm)}
}

// beforeStart creates the private socket directory and the VM's UEFI
// variable store. QEMU binds its QMP sockets with umask permissions, so they
// must never be in the group-traversable runtime directory itself.
func (h *qemuEngine) beforeStart(vm model.VM) error {
	dir := h.private(vm)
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
	if err = os.Chmod(dir, 0700); err != nil {
		return err
	}
	return h.c.ensureUEFIVars(vm)
}

// qmp runs fn on a fresh connection to the VM's control socket.
func (h *qemuEngine) qmp(vm model.VM, timeout time.Duration, fn func(context.Context, *qmp.Client) error) error {
	if h.c.Config.DryRun {
		return nil
	}
	ctx, cancel := context.WithTimeout(h.c.ctx, timeout)
	defer cancel()
	client, err := qmp.Dial(ctx, h.qmpSocket(vm))
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()
	return fn(ctx, client)
}

func (h *qemuEngine) command(vm model.VM, name string, args any) error {
	return h.qmp(vm, 10*time.Second, func(ctx context.Context, c *qmp.Client) error {
		_, err := c.Execute(ctx, name, args)
		return err
	})
}

func (h *qemuEngine) reset(vm model.VM) error       { return h.command(vm, "system_reset", nil) }
func (h *qemuEngine) powerOff(vm model.VM) error    { return h.command(vm, "quit", nil) }
func (h *qemuEngine) requestStop(vm model.VM) error { return h.command(vm, "system_powerdown", nil) }
func (h *qemuEngine) release(model.VM) error        { return nil }

func (h *qemuEngine) guestState(vm model.VM) string {
	state := ""
	_ = h.qmp(vm, 3*time.Second, func(ctx context.Context, c *qmp.Client) error {
		s, err := c.QueryStatus(ctx)
		state = s.Status
		return err
	})
	return state
}

func (h *qemuEngine) stats(vm model.VM) (stats.VMStats, error) {
	out := stats.VMStats{Name: vm.Name, VCPUs: []stats.VCPUStats{}}
	if h.c.Config.DryRun {
		return out, nil
	}
	var raw json.RawMessage
	err := h.qmp(vm, 5*time.Second, func(ctx context.Context, c *qmp.Client) error {
		var err error
		raw, err = c.Execute(ctx, "query-stats", map[string]any{"target": "vcpu"})
		return err
	})
	if err != nil {
		return out, err
	}
	return qemuStats(vm.Name, raw, h.c.Clock.Now())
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
	if err := json.Unmarshal(raw, &result); err != nil {
		return out, err
	}
	sample := stats.SampleTime{Seconds: now.Unix(), Microseconds: int64(now.Nanosecond() / 1000)}
	for i, provider := range result {
		vcpu := stats.VCPUStats{
			ID:        uint16(i),
			SampledAt: sample,
			Counters:  []stats.Counter{},
		}
		for j, s := range provider.Stats {
			var n uint64
			if json.Unmarshal(s.Value, &n) == nil {
				vcpu.Counters = append(vcpu.Counters, stats.Counter{
					Index:       uint64(j),
					Description: provider.Provider + ":" + s.Name,
					Value:       n,
				})
			}
		}
		out.VCPUs = append(out.VCPUs, vcpu)
	}
	return out, nil
}

func (h *qemuEngine) dumpMemory(vm model.VM, path string) error {
	if h.c.Config.DryRun {
		return os.WriteFile(path, []byte("KDUMP   dry run"), 0640)
	}
	// Large guests take minutes to dump; QEMU replies when it is complete.
	// QEMU 8.2 and later write a seekable kdump that crash reads directly;
	// older releases write makedumpfile's flattened format, reassembled here.
	return h.qmp(vm, 30*time.Minute, func(ctx context.Context, c *qmp.Client) error {
		dump := func(format, file string) error {
			_, err := c.Execute(ctx, "dump-guest-memory", map[string]any{"paging": false, "protocol": "file:" + file, "format": format})
			return err
		}
		err := dump("kdump-raw-zlib", path)
		var qe *qmp.Error
		if !errors.As(err, &qe) || qe.Class != "GenericError" || !strings.Contains(qe.Desc, "kdump-raw-zlib") {
			return err
		}
		flat := path + ".flat"
		if err = dump("kdump-zlib", flat); err != nil {
			return err
		}
		defer func() { _ = os.Remove(flat) }()
		limit, err := dumpLimit(vm)
		if err != nil {
			return err
		}
		return flatdump.Reassemble(flat, path, limit)
	})
}
