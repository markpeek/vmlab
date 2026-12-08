package controller

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"vmlab/internal/config"
	"vmlab/internal/model"
	"vmlab/internal/protocol"
	"vmlab/internal/store"
)

// checkLimits refuses a VM whose vCPUs or memory exceed the administrator's
// per-VM limits, or bhyve's hw.vmm.maxcpu. fix says how to bring an
// existing VM within them; it is empty for a VM being created.
func (c *Controller) checkLimits(vm model.VM, fix string) error {
	memory, err := config.MemoryBytes(vm.Memory)
	if err != nil {
		return fmt.Errorf("%w%s", err, fix)
	}
	if vm.CPUs == 0 {
		return fmt.Errorf("cpus must be positive")
	}
	if n := c.Config.MaxCPUs; n > 0 && vm.CPUs > n {
		return fmt.Errorf("%d vCPUs exceeds max_cpus %d%s", vm.CPUs, n, fix)
	}
	if vm.Hypervisor() == config.Bhyve && !vm.Emulated {
		if n, ok := c.VMMMaxCPUs(); ok && vm.CPUs > n {
			return fmt.Errorf("%d vCPUs exceeds the host's hw.vmm.maxcpu %d%s", vm.CPUs, n, fix)
		}
	}
	if s := c.Config.MaxMemory; s != "" {
		if n, _ := config.MemoryBytes(s); memory > n {
			return fmt.Errorf("memory %s exceeds max_memory %s%s", vm.Memory, s, fix)
		}
	}
	return nil
}

// checkRunningMemory refuses to start vm when its memory and that of the
// VMs already running would exceed max_running_memory.
func (c *Controller) checkRunningMemory(vm model.VM) error {
	if c.Config.MaxRunningMemory == "" {
		return nil
	}
	limit, _ := config.MemoryBytes(c.Config.MaxRunningMemory)
	total, err := config.MemoryBytes(vm.Memory)
	if err != nil {
		return err
	}
	vms, err := c.list()
	if err != nil {
		return err
	}
	for _, other := range vms {
		if other.Name == vm.Name || other.Phase != model.Running {
			continue
		}
		n, err := config.MemoryBytes(other.Memory)
		if err != nil {
			return fmt.Errorf("VM %s: %w; stop it and set its memory with vm set", other.Name, err)
		}
		total += n
	}
	if total > limit {
		return fmt.Errorf("starting VM %s would put %s of memory in running VMs, over max_running_memory %s; stop a VM or lower this one's memory with vm set", vm.Name, sizeString(total), c.Config.MaxRunningMemory)
	}
	return nil
}

// checkDataDisks turns a new VM's data disk sizes into disks, within the
// administrator's limits. others are the existing VMs, whose declared sizes
// count toward max_data_disk_total.
func (c *Controller) checkDataDisks(sizes []string, others []model.VM) ([]model.DataDisk, error) {
	if len(sizes) == 0 {
		return nil, nil
	}
	cfg := c.Config
	if cfg.MaxDataDisks == 0 {
		return nil, fmt.Errorf("data disks are disabled on this host: max_data_disks is 0")
	}
	if len(sizes) > int(cfg.MaxDataDisks) {
		return nil, fmt.Errorf("%d data disks exceeds max_data_disks %d", len(sizes), cfg.MaxDataDisks)
	}
	limit, _ := config.SizeBytes(cfg.MaxDataDiskSize)
	disks := []model.DataDisk{}
	var total uint64
	for _, s := range sizes {
		n, err := config.DiskSize(s)
		if err != nil {
			return nil, err
		}
		if cfg.MaxDataDiskSize != "" && n > limit {
			return nil, fmt.Errorf("data disk %s exceeds max_data_disk_size %s", s, cfg.MaxDataDiskSize)
		}
		total = addBytes(total, n)
		disks = append(disks, model.DataDisk{Size: s})
	}
	if cfg.MaxDataDiskTotal == "" {
		return disks, nil
	}
	for _, vm := range others {
		total = addBytes(total, dataDiskBytes(vm))
	}
	if most, _ := config.SizeBytes(cfg.MaxDataDiskTotal); total > most {
		return nil, fmt.Errorf("these data disks would bring all VMs' data disks to %s, over max_data_disk_total %s; destroy VMs you no longer need or ask for less", sizeString(total), cfg.MaxDataDiskTotal)
	}
	return disks, nil
}

// dataDiskBytes is the declared size of vm's data disks.
func dataDiskBytes(vm model.VM) uint64 {
	var n uint64
	for _, d := range vm.DataDisks {
		size, _ := config.DiskSize(d.Size)
		n = addBytes(n, size)
	}
	return n
}

// addBytes is a + b, held at the largest uint64 rather than wrapping, so
// sizes near the 2^63 that DiskSize allows can't add up to less than a
// limit.
func addBytes(a, b uint64) uint64 {
	if a+b < a {
		return math.MaxUint64
	}
	return a + b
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
	limits := protocol.Limits{
		DefaultCPUs:      c.Config.DefaultCPUs,
		DefaultMemory:    c.Config.DefaultMemory,
		MaxCPUs:          c.Config.MaxCPUs,
		MaxMemory:        c.Config.MaxMemory,
		MaxRunningMemory: c.Config.MaxRunningMemory,
		MaxDataDisks:     c.Config.MaxDataDisks,
		MaxDataDiskSize:  c.Config.MaxDataDiskSize,
		MaxDataDiskTotal: c.Config.MaxDataDiskTotal,
	}
	if c.Config.Hypervisor == config.Bhyve {
		if n, ok := c.VMMMaxCPUs(); ok {
			limits.VMMMaxCPUs = n
		}
	}
	return limits
}

