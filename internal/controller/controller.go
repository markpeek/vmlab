// Package controller owns privileged policy and serializes lab mutations.
package controller

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"vmlab/internal/config"
	"vmlab/internal/model"
	"vmlab/internal/peer"
	"vmlab/internal/protocol"
	"vmlab/internal/runner"
	"vmlab/internal/sshkey"
	"vmlab/internal/stats"
	"vmlab/internal/store"

	"golang.org/x/sys/unix"
)

const (
	supervisorProgram = "/usr/local/libexec/vmlab-supervise"
	consoleProgram    = "/usr/local/libexec/vmlab-console"
)

type Clock interface {
	Now() time.Time
	Sleep(time.Duration)
}
type realClock struct{}

func (realClock) Now() time.Time        { return time.Now() }
func (realClock) Sleep(d time.Duration) { time.Sleep(d) }

type Processes interface {
	Owned(context.Context, uint32, string, string) bool
	Live(uint32) bool
	Signal(uint32) error
}
type Statistics interface {
	Read(string, uint16) (stats.VMStats, error)
}
type nativeStats struct{}

func (nativeStats) Read(n string, c uint16) (stats.VMStats, error) { return stats.Read(n, c) }

type Controller struct {
	Config     config.Config
	Runner     runner.Runner
	Processes  Processes
	Statistics Statistics
	Clock      Clock
	// ProxyProbe fetches a URL through guest_proxy for host doctor.
	ProxyProbe func(ctx context.Context, proxy, target string) (int, error)
	// VMMMaxCPUs reports bhyve's hw.vmm.maxcpu, or false when it is unknown.
	VMMMaxCPUs func() (uint16, bool)
	// IPForwarding reports whether the host forwards IPv4, or false for
	// known when it can't tell.
	IPForwarding func() (on, known bool)
	platform     platform
	hostArch     string
	// outboundAllow is outbound_allow, resolved when the daemon starts.
	outboundAllow peer.Allow
	mu            sync.Mutex
	ctx           context.Context
}

func New(cfg config.Config, cmdRunner runner.Runner) (*Controller, error) {
	cfg.Normalize()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if err := cfg.ResolveStorageRoots(); err != nil {
		return nil, err
	}
	for _, dir := range []string{cfg.ArtifactRoot, filepath.Join(cfg.RuntimeRoot(), "vms"), filepath.Join(cfg.StateRoot, "templates"), filepath.Join(cfg.StateRoot, "kernels"), filepath.Join(cfg.StateRoot, "vms")} {
		if err := os.MkdirAll(dir, 0750); err != nil {
			return nil, err
		}
	}
	c := &Controller{
		Config:       cfg,
		Runner:       cmdRunner,
		Statistics:   nativeStats{},
		Clock:        realClock{},
		ProxyProbe:   probeProxy,
		VMMMaxCPUs:   vmmMaxCPUs,
		IPForwarding: ipForwarding,
		ctx:          context.Background(),
	}
	allow, err := peer.ParseAllow(cfg.OutboundAllow)
	if err != nil {
		return nil, fmt.Errorf("outbound_allow: %w", err)
	}
	c.outboundAllow = allow
	hostOS, hostArch := hostSystem(cfg)
	c.hostArch, c.platform = hostArch, newPlatform(c, hostOS)
	c.Processes = c.platform.processes(cmdRunner)
	if real, ok := cmdRunner.(*runner.Real); ok && real.Limits == nil {
		real.Limits = c.commandLimits
	}
	if err := c.migrateSymbolSets(); err != nil {
		return nil, fmt.Errorf("moving symbol sets into the kernel store: %w", err)
	}
	return c, nil
}

// unnamedOperations act on the whole lab rather than one named resource.
var unnamedOperations = []protocol.Operation{
	protocol.HostDoctor,
	protocol.HostInit,
	protocol.KernelList,
	protocol.RunList,
	protocol.RunRemove,
	protocol.TemplateList,
	protocol.VMList,
}

