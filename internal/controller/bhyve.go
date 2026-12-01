package controller

import (
	"fmt"
	"path/filepath"
	"runtime"
	"strings"

	"vmlab/internal/config"
	"vmlab/internal/model"
	"vmlab/internal/protocol"
	"vmlab/internal/stats"
)

// bhyve programs.
const (
	bhyve     = "/usr/sbin/bhyve"
	bhyvectl  = "/usr/sbin/bhyvectl"
	bhyveload = "/usr/sbin/bhyveload"
	sysctl    = "/sbin/sysctl"
)

// bhyveEngine drives bhyve, which runs only on FreeBSD.
type bhyveEngine struct{ c *Controller }

func (h *bhyveEngine) name() string            { return config.Bhyve }
func (h *bhyveEngine) program(model.VM) string { return bhyve }
func (h *bhyveEngine) features(v model.VM) features {
	// An i386 guest's TPM is untested.
	return features{
		share9P:     true,
		passthrough: true,
		tpm:         !loaderBoot(v),
		stats:       true,
	}
}

// loaderBoot reports whether bhyveload loads v's kernel instead of UEFI
// firmware: bhyve's firmware is 64-bit, and an i386 kernel can't boot from
// UEFI.
func loaderBoot(v model.VM) bool {
	return v.Hypervisor() == config.Bhyve && v.Arch() == model.I386
}

func (h *bhyveEngine) doctor() []protocol.DoctorCheck {
	checks := binaryChecks(bhyve, bhyvectl, bhyveload)
	if runtime.GOOS != "freebsd" {
		checks = append(checks, protocol.DoctorCheck{
			Name:   "host-os",
			OK:     false,
			Detail: "bhyve requires a FreeBSD host; this is " + runtime.GOOS,
		})
	}
	return append(checks, h.c.kernelChecks("vmm", "nmdm")...)
}

func (h *bhyveEngine) capabilities() protocol.Capabilities {
	return protocol.Capabilities{
		Hypervisor:  config.Bhyve,
		GuestOS:     []string{model.FreeBSD, model.Linux},
		DumpMethods: []string{model.DumpDisk, model.DumpKdump},
		GDBStub:     true,
	}
}

func (h *bhyveEngine) args(v model.VM) ([]string, error) {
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
	args := []string{"-c", fmt.Sprint(v.CPUs), "-m", v.Memory, "-u", "-H", "-P", "-D", "-s", "0,hostbridge", "-s", "2,virtio-blk," + v.Disk, "-s", "3,virtio-blk," + dump, "-s", "4,virtio-net," + net, "-s", "31,lpc", "-l", "com1," + v.ConsoleGuest()}
	if !loaderBoot(v) {
		args = append(args, "-l", "bootrom,"+c.Config.Firmware)
	}
	// Seed and payload disks are functions of the dump disk's slot, so the
	// guest still enumerates the dump disk second (vtbd1).
	if v.Seed != "" {
		args = append(args, "-s", "3:1,virtio-blk,"+v.Seed+",ro")
	}
	if v.Payload != "" {
		args = append(args, "-s", "3:2,virtio-blk,"+v.Payload+",ro")
	}
	// Data disks take the slot's remaining functions, so they follow the
	// dump disk, seed and payload in the guest's disk order.
	for i, path := range c.dataDiskPaths(v) {
		args = append(args, "-s", fmt.Sprintf("3:%d,virtio-blk,%s,ser=%s", 3+i, path, dataDiskSerial(i)))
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

// supervisorFlags add bhyveload, which the supervisor runs before each bhyve
// run, for a guest that boots without firmware.
func (h *bhyveEngine) supervisorFlags(v model.VM) []string {
	flags := rebootFlags(h.c, v)
	if loaderBoot(v) {
		flags = append(flags, "--loader-memory", v.Memory, "--loader-console", v.ConsoleGuest(), "--loader-disk", v.Disk)
	}
	return flags
}
func (h *bhyveEngine) consoleFlags(v model.VM) []string {
	return []string{"--device", v.ConsoleHost()}
}

// beforeStart refuses an i386 guest while the host raises #AC on split
// locks for every new process: bhyve's vCPU threads inherit it, vmm leaves it
// on in the guest, and an i386 kernel's 64-bit atomics, aligned to 4 bytes,
// can cross a cache line.
func (h *bhyveEngine) beforeStart(v model.VM) error {
	if !loaderBoot(v) {
		return nil
	}
	out, e := h.c.run(sysctl, "-n", "hw.splitlock_force")
	switch {
	case e != nil && strings.Contains(e.Error(), "unknown oid"):
		// The host has no split-lock trap to turn on.
		return nil
	case e != nil:
		return fmt.Errorf("checking hw.splitlock_force before starting an i386 guest: %w", e)
	case strings.TrimSpace(out) == "1":
		return fmt.Errorf("i386 guests panic on split locks while hw.splitlock_force=1; run sysctl hw.splitlock_force=0 and start the VM again")
	}
	return nil
}

func (h *bhyveEngine) reset(v model.VM) error {
	_, e := h.c.run(bhyvectl, "--vm="+v.Name, "--force-reset")
	return e
}
func (h *bhyveEngine) powerOff(v model.VM) error {
	_, e := h.c.run(bhyvectl, "--vm="+v.Name, "--force-poweroff")
	return e
}

// requestStop sends SIGTERM to the supervisor, which forwards it to bhyve;
// bhyve turns it into an ACPI power button press.
func (h *bhyveEngine) requestStop(v model.VM) error {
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
func (h *bhyveEngine) release(v model.VM) error {
	c := h.c
	if c.Config.DryRun || exists(filepath.Join("/dev/vmm", v.Name)) {
		_, e := c.run(bhyvectl, "--vm="+v.Name, "--destroy")
		return e
	}
	return nil
}

func (h *bhyveEngine) guestState(model.VM) string { return "" }
func (h *bhyveEngine) stats(v model.VM) (stats.VMStats, error) {
	return h.c.Statistics.Read(v.Name, v.CPUs)
}
func (h *bhyveEngine) dumpMemory(model.VM, string) error {
	return fmt.Errorf("bhyve cannot dump guest memory; use the guest's dump disk")
}
