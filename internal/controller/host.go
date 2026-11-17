package controller

import (
	"vmlab/internal/config"
	"vmlab/internal/model"
	"vmlab/internal/protocol"
	"vmlab/internal/stats"
)

// host is the platform a controller drives: a hypervisor and the host tools
// around it. bhyveHost uses FreeBSD tools; qemuHost uses Linux/KVM tools.
// Everything above this interface is shared, so both hosts enforce the same
// policy for every guest.
type host interface {
	// name is the configured hypervisor, config.Bhyve or config.QEMU.
	name() string
	// program is the hypervisor binary the supervisor executes.
	program() string
	doctor() []protocol.DoctorCheck
	capabilities() protocol.Capabilities

	// args builds the hypervisor argument array for v; it must not have
	// side effects so it can be checked without a host.
	args(v model.VM) ([]string, error)
	// supervisorFlags are extra vmlab-supervise flags placed before "--".
	supervisorFlags(v model.VM) []string
	// consoleFlags select the serial device vmlab-console brokers.
	consoleFlags(v model.VM) []string
	// beforeStart prepares private runtime files the hypervisor needs.
	beforeStart(v model.VM) error

	reset(v model.VM) error
	powerOff(v model.VM) error
	// requestStop asks the guest to power off gracefully.
	requestStop(v model.VM) error
	// release frees hypervisor kernel state left after the process exits.
	release(v model.VM) error
	// guestState reports a running guest's hypervisor state, such as
	// "guest-panicked"; empty when unknown or not applicable.
	guestState(v model.VM) string
	stats(v model.VM) (stats.VMStats, error)
	// dumpMemory writes the memory of a running guest as a kdump-compressed
	// core; only hosts listing model.DumpGuestMemory support it.
	dumpMemory(v model.VM, path string) error

	// hostTaps reports tap units that exist on the host.
	hostTaps() (map[uint16]bool, error)
	// network ensures the bridge and v's tap; it reports whether it created
	// the tap.
	network(v model.VM) (createdTap bool, err error)
	destroyTap(tap string) error
	// releaseTap destroys v's tap at VM destruction if v owns it.
	releaseTap(v model.VM) error

	// Raw image attachment for file storage.
	attachedImages(path string) ([]string, error)
	mounts() ([]mountEntry, error)
	attachImage(path string, readOnly bool) (string, error)
	detachImage(device string) error
	mount(fstype, device, mountpoint string, readOnly bool) error
	unmount(mountpoint string) error
	// fsType maps a portable file system name ("ufs", "ext4", "msdos") to
	// this host's mount type.
	fsType(name string) string
}

// mountEntry is a mounted device (without /dev/) and its mount point.
type mountEntry struct{ device, mountpoint string }

func newHost(c *Controller) host {
	if c.Config.Hypervisor == config.QEMU {
		return &qemuHost{c: c}
	}
	return &bhyveHost{c: c}
}

// dumpMethods lists the crash capture methods a host supports for a guest.
func dumpMethods(hypervisor, guestOS string) []string {
	if guestOS == model.Linux {
		if hypervisor == config.QEMU {
			return []string{model.DumpGuestMemory, model.DumpKdump}
		}
		return []string{model.DumpKdump}
	}
	return []string{model.DumpDisk}
}

// defaultProvisioning prepares a FreeBSD guest on a FreeBSD host by mounting
// its root; every other pairing uses a seed disk.
func defaultProvisioning(hypervisor, guestOS string) string {
	if hypervisor == config.Bhyve && guestOS == model.FreeBSD {
		return model.ProvisionMount
	}
	return model.ProvisionSeed
}
