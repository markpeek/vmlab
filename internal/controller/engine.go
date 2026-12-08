package controller

import (
	"fmt"
	"slices"
	"strings"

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
	// name is the hypervisor, config.Bhyve or config.QEMU.
	name() string
	// program is the hypervisor binary the supervisor executes for vm.
	program(vm model.VM) string
	// doctor checks the hypervisor as the host's native one.
	doctor() []protocol.DoctorCheck
	// capabilities reports what the hypervisor offers; the controller adds
	// what depends on the host and configuration.
	capabilities() protocol.Capabilities

	// args builds the hypervisor argument array for vm; it must not have
	// side effects so it can be checked without a host.
	args(vm model.VM) ([]string, error)
	// supervisorFlags are extra vmlab-supervise flags placed before "--".
	supervisorFlags(vm model.VM) []string
	// consoleFlags select the serial device vmlab-console brokers.
	consoleFlags(vm model.VM) []string
	// beforeStart prepares private runtime files the hypervisor needs.
	beforeStart(vm model.VM) error

	reset(vm model.VM) error
	powerOff(vm model.VM) error
	// requestStop asks the guest to power off gracefully.
	requestStop(vm model.VM) error
	// release frees hypervisor kernel state left after the process exits.
	release(vm model.VM) error
	// guestState reports a running guest's hypervisor state, such as
	// "guest-panicked"; empty when unknown or not applicable.
	guestState(vm model.VM) string
	stats(vm model.VM) (stats.VMStats, error)
	// dumpMemory writes the memory of a running guest as a kdump-compressed
	// core; only engines listing model.DumpGuestMemory support it.
	dumpMemory(vm model.VM, path string) error
	// features are the optional devices and reports vm can have.
	features(vm model.VM) features
}

// features are what an engine offers a VM beyond disks, network and console.
type features struct{ share9P, passthrough, tpm, stats bool }

// engineFor is the engine of vm's hypervisor, whether or not this host can
// start vm; runnable decides that.
func (c *Controller) engineFor(vm model.VM) engine {
	if vm.Hypervisor() == config.QEMU {
		return &qemuEngine{c: c}
	}
	return &bhyveEngine{c: c}
}

// native is the engine of the configured hypervisor, which runs guests of the
// host's own architecture.
func (c *Controller) native() engine {
	return c.engineFor(model.VM{HypervisorName: c.Config.Hypervisor})
}

// nativeArches are the other architectures a host's hardware virtualization
// runs: an amd64 CPU runs i386 guests in protected mode.
var nativeArches = map[string][]string{model.AMD64: {model.I386}}

// selectEngine chooses how this host runs guests of an architecture: hardware
// virtualization for its own, QEMU's emulation for others if the
// administrator allows it.
func (c *Controller) selectEngine(arch string) (hypervisor string, emulated bool, err error) {
	if !slices.Contains(model.Arches, arch) {
		return "", false, fmt.Errorf("unsupported architecture %q; use one of %s", arch, strings.Join(model.Arches, ", "))
	}
	if arch == c.hostArch || slices.Contains(nativeArches[c.hostArch], arch) {
		switch {
		case c.hostArch != model.AMD64:
			return "", false, fmt.Errorf("%s hosts are not supported yet", c.hostArch)
		case arch == model.I386 && c.Config.Hypervisor != config.Bhyve:
			return "", false, fmt.Errorf("i386 guests need bhyve, which loads them with bhyveload; this host runs %s", c.Config.Hypervisor)
		}
		return c.Config.Hypervisor, false, nil
	}
	if _, ok := emulatedMachines[arch]; !ok {
		return "", false, fmt.Errorf("%s guests can't be emulated on this %s host", arch, c.hostArch)
	}
	if !c.Config.AllowEmulation {
		return "", false, fmt.Errorf("%s guests need emulation on this %s host; the administrator can set allow_emulation", arch, c.hostArch)
	}
	return config.QEMU, true, nil
}

// runnable reports why this host can't start vm.
func (c *Controller) runnable(vm model.VM) error {
	hypervisor, emulated, err := c.selectEngine(vm.Arch())
	switch {
	case err != nil:
		return fmt.Errorf("VM %s: %w", vm.Name, err)
	case vm.Hypervisor() != hypervisor:
		return fmt.Errorf("VM %s was created for %s; this host runs %s", vm.Name, vm.Hypervisor(), hypervisor)
	case vm.Emulated != emulated:
		return fmt.Errorf("VM %s was created with emulated=%t; this host runs %s guests with emulated=%t", vm.Name, vm.Emulated, vm.Arch(), emulated)
	case vm.Provisioning() == model.ProvisionMount && c.platform.name() != model.FreeBSD:
		return fmt.Errorf("VM %s is prepared by mounting its disk, which needs a FreeBSD host", vm.Name)
	}
	return nil
}

// checkFeatures refuses devices vm's engine can't provide.
func (c *Controller) checkFeatures(vm model.VM) error {
	avail := c.engineFor(vm).features(vm)
	kind := vm.Hypervisor()
	if vm.Emulated {
		kind = "emulated"
	}
	switch {
	case vm.Share9P && !avail.share9P:
		return fmt.Errorf("--share-9p is not available for %s VMs", kind)
	case len(vm.Passthrough) > 0 && !avail.passthrough:
		return fmt.Errorf("--passthrough is not available for %s VMs", kind)
	case vm.TPM != "" && !avail.tpm:
		return fmt.Errorf("a TPM is not available for %s VMs; use --tpm none", kind)
	case vm.GDBPort != nil && vm.Arch() == model.I386:
		// bhyve's stub always reports amd64 registers, which gdb can't
		// match to an i386 kernel.
		return fmt.Errorf("--gdb is not available for i386 VMs")
	}
	return nil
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
