package controller

import (
	"vmlab/internal/config"
	"vmlab/internal/model"
	"vmlab/internal/protocol"
	"vmlab/internal/stats"
)

// engine is a hypervisor: how to start, control and observe a VM with it.
// What depends on the host operating system instead is in platform.
// Everything above the two is shared, so every host enforces the same policy
// for every guest.
type engine interface {
	// name is the configured hypervisor, config.Bhyve or config.QEMU.
	name() string
	// program is the hypervisor binary the supervisor executes.
	program() string
	// doctor checks the hypervisor and what it needs of the host.
	doctor() []protocol.DoctorCheck
	// capabilities reports what the hypervisor offers; the controller adds
	// what depends on the host and configuration.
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
	// core; only engines listing model.DumpGuestMemory support it.
	dumpMemory(v model.VM, path string) error
}

func newEngine(c *Controller) engine {
	if c.Config.Hypervisor == config.QEMU {
		return &qemuEngine{c: c}
	}
	return &bhyveEngine{c: c}
}

// dumpMethods lists the crash capture methods a hypervisor supports for a guest.
func dumpMethods(hypervisor, guestOS string) []string {
	if guestOS == model.Linux {
		if hypervisor == config.QEMU {
			return []string{model.DumpGuestMemory, model.DumpKdump}
		}
		return []string{model.DumpKdump}
	}
	return []string{model.DumpDisk}
}