// Handle runs one request. Once a request holds the lock, its host commands
// are never cancelled, even when the daemon is stopping: killing a zfs, fsck
// or mount midway, and then failing the cleanup that follows, would leak
// datasets and devices or leave a guest file system mounted. The daemon
// waits for it instead. A request still waiting for the lock when ctx ends
// is refused rather than started.
func (c *Controller) Handle(ctx context.Context, r protocol.Request) protocol.Response {
	c.mu.Lock()
	defer c.mu.Unlock()
	if ctx.Err() != nil {
		return protocol.Failure(fmt.Errorf("vmlabd is stopping; retry when it is back"))
	}
	c.ctx = context.WithoutCancel(ctx)
	// Clear it on return, so nothing after this request sees its caller.
	defer func() { c.ctx = context.Background() }()
	if err := r.Validate(); err != nil {
		return protocol.Failure(err)
	}
	if !slices.Contains(unnamedOperations, r.Operation) {
		if err := config.Name(r.Name); err != nil {
			return protocol.Failure(err)
		}
	}
	data, msg, err := c.dispatch(r)
	if err != nil {
		response := protocol.Failure(err)
		var refusal needsConfirm
		response.NeedsConfirm = errors.As(err, &refusal)
		return response
	}
	if r.Operation == protocol.HostDoctor {
		ok := true
		for _, check := range data.(protocol.Doctor).Checks {
			ok = ok && check.OK
		}
		return protocol.Status(ok, msg, data)
	}
	return protocol.Success(msg, data)
}
func (c *Controller) dispatch(r protocol.Request) (any, string, error) {
	switch r.Operation {
	case protocol.HostDoctor:
		checks := c.doctor()
		message := "host is ready"
		for _, v := range checks {
			switch {
			case !v.OK:
				message = "host has failed checks"
			case v.Warn && message == "host is ready":
				message = "host is ready, with warnings"
			}
		}
		capabilities := c.capabilities()
		return protocol.Doctor{Checks: checks, Capabilities: capabilities}, message, nil
	case protocol.HostInit:
		return nil, "configured storage root is ready", c.initHost(r.Confirm)
	case protocol.KernelList:
		v, err := c.listKernels()
		return v, "kernels", err
	case protocol.KernelRegister:
		v, err := c.registerKernel(r)
		return v, "kernel registered", err
	case protocol.KernelRemove:
		return nil, "kernel removed", c.removeKernel(r.Name)
	case protocol.RunAnalyze:
		v, err := c.analyze(r.Name, r.Modules)
		return v, "run analyzed", err
	case protocol.RunClean, protocol.VMDestroy:
		err := c.destroy(r.Name, r.Confirm && r.Operation == protocol.VMDestroy)
		var refusal needsConfirm
		if r.Operation == protocol.RunClean && errors.As(err, &refusal) {
			// run clean never destroys a kept VM, so a yes can't
			// lift this refusal: point at vm destroy instead.
			err = fmt.Errorf("VM %s isn't disposable; run clean only destroys VMs made by run start, so use vm destroy %s --confirm", r.Name, r.Name)
		}
		return nil, "VM destroyed", err
	case protocol.RunCollect:
		v, err := c.collect(r.Name)
		return v, "run collected", err
	case protocol.RunExport:
		v, err := c.exportRun(r.Name)
		return v, "run exported", err
	case protocol.RunList:
		runs, err := c.listRuns(r)
		return runs, "runs", err
	case protocol.RunRemove:
		runs, err := c.removeRuns(r)
		return runs, "runs removed", err
	case protocol.RunStart:
		r = protocol.Request{
			Name:         r.Name,
			Kind:         r.Kind,
			ModuleDirs:   r.ModuleDirs,
			Template:     r.Template,
			Kernel:       r.Kernel,
			Build:        r.Build,
			CPUs:         r.CPUs,
			Memory:       r.Memory,
			Disposable:   true,
			DataDisks:    r.DataDisks,
			Network:      r.Network,
			Provisioning: r.Provisioning,
			DumpMethod:   r.DumpMethod,
			KernelArgs:   r.KernelArgs,
			GuestDebug:   r.GuestDebug,
			Hypervisor:   r.Hypervisor,
			TPM:          r.TPM,
			PublicKey:    r.PublicKey,
			NoSSHKey:     r.NoSSHKey,
		}
		if _, err := c.create(r); err != nil {
			return nil, "", err
		}
		vm, err := c.start(r.Name)
		return vm, "run started", err
	case protocol.RunStatus, protocol.VMStatus:
		vm, err := c.status(r.Name)
		return vm, "VM status", err
	case protocol.TemplateImport:
		v, err := c.importTemplate(r)
		return v, "template imported", err
	case protocol.TemplateList:
		v, err := store.List[model.Template](c.stateDir("templates"))
		return v, "templates", err
	case protocol.TemplateRemove:
		err := c.removeTemplate(r)
		return nil, "template removed", err
	case protocol.VMBuild:
		v, err := c.buildVM(r.Name)
		message := "new generation " + v.Name
		if err == nil && len(v.Changed) == 0 {
			message = "build unchanged; VM boots " + v.Name
		}
		return v, message, err
	case protocol.VMConsole:
		vm, err := c.status(r.Name)
		if err == nil && vm.Phase != model.Running {
			err = fmt.Errorf("VM is not running")
		}
		return filepath.Join(c.runtime(r.Name), "console.sock"), "console broker ready", err
	case protocol.VMCreate:
		vm, err := c.create(r)
		return vm, "VM created", err
	case protocol.VMGenerationPin:
		v, err := c.pinGeneration(r)
		return v, "generation pinned as " + r.Kernel, err
	case protocol.VMGenerations:
		v, err := c.listGenerations(r.Name)
		return v, "generations", err
	case protocol.VMList:
		v, err := c.list()
		return v, "VMs", err
	case protocol.VMLogs:
		v, err := c.logs(r.Name, r.Lines)
		return v, "VM logs", err
	case protocol.VMReset:
		vm, err := c.status(r.Name)
		if err == nil && vm.Phase != model.Running {
			err = fmt.Errorf("VM is not running")
		}
		if err == nil {
			err = c.engineFor(vm).reset(vm)
		}
		return vm, "VM reset", err
	case protocol.VMSet:
		vm, err := c.setResources(r)
		return vm, "VM settings changed", err
	case protocol.VMSetKernel:
		vm, err := c.setKernel(r)
		return vm, "VM kernel changed", err
	case protocol.VMStart:
		// Starting a running VM succeeds, as stopping a stopped one does,
		// unless the request asks for something only a start can do.
		if r.Generation == nil && !r.Repair {
			vm, err := c.status(r.Name)
			if err != nil || vm.Phase == model.Running {
				return vm, "VM was already running", err
			}
		}
		vm, err := c.startWith(r.Name, r.Repair, r.Generation)
		return vm, "VM started", err
	case protocol.VMStats:
		vm, err := c.status(r.Name)
		if err != nil {
			return nil, "", err
		}
		if vm.Phase != model.Running {
			return nil, "", fmt.Errorf("VM is not running")
		}
		if !c.engineFor(vm).features(vm).stats {
			return nil, "", fmt.Errorf("statistics are not available for emulated VMs")
		}
		s, err := c.engineFor(vm).stats(vm)
		return s, "VM stats", err
	case protocol.VMStop:
		vm, err := c.status(r.Name)
		if err != nil || vm.Phase != model.Running {
			// Stopping a VM that isn't running succeeds, so stopping
			// several VMs doesn't fail on one already down.
			return vm, "VM was not running", err
		}
		vm, err = c.stop(r.Name, r.Force)
		return vm, "VM stopped", err
	case protocol.VMTPMReset:
		vm, err := c.resetTPM(r.Name, r.Confirm)
		return vm, "TPM reset to its manufactured state", err
	}
	return nil, "", fmt.Errorf("unknown operation")
}
func (c *Controller) run(p string, args ...string) (string, error) {
	o, err := c.Runner.Run(c.ctx, p, args, nil)
	return string(o.Stdout), err
}
func (c *Controller) now() uint64                 { return uint64(max(0, c.Clock.Now().Unix())) }
func (c *Controller) stateDir(kind string) string { return filepath.Join(c.Config.StateRoot, kind) }
func (c *Controller) path(kind, name string) string {
	return filepath.Join(c.stateDir(kind), name+".json")
}
func (c *Controller) runtime(name string) string {
	return filepath.Join(c.Config.RuntimeRoot(), "vms", name)
}