// setResources changes a stopped VM's vCPUs, memory or network, for its
// next start.
func (c *Controller) setResources(r protocol.Request) (model.VM, error) {
	vm, err := c.status(r.Name)
	if err != nil {
		return vm, err
	}
	if r.CPUs == nil && r.Memory == nil && r.Network == "" {
		return vm, fmt.Errorf("give --cpus, --memory or --network")
	}
	if vm.Phase == model.Running {
		return vm, fmt.Errorf("stop VM %s before changing its vCPUs, memory or network", vm.Name)
	}
	next := vm
	if r.CPUs != nil {
		next.CPUs = *r.CPUs
	}
	if r.Memory != nil {
		next.Memory = *r.Memory
	}
	if r.Network != "" {
		outbound, err := outboundRequested(r.Network)
		if err != nil {
			return vm, err
		}
		next.Network = ""
		if outbound {
			id, err := c.callerIdentity()
			if err != nil {
				return vm, err
			}
			if err = c.checkOutbound(next, id); err != nil {
				return vm, fmt.Errorf("VM %s: %w", vm.Name, err)
			}
			next.Network = model.NetworkOutbound
			// Start checks the owner, not the caller: refuse now what
			// it would refuse, such as a VM with no recorded owner.
			if next.Owner == nil {
				return vm, fmt.Errorf("VM %s has no recorded owner to allow outbound network for; VMs record their creator since owners were added, so recreate it", vm.Name)
			}
			if err = c.checkOwnerOutbound(next); err != nil {
				return vm, err
			}
		}
	}
	if err = c.checkLimits(next, ""); err != nil {
		return vm, fmt.Errorf("VM %s: %w", vm.Name, err)
	}
	if err = c.save(next); err != nil {
		return vm, err
	}
	// A VM moved to the lab network gives up its bridge-mode tap now
	// rather than at its next start.
	if next.Network != model.NetworkOutbound {
		if err = c.releaseOutboundTap(next); err != nil {
			return next, err
		}
	}
	return next, nil
}

// dataDisksCheck warns when the data disks allowed, or already declared,
// exceed the free space under the storage root. Data disks are sparse, and
// the storage root usually shares the host's root pool, so guests filling
// them would fill it.
func (c *Controller) dataDisksCheck() protocol.DoctorCheck {
	check := protocol.DoctorCheck{
		Name: "data-disks",
		OK:   true,
	}
	if c.Config.MaxDataDisks == 0 {
		check.Detail = "disabled (max_data_disks = 0)"
		return check
	}
	vms, err := store.List[model.VM](c.stateDir("vms"))
	if err != nil {
		check.OK, check.Detail = false, err.Error()
		return check
	}
	var declared uint64
	for _, vm := range vms {
		declared = addBytes(declared, dataDiskBytes(vm))
	}
	budget, name := declared, "the "+sizeString(declared)+" of data disks declared"
	if c.Config.MaxDataDiskTotal != "" {
		budget, _ = config.SizeBytes(c.Config.MaxDataDiskTotal)
		name = "max_data_disk_total " + c.Config.MaxDataDiskTotal
	}
	check.Detail = "none declared"
	if declared > 0 {
		check.Detail = sizeString(declared) + " declared"
	}
	if c.Config.MaxDataDiskTotal != "" {
		check.Detail += " of max_data_disk_total " + c.Config.MaxDataDiskTotal
	}
	free, where, err := c.storageFree()
	switch {
	case err != nil:
		check.Warn = true
		check.Detail += "; free space unknown: " + err.Error()
	case budget > free:
		check.Warn = true
		fix := "Lower max_data_disk_total, or set max_data_disks = 0"
		if c.Config.MaxDataDiskTotal == "" {
			fix = "Free space there, or remove data disks"
		}
		// A quota bounds what guests can fill to the dataset, not the pool.
		if c.Config.StorageBackend == config.StorageZFS {
			fix += ", or set a ZFS quota on " + c.Config.ZFSRoot
		}
		check.Detail = fmt.Sprintf("%s exceeds the %.1fG free in %s; guests filling their sparse data disks would fill it. %s", name, gib(free), where, fix)
	default:
		check.Detail += fmt.Sprintf("; %.1fG free in %s", gib(free), where)
	}
	return check
}

func gib(n uint64) float64 { return float64(n) / (1 << 30) }

// storageFree is the space available under the storage root.
func (c *Controller) storageFree() (uint64, string, error) {
	if c.Config.StorageBackend == config.StorageFile {
		var st unix.Statfs_t
		if err := unix.Statfs(c.Config.StorageRoot, &st); err != nil {
			return 0, c.Config.StorageRoot, err
		}
		return uint64(st.Bavail) * uint64(st.Bsize), c.Config.StorageRoot, nil
	}
	out, err := c.run(zfs, "get", "-Hp", "-o", "value", "available", c.Config.ZFSRoot)
	if err != nil {
		return 0, c.Config.ZFSRoot, err
	}
	n, err := strconv.ParseUint(strings.TrimSpace(out), 10, 64)
	if err != nil {
		return 0, c.Config.ZFSRoot, fmt.Errorf("zfs reported available %q", strings.TrimSpace(out))
	}
	return n, c.Config.ZFSRoot, nil
}
