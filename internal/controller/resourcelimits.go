package controller

import (
	"fmt"

	"vmlab/internal/config"
	"vmlab/internal/model"
	"vmlab/internal/protocol"
)

// checkLimits refuses a VM whose vCPUs or memory exceed the administrator's
// per-VM limits, or bhyve's hw.vmm.maxcpu. fix says how to bring an
// existing VM within them; it is empty for a VM being created.
func (c *Controller) checkLimits(v model.VM, fix string) error {
	memory, e := config.MemoryBytes(v.Memory)
	if e != nil {
		return fmt.Errorf("%w%s", e, fix)
	}
	if v.CPUs == 0 {
		return fmt.Errorf("cpus must be positive")
	}
	if n := c.Config.MaxCPUs; n > 0 && v.CPUs > n {
		return fmt.Errorf("%d vCPUs exceeds max_cpus %d%s", v.CPUs, n, fix)
	}
	if v.Hypervisor() == config.Bhyve && !v.Emulated {
		if n, ok := c.VMMMaxCPUs(); ok && v.CPUs > n {
			return fmt.Errorf("%d vCPUs exceeds the host's hw.vmm.maxcpu %d%s", v.CPUs, n, fix)
		}
	}
	if s := c.Config.MaxMemory; s != "" {
		if n, _ := config.MemoryBytes(s); memory > n {
			return fmt.Errorf("memory %s exceeds max_memory %s%s", v.Memory, s, fix)
		}
	}
	return nil
}

// checkRunningMemory refuses to start v when its memory and that of the
// VMs already running would exceed max_running_memory.
func (c *Controller) checkRunningMemory(v model.VM) error {
	if c.Config.MaxRunningMemory == "" {
		return nil
	}
	limit, _ := config.MemoryBytes(c.Config.MaxRunningMemory)
	total, e := config.MemoryBytes(v.Memory)
	if e != nil {
		return e
	}
	vms, e := c.list()
	if e != nil {
		return e
	}
	for _, other := range vms {
		if other.Name == v.Name || other.Phase != model.Running {
			continue
		}
		n, e := config.MemoryBytes(other.Memory)
		if e != nil {
			return fmt.Errorf("VM %s: %w; stop it and set its memory with vm set", other.Name, e)
		}
		total += n
	}
	if total > limit {
		return fmt.Errorf("starting VM %s would put %s of memory in running VMs, over max_running_memory %s; stop a VM or lower this one's memory with vm set", v.Name, sizeString(total), c.Config.MaxRunningMemory)
	}
	return nil
}

// sizeString writes n bytes in the largest unit that divides it exactly.
func sizeString(n uint64) string {
	for _, u := range []struct {
		suffix string
		shift  uint
	}{{"T", 40}, {"G", 30}, {"M", 20}, {"K", 10}} {
		if n >= 1<<u.shift && n%(1<<u.shift) == 0 {
			return fmt.Sprintf("%d%s", n>>u.shift, u.suffix)
		}
	}
	return fmt.Sprintf("%d", n)
}

// limits reports the resource limits and defaults for host doctor.
func (c *Controller) limits() protocol.Limits {
	l := protocol.Limits{
		DefaultCPUs:      c.Config.DefaultCPUs,
		DefaultMemory:    c.Config.DefaultMemory,
		MaxCPUs:          c.Config.MaxCPUs,
		MaxMemory:        c.Config.MaxMemory,
		MaxRunningMemory: c.Config.MaxRunningMemory,
	}
	if c.Config.Hypervisor == config.Bhyve {
		if n, ok := c.VMMMaxCPUs(); ok {
			l.VMMMaxCPUs = n
		}
	}
	return l
}

// setResources changes a stopped VM's vCPUs or memory, for its next start.
func (c *Controller) setResources(r protocol.Request) (model.VM, error) {
	v, e := c.status(r.Name)
	if e != nil {
		return v, e
	}
	if r.CPUs == nil && r.Memory == nil {
		return v, fmt.Errorf("give --cpus, --memory or both")
	}
	if v.Phase == model.Running {
		return v, fmt.Errorf("stop VM %s before changing its vCPUs or memory", v.Name)
	}
	next := v
	if r.CPUs != nil {
		next.CPUs = *r.CPUs
	}
	if r.Memory != nil {
		next.Memory = *r.Memory
	}
	if e = c.checkLimits(next, ""); e != nil {
		return v, fmt.Errorf("VM %s: %w", v.Name, e)
	}
	return next, c.save(next)
}