// socketPathMax is the longest Unix socket path this system accepts: 107
// bytes on Linux and 103 on FreeBSD.
var socketPathMax = len(unix.RawSockaddrUnix{}.Path) - 1

// checkSocketPaths refuses a VM whose sockets in the runtime directory would
// be too long to bind, which otherwise surfaces only as a console broker or
// QEMU failing to start.
func (c *Controller) checkSocketPaths(name string) error {
	longest := filepath.Join(c.runtime(name), model.QEMUPrivateDir, "qmp-events.sock")
	if len(longest) > socketPathMax {
		return fmt.Errorf("VM %s's sockets under %s would be %d bytes long, more than the %d this system allows; use a shorter VM name or socket_path", name, c.runtime(name), len(longest), socketPathMax)
	}
	return nil
}

func (c *Controller) share(name string) string {
	return filepath.Join(c.Config.StateRoot, "shares", name)
}

// save stores vm. The reported TPM device is derived state and is not stored.
func (c *Controller) save(vm model.VM) error {
	vm.TPMDevice, vm.Problem, vm.PackageProxy = nil, "", ""
	return store.Write(c.path("vms", vm.Name), vm)
}
func (c *Controller) load(name string) (model.VM, error) {
	var vm model.VM
	if err := config.Name(name); err != nil {
		return vm, err
	}
	if err := store.Read(c.path("vms", name), &vm); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return vm, fmt.Errorf("no VM named %s", name)
		}
		return vm, err
	}
	if vm.Name != name {
		return vm, fmt.Errorf("VM state does not match owned resources")
	}
	if err := c.validateVMStorage(vm); err != nil {
		return vm, err
	}
	switch {
	case vm.Build == nil && vm.Generation != 0, vm.Build != nil && (vm.Kernel != "" || vm.Generation == 0):
		return vm, fmt.Errorf("VM %s has an inconsistent kernel record", name)
	case vm.Build == nil:
		if err := config.Name(vm.Kernel); err != nil {
			return vm, fmt.Errorf("VM %s: kernel: %w", name, err)
		}
	default:
		if _, err := kernelKind(vm.Build.Kind); err != nil {
			return vm, err
		}
	}
	if err := config.Size(vm.Memory); err != nil {
		return vm, err
	}
	if vm.CPUs == 0 {
		return vm, fmt.Errorf("invalid CPU count")
	}
	if err := config.Interface(vm.Tap); err != nil {
		return vm, err
	}
	// State files are not trusted to carry policy decisions made at creation.
	if err := c.validateDevices(vm.Passthrough, vm.Share9P, vm.GDBPort); err != nil {
		return vm, err
	}
	if err := validateGuest(vm); err != nil {
		return vm, err
	}
	if vm.TPM != "" && vm.TPM != model.TPMSwtpm {
		return vm, fmt.Errorf("unknown TPM type %q", vm.TPM)
	}
	if err := c.checkFeatures(vm); err != nil {
		return vm, err
	}
	vm.TPMDevice = nil
	return vm, nil
}
func (c *Controller) validateDevices(passthrough []string, share9P bool, gdbPort *uint16) error {
	for i, p := range passthrough {
		if err := config.PassthroughSelector(c.Config.Hypervisor, p); err != nil {
			return err
		}
		if slices.Contains(passthrough[:i], p) {
			return fmt.Errorf("PCI device %s is listed twice", p)
		}
		if !slices.Contains(c.Config.AllowedPassthrough, p) {
			return fmt.Errorf("PCI device %s is not allowlisted", p)
		}
	}
	// bhyve places passthrough devices in fixed slots 5 to 30.
	if c.Config.Hypervisor == config.Bhyve && (len(passthrough) > 26 || (share9P && len(passthrough) > 25)) {
		return fmt.Errorf("PCI passthrough slots exhausted")
	}
	if len(passthrough) > 26 {
		return fmt.Errorf("too many passthrough devices")
	}
	if gdbPort != nil && *gdbPort < 1024 {
		return fmt.Errorf("GDB port must be unprivileged")
	}
	return nil
}
func (c *Controller) datasetChild(s string) error {
	if err := config.Dataset(s); err != nil {
		return err
	}
	if !withinDataset(c.Config.ZFSRoot, s) {
		return fmt.Errorf("dataset %s is outside %s", s, c.Config.ZFSRoot)
	}
	return nil
}

