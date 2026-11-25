package controller

import (
	"fmt"
	"path/filepath"
	"runtime"

	"vmlab/internal/config"
	"vmlab/internal/model"
	"vmlab/internal/protocol"
	"vmlab/internal/stats"
)

// bhyve programs.
const (
	bhyve    = "/usr/sbin/bhyve"
	bhyvectl = "/usr/sbin/bhyvectl"
)

// bhyveEngine drives bhyve, which runs only on FreeBSD.
type bhyveEngine struct{ c *Controller }

func (h *bhyveEngine) name() string            { return config.Bhyve }
func (h *bhyveEngine) program(model.VM) string { return bhyve }
func (h *bhyveEngine) features(model.VM) features {
	return features{share9P: true, passthrough: true, tpm: true, stats: true}
}

func (h *bhyveEngine) doctor() []protocol.DoctorCheck {
	checks := binaryChecks(bhyve, bhyvectl)
	if runtime.GOOS != "freebsd" {
		checks = append(checks, protocol.DoctorCheck{Name: "host-os", OK: false, Detail: "bhyve requires a FreeBSD host; this is " + runtime.GOOS})
	}
	return append(checks, h.c.kernelChecks("vmm", "nmdm")...)
}

func (h *bhyveEngine) capabilities() protocol.Capabilities {
	return protocol.Capabilities{Hypervisor: config.Bhyve, GuestOS: []string{model.FreeBSD, model.Linux}, DumpMethods: []string{model.DumpDisk, model.DumpKdump}, GDBStub: true}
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

func (h *bhyveEngine) supervisorFlags(v model.VM) []string { return rebootFlags(h.c, v) }
func (h *bhyveEngine) consoleFlags(v model.VM) []string {
	return []string{"--device", v.ConsoleHost()}
}
func (h *bhyveEngine) beforeStart(model.VM) error { return nil }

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
