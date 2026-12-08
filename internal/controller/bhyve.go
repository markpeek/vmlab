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
func (h *bhyveEngine) features(vm model.VM) features {
	// An i386 guest's TPM is untested.
	return features{
		share9P:     true,
		passthrough: true,
		tpm:         !loaderBoot(vm),
		stats:       true,
	}
}

// loaderBoot reports whether bhyveload loads vm's kernel instead of UEFI
// firmware: bhyve's firmware is 64-bit, and an i386 kernel can't boot from
// UEFI.
func loaderBoot(vm model.VM) bool {
	return vm.Hypervisor() == config.Bhyve && vm.Arch() == model.I386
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
	if vars := h.c.Config.FirmwareVars; vars != "" {
		checks = append(checks, protocol.DoctorCheck{
			Name:   "firmware-vars",
			OK:     regularFile(vars),
			Detail: vars,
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

func (h *bhyveEngine) args(vm model.VM) ([]string, error) {
	c := h.c
	dump := vm.DumpDevice
	if vm.GuestOS() == model.Linux {
		// A Linux guest finds its dump disk as /dev/disk/by-id/virtio-vmlab-dump.
		dump += ",ser=" + dumpSerial
	}
	net := vm.Tap
	if vm.MAC != "" {
		net += ",mac=" + vm.MAC
	}
	// -u keeps the RTC in UTC. FreeBSD guests without /etc/wall_cmos_clock
	// and Linux guests both read it as UTC; bhyve's default of local time
	// puts their clocks off by the host's UTC offset.
	args := []string{"-c", fmt.Sprint(vm.CPUs), "-m", vm.Memory, "-u", "-H", "-P", "-D", "-s", "0,hostbridge", "-s", "2,virtio-blk," + vm.Disk, "-s", "3,virtio-blk," + dump, "-s", "4,virtio-net," + net, "-s", "31,lpc", "-l", "com1," + vm.ConsoleGuest()}
	// The outbound NIC is the lab NIC's slot's second function, so guests
	// see it second (vtnet1) and passthrough keeps slots 5 and up.
	switch {
	case c.bridgedOutbound(vm):
		args = append(args, "-s", "4:1,virtio-net,"+outboundTap(vm)+",mac="+outboundMAC(vm))
	case vm.Network == model.NetworkOutbound:
		args = append(args, "-s", "4:1,virtio-net,slirp,open,mac="+outboundMAC(vm))
	}
	if !loaderBoot(vm) {
		bootrom := c.Config.Firmware
		if c.uefiVarsTemplate(vm) != "" {
			bootrom += "," + c.uefiVars(vm)
		}
		args = append(args, "-l", "bootrom,"+bootrom)
	}
	// Seed and payload disks are functions of the dump disk's slot, so the
	// guest still enumerates the dump disk second (vtbd1).
	if vm.Seed != "" {
		args = append(args, "-s", "3:1,virtio-blk,"+vm.Seed+",ro")
	}
	if vm.Payload != "" {
		args = append(args, "-s", "3:2,virtio-blk,"+vm.Payload+",ro")
	}
	// Data disks take the slot's remaining functions, so they follow the
	// dump disk, seed and payload in the guest's disk order.
	for i, path := range c.dataDiskPaths(vm) {
		args = append(args, "-s", fmt.Sprintf("3:%d,virtio-blk,%s,ser=%s", 3+i, path, dataDiskSerial(i)))
	}
	if vm.Share9P {
		args = append(args, "-s", "30,virtio-9p,labshare="+c.share(vm.Name))
	}
	for i, p := range vm.Passthrough {
		args = append(args, "-S", "-s", fmt.Sprintf("%d,passthru,%s", 5+i, p))
	}
	if vm.GDBPort != nil {
		args = append(args, "-G", fmt.Sprintf("127.0.0.1:%d", *vm.GDBPort))
	}
	if vm.TPM != "" {
		// A TPM 2.0 CRB device with an ACPI TPM2 table on the LPC bridge,
		// served by the swtpm the supervisor starts first.
		args = append(args, "-l", "tpm,swtpm,"+c.tpmSocket(vm.Name))
	}
	return append(args, vm.Name), nil
}

// supervisorFlags add bhyveload, which the supervisor runs before each bhyve
// run, for a guest that boots without firmware.
func (h *bhyveEngine) supervisorFlags(vm model.VM) []string {
	flags := rebootFlags(h.c, vm)
	if loaderBoot(vm) {
		flags = append(flags, "--loader-memory", vm.Memory, "--loader-console", vm.ConsoleGuest(), "--loader-disk", vm.Disk)
	}
	return flags
}
func (h *bhyveEngine) consoleFlags(vm model.VM) []string {
	return []string{"--device", vm.ConsoleHost()}
}

// beforeStart refuses an i386 guest while the host raises #AC on split
// locks for every new process: bhyve's vCPU threads inherit it, vmm leaves it
// on in the guest, and an i386 kernel's 64-bit atomics, aligned to 4 bytes,
// can cross a cache line.
func (h *bhyveEngine) beforeStart(vm model.VM) error {
	if !loaderBoot(vm) {
		return h.c.ensureUEFIVars(vm)
	}
	out, err := h.c.run(sysctl, "-n", "hw.splitlock_force")
	switch {
	case err != nil && strings.Contains(err.Error(), "unknown oid"):
		// The host has no split-lock trap to turn on.
		return nil
	case err != nil:
		return fmt.Errorf("checking hw.splitlock_force before starting an i386 guest: %w", err)
	case strings.TrimSpace(out) == "1":
		return fmt.Errorf("i386 guests panic on split locks while hw.splitlock_force=1; run sysctl hw.splitlock_force=0 and start the VM again")
	}
	return nil
}

func (h *bhyveEngine) reset(vm model.VM) error {
	_, err := h.c.run(bhyvectl, "--vm="+vm.Name, "--force-reset")
	return err
}
func (h *bhyveEngine) powerOff(vm model.VM) error {
	_, err := h.c.run(bhyvectl, "--vm="+vm.Name, "--force-poweroff")
	return err
}

// requestStop sends SIGTERM to the supervisor, which forwards it to bhyve;
// bhyve turns it into an ACPI power button press.
func (h *bhyveEngine) requestStop(vm model.VM) error {
	c := h.c
	if c.Config.DryRun {
		return nil
	}
	if !c.owned(vm.PID, vm.Name) {
		return fmt.Errorf("supervisor identity mismatch")
	}
	return c.Processes.Signal(*vm.PID)
}

// release destroys the kernel VMM object that a reboot or reset exit can
// leave behind even after bhyve has exited.
func (h *bhyveEngine) release(vm model.VM) error {
	c := h.c
	if c.Config.DryRun || exists(filepath.Join("/dev/vmm", vm.Name)) {
		_, err := c.run(bhyvectl, "--vm="+vm.Name, "--destroy")
		return err
	}
	return nil
}

func (h *bhyveEngine) guestState(model.VM) string { return "" }
func (h *bhyveEngine) stats(vm model.VM) (stats.VMStats, error) {
	return h.c.Statistics.Read(vm.Name, vm.CPUs)
}
func (h *bhyveEngine) dumpMemory(model.VM, string) error {
	return fmt.Errorf("bhyve cannot dump guest memory; use the guest's dump disk")
}