// capabilities adds what depends on the host and configuration to what the
// hypervisor offers.
func (c *Controller) capabilities() protocol.Capabilities {
	out := c.native().capabilities()
	out.Architectures = map[string]string{}
	for _, arch := range model.Arches {
		if _, emulated, err := c.selectEngine(arch, ""); err == nil {
			out.Architectures[arch] = map[bool]string{false: "hardware", true: "emulated"}[emulated]
		}
	}
	out.Hypervisors = c.hypervisorChoices()
	out.HostOS, out.Storage = c.platform.name(), c.Config.StorageBackend
	out.Analyzers, out.TPM = []string{}, []string{}
	if regularFile(c.Config.KGDB) {
		out.Analyzers = append(out.Analyzers, "kgdb")
	}
	if regularFile(c.Config.Crash) {
		out.Analyzers = append(out.Analyzers, "crash")
	}
	if regularFile(c.Config.Swtpm) {
		out.TPM = append(out.TPM, model.TPMSwtpm)
	}
	out.Limits = c.limits()
	out.Network = c.networkCapabilities()
	return out
}
func (c *Controller) doctor() []protocol.DoctorCheck {
	checks := append(c.platform.doctor(), c.native().doctor()...)
	if c.Config.AllowEmulation {
		checks = append(checks, (&qemuEngine{c}).emulationDoctor()...)
	}
	checks = append(checks, binaryChecks(c.helper(supervisorProgram), c.helper(consoleProgram))...)
	checks = append(checks, optionalBinary("analyzer:kgdb", c.Config.KGDB), optionalBinary("analyzer:crash", c.Config.Crash))
	if c.Config.Firmware != "" {
		s, err := os.Stat(c.Config.Firmware)
		checks = append(checks, protocol.DoctorCheck{
			Name:   "firmware",
			OK:     err == nil && s.Mode().IsRegular(),
			Detail: c.Config.Firmware,
		})
	}
	checks = append(checks, c.sshKeysCheck())
	checks = append(checks, c.tpmCheck(), c.kernelStoreCheck(), c.artifactsCheck(), c.dataDisksCheck(), c.labCIDRCheck(), c.labBridgeCheck(), c.outboundCheck())
	checks = append(checks, c.vmChecks()...)
	if c.Config.Hypervisor == config.QEMU || c.Config.AllowEmulation {
		checks = append(checks, c.linuxModulesCheck())
	}
	if c.Config.GuestProxy != "" {
		checks = append(checks, c.proxyCheck())
	}
	if c.Config.StorageBackend == config.StorageFile {
		err := c.checkFileStorage()
		detail := c.Config.StorageRoot
		if err != nil {
			detail = err.Error()
		}
		return append(checks, protocol.DoctorCheck{
			Name:   "file-storage",
			OK:     err == nil,
			Detail: detail,
		})
	}
	_, err := c.run(zfs, "list", "-H", "-o", "name", c.Config.ZFSRoot)
	return append(checks, protocol.DoctorCheck{
		Name:   "zfs-root",
		OK:     err == nil,
		Detail: c.Config.ZFSRoot,
	})
}
func (c *Controller) create(r protocol.Request) (vm model.VM, err error) {
	for _, s := range []string{r.Name, r.Template} {
		if err = config.Name(s); err != nil {
			return vm, err
		}
	}
	named, build, err := kernelChoice(r)
	if err != nil {
		return vm, err
	}
	if exists(c.path("vms", r.Name)) {
		return vm, fmt.Errorf("VM already exists")
	}
	if err = c.checkSocketPaths(r.Name); err != nil {
		return vm, err
	}
	var tmpl model.Template
	if err = store.Read(c.path("templates", r.Template), &tmpl); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return vm, fmt.Errorf("no template named %s", r.Template)
		}
		return vm, err
	}
	if err = c.validateTemplate(tmpl, r.Template); err != nil {
		return vm, err
	}
	// A build's first generation is taken now, so a problem with the tree
	// shows at creation.
	pending := model.VM{
		Name:   r.Name,
		Kernel: named,
		Build:  build,
	}
	var kern model.Kernel
	if build != nil {
		if exists(c.generationDir(r.Name)) {
			return vm, fmt.Errorf("generations of an earlier VM %s remain in %s", r.Name, c.generationDir(r.Name))
		}
		defer func() {
			if err != nil {
				_ = os.RemoveAll(c.generationDir(r.Name))
				_ = c.collectGarbage()
			}
		}()
		if kern, _, err = c.takeGeneration(&pending, tmpl.GuestOS()); err != nil {
			return vm, err
		}
	} else if kern, err = c.namedKernel(named); err != nil {
		return vm, err
	}
	if tmpl.GuestOS() != kern.GuestOS() {
		return vm, fmt.Errorf("template %s is a %s guest but kernel %s is for %s", tmpl.Name, tmpl.GuestOS(), kern.Name, kern.GuestOS())
	}
	if tmpl.Arch() != kern.Arch() {
		return vm, fmt.Errorf("template %s is for %s but kernel %s is for %s", tmpl.Name, tmpl.Arch(), kern.Name, kern.Arch())
	}
	guest, err := c.guestSettings(r, tmpl, kern)
	if err != nil {
		return vm, err
	}
	tpm, err := tpmType(r.TPM, tmpl.TPM)
	if err != nil {
		return vm, err
	}
	outbound, err := outboundRequested(r.Network)
	if err != nil {
		return vm, err
	}
	network := ""
	if outbound {
		var id peer.Identity
		if id, err = c.callerIdentity(); err != nil {
			return vm, err
		}
		if err = c.checkOutbound(model.VM{
			HypervisorName: guest.hypervisor,
			ArchName:       guest.arch,
			Emulated:       guest.emulated,
		}, id); err != nil {
			return vm, err
		}
		network = model.NetworkOutbound
	}
	if err = c.checkFeatures(model.VM{
		HypervisorName: guest.hypervisor,
		ArchName:       guest.arch,
		Emulated:       guest.emulated,
		Passthrough:    r.Passthrough,
		Share9P:        r.Share9P,
		GDBPort:        r.GDBPort,
		TPM:            tpm,
	}); err != nil {
		return vm, err
	}
	if err = c.validateDevices(r.Passthrough, r.Share9P, r.GDBPort); err != nil {
		return vm, err
	}
	publicKey, err := c.checkSSHKeys(r)
	if err != nil {
		return vm, err
	}
	mem := c.Config.DefaultMemory
	if r.Memory != nil {
		mem = *r.Memory
	}
	if _, err = config.MemoryBytes(mem); err != nil {
		return vm, err
	}
	cpus := c.Config.DefaultCPUs
	if r.CPUs != nil {
		cpus = *r.CPUs
	}
	if cpus == 0 {
		return vm, fmt.Errorf("cpus must be positive")
	}
	if err = c.checkLimits(model.VM{
		Name:           r.Name,
		HypervisorName: guest.hypervisor,
		Emulated:       guest.emulated,
		CPUs:           cpus,
		Memory:         mem,
	}, ""); err != nil {
		return vm, err
	}
	used, err := store.List[model.VM](c.stateDir("vms"))
	if err != nil {
		return vm, err
	}
	data, err := c.checkDataDisks(r.DataDisks, used)
	if err != nil {
		return vm, err
	}
	units, taps := map[uint16]bool{}, map[uint16]bool{}
	for _, other := range used {
		// A device or port held by another VM would only fail later, in the
		// hypervisor.
		for _, p := range r.Passthrough {
			if slices.Contains(other.Passthrough, p) {
				return vm, fmt.Errorf("PCI device %s is assigned to VM %s", p, other.Name)
			}
		}
		if r.GDBPort != nil && other.GDBPort != nil && *r.GDBPort == *other.GDBPort {
			return vm, fmt.Errorf("GDB port %d is assigned to VM %s", *r.GDBPort, other.Name)
		}
		units[other.ConsoleUnit] = true
		if n, ok := tapUnit(other.Tap); ok {
			taps[n] = true
		}
	}
	// Skip taps that exist on the host but are not in lab state, so the lab
	// never adopts, and later destroys, another tool's interface.
	if !c.Config.DryRun {
		var host map[uint16]bool
		if host, err = c.platform.hostTaps(); err != nil {
			return vm, err
		}
		for n := range host {
			taps[n] = true
		}
	}
	unit, err := firstFree(units)
	if err != nil {
		return vm, err
	}
	tap, err := firstFree(taps)
	if err != nil {
		return vm, err
	}
	address, err := addressFor(c.Config.LabCIDR, 10+tap)
	if err != nil {
		return vm, err
	}
	hidden := guest.os == model.FreeBSD && guest.provisioning == model.ProvisionSeed
	vm, err = c.createDisks(r.Name, tmpl, data, hidden)
	if err != nil {
		return vm, err
	}
	defer func() {
		if err != nil {
			_ = c.removeDisks(vm)
			if r.Share9P {
				_ = os.RemoveAll(c.share(r.Name))
			}
		}
	}()
	vm = model.VM{
		Record:         model.NewRecord(),
		Name:           r.Name,
		Owner:          c.caller(),
		Disposable:     r.Disposable,
		CreatedAt:      c.now(),
		Template:       r.Template,
		GuestOSName:    guest.os,
		HypervisorName: guest.hypervisor,
		Emulated:       guest.emulated,
		ProvisionMode:  guest.provisioning,
		Kernel:         pending.Kernel,
		Build:          pending.Build,
		Generation:     pending.Generation,
		KernelArgs:     r.KernelArgs,
		RootDevice:     tmpl.RootDevice,
		GuestDebug:     r.GuestDebug,
		CPUs:           cpus,
		Memory:         mem,
		StorageBackend: vm.StorageBackend,
		Dataset:        vm.Dataset,
		Disk:           vm.Disk,
		DumpDataset:    vm.DumpDataset,
		DumpDevice:     vm.DumpDevice,
		DumpMethod:     guest.dumpMethod,
		DataDisks:      vm.DataDisks,
		Network:        network,
		Tap:            fmt.Sprintf("tap%d", tap),
		MAC:            macFor(tap),
		Address:        address,
		PublicKey:      publicKey,
		NoSSHKey:       r.NoSSHKey,
		ConsoleUnit:    unit,
		Passthrough:    append([]string{}, r.Passthrough...),
		Share9P:        r.Share9P,
		GDBPort:        r.GDBPort,
		TPM:            tpm,
		Phase:          model.Created,
	}
	if guest.arch != model.AMD64 {
		vm.ArchName = guest.arch
	}
	if r.Share9P {
		if err = os.MkdirAll(c.share(r.Name), 0700); err != nil {
			return vm, err
		}
		if err = os.Chmod(c.share(r.Name), 0700); err != nil {
			return vm, err
		}
	}
	return vm, c.save(vm)
}

// caller is the user who sent the current request, or nil when its context
// carries no peer credentials, as in tests that call Handle directly.
func (c *Controller) caller() *model.Owner {
	id, ok := peer.FromContext(c.ctx)
	if !ok {
		return nil
	}
	o := &model.Owner{UID: id.UID}
	if u, err := user.LookupId(strconv.FormatUint(uint64(id.UID), 10)); err == nil {
		o.User = u.Username
	}
	return o
}

// checkSSHKeys validates the creating user's public key and refuses a VM no
// SSH key would reach, unless the request accepts that. It returns the key's
// authorized_keys line.
func (c *Controller) checkSSHKeys(r protocol.Request) (string, error) {
	line := ""
	if r.PublicKey != "" {
		k, err := sshkey.Parse(r.PublicKey)
		if err != nil {
			return "", err
		}
		line = k.String()
	}
	keys, err := c.authorizedKeys(model.VM{Name: r.Name, PublicKey: line})
	if err != nil {
		return "", err
	}
	if len(keys) == 0 && !r.NoSSHKey {
		return "", fmt.Errorf("no SSH key would reach the guest, so SSH can't log in: set identity or public_key in the client's vmlab/client.toml, or ssh_authorized_keys in vmlab.toml; --no-ssh-key creates the VM anyway")
	}
	return line, nil
}

// sshKeysCheck reports the host's ssh_authorized_keys. Without it a guest
// gets only its creator's key, so it warns rather than fails.
func (c *Controller) sshKeysCheck() protocol.DoctorCheck {
	check := protocol.DoctorCheck{Name: "ssh-authorized-keys", OK: true}
	if c.Config.SSHAuthorizedKeys == "" {
		check.Warn = true
		check.Detail = "ssh_authorized_keys is unset: guests get only their creator's public key, and vm create fails without one"
		return check
	}
	keys, err := c.hostKeys()
	switch {
	case err != nil:
		check.OK, check.Detail = false, err.Error()
	case len(keys) == 0:
		check.Warn = true
		check.Detail = c.Config.SSHAuthorizedKeys + " has no keys"
	default:
		check.Detail = fmt.Sprintf("%s: %d key(s)", c.Config.SSHAuthorizedKeys, len(keys))
	}
	return check
}

func (c *Controller) helper(program string) string {
	return filepath.Join(c.Config.HelperRoot, filepath.Base(program))
}

// initHost only creates the administrator-configured namespace. No dataset
// name or host command is supplied by the requesting client.
func (c *Controller) initHost(confirm bool) error {
	if !confirm {
		return needsConfirm("host initialization requires --confirm")
	}
	if c.Config.StorageBackend == config.StorageFile {
		return c.initFileStorage()
	}
	if err := config.Dataset(c.Config.ZFSRoot); err != nil {
		return err
	}
	if !strings.Contains(c.Config.ZFSRoot, "/") {
		return fmt.Errorf("ZFS root must be a dataset below a pool")
	}
	if _, err := c.run(zfs, "list", "-H", "-o", "name", c.Config.ZFSRoot); err == nil {
		return nil
	}
	_, err := c.run(zfs, "create", "-p", "-o", "canmount=off", "-o", "mountpoint=none", c.Config.ZFSRoot)
	return err
}

// needsConfirm is a refusal that --confirm lifts: the request would destroy
// or discard something that can't be recovered. Handle marks its response,
// so a client can ask and send the request again with confirm.
type needsConfirm string

func (e needsConfirm) Error() string { return string(e) }
