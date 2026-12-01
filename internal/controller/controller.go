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
	platform   platform
	hostArch   string
	mu         sync.Mutex
	ctx        context.Context
}

func New(cfg config.Config, r runner.Runner) (*Controller, error) {
	cfg.Normalize()
	if e := cfg.Validate(); e != nil {
		return nil, e
	}
	if e := cfg.ResolveStorageRoots(); e != nil {
		return nil, e
	}
	for _, dir := range []string{cfg.ArtifactRoot, filepath.Join(cfg.RuntimeRoot(), "vms"), filepath.Join(cfg.StateRoot, "templates"), filepath.Join(cfg.StateRoot, "kernels"), filepath.Join(cfg.StateRoot, "vms")} {
		if e := os.MkdirAll(dir, 0750); e != nil {
			return nil, e
		}
	}
	c := &Controller{
		Config:     cfg,
		Runner:     r,
		Statistics: nativeStats{},
		Clock:      realClock{},
		ProxyProbe: probeProxy,
		VMMMaxCPUs: vmmMaxCPUs,
		ctx:        context.Background(),
	}
	hostOS, hostArch := hostSystem(cfg)
	c.hostArch, c.platform = hostArch, newPlatform(c, hostOS)
	c.Processes = c.platform.processes(r)
	if real, ok := r.(*runner.Real); ok && real.Limits == nil {
		real.Limits = c.commandLimits
	}
	if e := c.migrateSymbolSets(); e != nil {
		return nil, fmt.Errorf("moving symbol sets into the kernel store: %w", e)
	}
	return c, nil
}

// unnamedOperations act on the whole lab rather than one named resource.
var unnamedOperations = []protocol.Operation{
	protocol.HostDoctor,
	protocol.HostInit,
	protocol.KernelList,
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
	if e := r.Validate(); e != nil {
		return protocol.Failure(e)
	}
	if !slices.Contains(unnamedOperations, r.Operation) {
		if e := config.Name(r.Name); e != nil {
			return protocol.Failure(e)
		}
	}
	data, msg, e := c.dispatch(r)
	if e != nil {
		return protocol.Failure(e)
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
		v, e := c.listKernels()
		return v, "kernels", e
	case protocol.KernelRegister:
		v, e := c.registerKernel(r)
		return v, "kernel registered", e
	case protocol.KernelRemove:
		return nil, "kernel removed", c.removeKernel(r.Name)
	case protocol.RunAnalyze:
		v, e := c.analyze(r.Name, r.Modules)
		return v, "run analyzed", e
	case protocol.RunClean, protocol.VMDestroy:
		e := c.destroy(r.Name, r.Confirm && r.Operation == protocol.VMDestroy)
		return nil, "VM destroyed", e
	case protocol.RunCollect:
		v, e := c.collect(r.Name)
		return v, "run collected", e
	case protocol.RunExport:
		v, e := c.exportRun(r.Name)
		return v, "run exported", e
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
			Provisioning: r.Provisioning,
			DumpMethod:   r.DumpMethod,
			KernelArgs:   r.KernelArgs,
			GuestDebug:   r.GuestDebug,
			TPM:          r.TPM,
			PublicKey:    r.PublicKey,
			NoSSHKey:     r.NoSSHKey,
		}
		if _, e := c.create(r); e != nil {
			return nil, "", e
		}
		v, e := c.start(r.Name)
		return v, "run started", e
	case protocol.RunStatus, protocol.VMStatus:
		v, e := c.status(r.Name)
		return v, "VM status", e
	case protocol.TemplateImport:
		v, e := c.importTemplate(r)
		return v, "template imported", e
	case protocol.TemplateList:
		v, e := store.List[model.Template](c.stateDir("templates"))
		return v, "templates", e
	case protocol.TemplateRemove:
		e := c.removeTemplate(r)
		return nil, "template removed", e
	case protocol.VMBuild:
		v, e := c.buildVM(r.Name)
		message := "new generation " + v.Name
		if e == nil && len(v.Changed) == 0 {
			message = "build unchanged; VM boots " + v.Name
		}
		return v, message, e
	case protocol.VMConsole:
		v, e := c.status(r.Name)
		if e == nil && v.Phase != model.Running {
			e = fmt.Errorf("VM is not running")
		}
		return filepath.Join(c.runtime(r.Name), "console.sock"), "console broker ready", e
	case protocol.VMCreate:
		v, e := c.create(r)
		return v, "VM created", e
	case protocol.VMGenerationPin:
		v, e := c.pinGeneration(r)
		return v, "generation pinned as " + r.Kernel, e
	case protocol.VMGenerations:
		v, e := c.listGenerations(r.Name)
		return v, "generations", e
	case protocol.VMList:
		v, e := c.list()
		return v, "VMs", e
	case protocol.VMLogs:
		v, e := c.logs(r.Name, r.Lines)
		return v, "VM logs", e
	case protocol.VMReset:
		v, e := c.status(r.Name)
		if e == nil && v.Phase != model.Running {
			e = fmt.Errorf("VM is not running")
		}
		if e == nil {
			e = c.engineFor(v).reset(v)
		}
		return v, "VM reset", e
	case protocol.VMSet:
		v, e := c.setResources(r)
		return v, "VM settings changed", e
	case protocol.VMSetKernel:
		v, e := c.setKernel(r)
		return v, "VM kernel changed", e
	case protocol.VMStart:
		// Starting a running VM succeeds, as stopping a stopped one does,
		// unless the request asks for something only a start can do.
		if r.Generation == nil && !r.Repair {
			v, e := c.status(r.Name)
			if e != nil || v.Phase == model.Running {
				return v, "VM was already running", e
			}
		}
		v, e := c.startWith(r.Name, r.Repair, r.Generation)
		return v, "VM started", e
	case protocol.VMStats:
		v, e := c.status(r.Name)
		if e != nil {
			return nil, "", e
		}
		if v.Phase != model.Running {
			return nil, "", fmt.Errorf("VM is not running")
		}
		if !c.engineFor(v).features(v).stats {
			return nil, "", fmt.Errorf("statistics are not available for emulated VMs")
		}
		s, e := c.engineFor(v).stats(v)
		return s, "VM stats", e
	case protocol.VMStop:
		v, e := c.status(r.Name)
		if e != nil || v.Phase != model.Running {
			// Stopping a VM that isn't running succeeds, so stopping
			// several VMs doesn't fail on one already down.
			return v, "VM was not running", e
		}
		v, e = c.stop(r.Name, r.Force)
		return v, "VM stopped", e
	case protocol.VMTPMReset:
		v, e := c.resetTPM(r.Name, r.Confirm)
		return v, "TPM reset to its manufactured state", e
	}
	return nil, "", fmt.Errorf("unknown operation")
}
func (c *Controller) run(p string, args ...string) (string, error) {
	o, e := c.Runner.Run(c.ctx, p, args, nil)
	return string(o.Stdout), e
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

// save stores v. The reported TPM device is derived state and is not stored.
func (c *Controller) save(v model.VM) error {
	v.TPMDevice, v.Problem = nil, ""
	return store.Write(c.path("vms", v.Name), v)
}
func (c *Controller) load(name string) (model.VM, error) {
	var v model.VM
	if e := config.Name(name); e != nil {
		return v, e
	}
	if e := store.Read(c.path("vms", name), &v); e != nil {
		if errors.Is(e, fs.ErrNotExist) {
			return v, fmt.Errorf("no VM named %s", name)
		}
		return v, e
	}
	if v.Name != name {
		return v, fmt.Errorf("VM state does not match owned resources")
	}
	if e := c.validateVMStorage(v); e != nil {
		return v, e
	}
	switch {
	case v.Build == nil && v.Generation != 0, v.Build != nil && (v.Kernel != "" || v.Generation == 0):
		return v, fmt.Errorf("VM %s has an inconsistent kernel record", name)
	case v.Build == nil:
		if e := config.Name(v.Kernel); e != nil {
			return v, fmt.Errorf("VM %s: kernel: %w", name, e)
		}
	default:
		if _, e := kernelKind(v.Build.Kind); e != nil {
			return v, e
		}
	}
	if e := config.Size(v.Memory); e != nil {
		return v, e
	}
	if v.CPUs == 0 {
		return v, fmt.Errorf("invalid CPU count")
	}
	if e := config.Interface(v.Tap); e != nil {
		return v, e
	}
	// State files are not trusted to carry policy decisions made at creation.
	if e := c.validateDevices(v.Passthrough, v.Share9P, v.GDBPort); e != nil {
		return v, e
	}
	if e := validateGuest(v); e != nil {
		return v, e
	}
	if v.TPM != "" && v.TPM != model.TPMSwtpm {
		return v, fmt.Errorf("unknown TPM type %q", v.TPM)
	}
	if e := c.checkFeatures(v); e != nil {
		return v, e
	}
	v.TPMDevice = nil
	return v, nil
}
func (c *Controller) validateDevices(passthrough []string, share9P bool, gdbPort *uint16) error {
	for i, p := range passthrough {
		if e := config.PassthroughSelector(c.Config.Hypervisor, p); e != nil {
			return e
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
	if e := config.Dataset(s); e != nil {
		return e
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
		if _, emulated, e := c.selectEngine(arch); e == nil {
			out.Architectures[arch] = map[bool]string{false: "hardware", true: "emulated"}[emulated]
		}
	}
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
		s, e := os.Stat(c.Config.Firmware)
		checks = append(checks, protocol.DoctorCheck{
			Name:   "firmware",
			OK:     e == nil && s.Mode().IsRegular(),
			Detail: c.Config.Firmware,
		})
	}
	checks = append(checks, c.sshKeysCheck())
	checks = append(checks, c.tpmCheck(), c.kernelStoreCheck(), c.dataDisksCheck())
	if c.Config.Hypervisor == config.QEMU || c.Config.AllowEmulation {
		checks = append(checks, c.linuxModulesCheck())
	}
	if c.Config.GuestProxy != "" {
		checks = append(checks, c.proxyCheck())
	}
	if c.Config.StorageBackend == config.StorageFile {
		e := c.checkFileStorage()
		detail := c.Config.StorageRoot
		if e != nil {
			detail = e.Error()
		}
		return append(checks, protocol.DoctorCheck{
			Name:   "file-storage",
			OK:     e == nil,
			Detail: detail,
		})
	}
	_, e := c.run(zfs, "list", "-H", "-o", "name", c.Config.ZFSRoot)
	return append(checks, protocol.DoctorCheck{
		Name:   "zfs-root",
		OK:     e == nil,
		Detail: c.Config.ZFSRoot,
	})
}
func (c *Controller) create(r protocol.Request) (v model.VM, err error) {
	for _, s := range []string{r.Name, r.Template} {
		if e := config.Name(s); e != nil {
			return v, e
		}
	}
	named, build, e := kernelChoice(r)
	if e != nil {
		return v, e
	}
	if exists(c.path("vms", r.Name)) {
		return v, fmt.Errorf("VM already exists")
	}
	if e := c.checkSocketPaths(r.Name); e != nil {
		return v, e
	}
	var t model.Template
	if e := store.Read(c.path("templates", r.Template), &t); e != nil {
		if errors.Is(e, fs.ErrNotExist) {
			return v, fmt.Errorf("no template named %s", r.Template)
		}
		return v, e
	}
	if e := c.validateTemplate(t, r.Template); e != nil {
		return v, e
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
			return v, fmt.Errorf("generations of an earlier VM %s remain in %s", r.Name, c.generationDir(r.Name))
		}
		defer func() {
			if err != nil {
				_ = os.RemoveAll(c.generationDir(r.Name))
				_ = c.collectGarbage()
			}
		}()
		if kern, _, e = c.takeGeneration(&pending, t.GuestOS()); e != nil {
			return v, e
		}
	} else if kern, e = c.namedKernel(named); e != nil {
		return v, e
	}
	if t.GuestOS() != kern.GuestOS() {
		return v, fmt.Errorf("template %s is a %s guest but kernel %s is for %s", t.Name, t.GuestOS(), kern.Name, kern.GuestOS())
	}
	if t.Arch() != kern.Arch() {
		return v, fmt.Errorf("template %s is for %s but kernel %s is for %s", t.Name, t.Arch(), kern.Name, kern.Arch())
	}
	guest, e := c.guestSettings(r, t, kern)
	if e != nil {
		return v, e
	}
	tpm, e := tpmType(r.TPM, t.TPM)
	if e != nil {
		return v, e
	}
	if e := c.checkFeatures(model.VM{
		HypervisorName: guest.hypervisor,
		ArchName:       guest.arch,
		Emulated:       guest.emulated,
		Passthrough:    r.Passthrough,
		Share9P:        r.Share9P,
		GDBPort:        r.GDBPort,
		TPM:            tpm,
	}); e != nil {
		return v, e
	}
	if e := c.validateDevices(r.Passthrough, r.Share9P, r.GDBPort); e != nil {
		return v, e
	}
	publicKey, e := c.checkSSHKeys(r)
	if e != nil {
		return v, e
	}
	mem := c.Config.DefaultMemory
	if r.Memory != nil {
		mem = *r.Memory
	}
	if _, e := config.MemoryBytes(mem); e != nil {
		return v, e
	}
	cpus := c.Config.DefaultCPUs
	if r.CPUs != nil {
		cpus = *r.CPUs
	}
	if cpus == 0 {
		return v, fmt.Errorf("cpus must be positive")
	}
	if e := c.checkLimits(model.VM{
		Name:           r.Name,
		HypervisorName: guest.hypervisor,
		Emulated:       guest.emulated,
		CPUs:           cpus,
		Memory:         mem,
	}, ""); e != nil {
		return v, e
	}
	used, e := store.List[model.VM](c.stateDir("vms"))
	if e != nil {
		return v, e
	}
	data, e := c.checkDataDisks(r.DataDisks, used)
	if e != nil {
		return v, e
	}
	units, taps := map[uint16]bool{}, map[uint16]bool{}
	for _, vm := range used {
		// A device or port held by another VM would only fail later, in the
		// hypervisor.
		for _, p := range r.Passthrough {
			if slices.Contains(vm.Passthrough, p) {
				return v, fmt.Errorf("PCI device %s is assigned to VM %s", p, vm.Name)
			}
		}
		if r.GDBPort != nil && vm.GDBPort != nil && *r.GDBPort == *vm.GDBPort {
			return v, fmt.Errorf("GDB port %d is assigned to VM %s", *r.GDBPort, vm.Name)
		}
		units[vm.ConsoleUnit] = true
		var n uint16
		if _, e = fmt.Sscanf(vm.Tap, "tap%d", &n); e == nil {
			taps[n] = true
		}
	}
	// Skip taps that exist on the host but are not in lab state, so the lab
	// never adopts, and later destroys, another tool's interface.
	if !c.Config.DryRun {
		host, e := c.platform.hostTaps()
		if e != nil {
			return v, e
		}
		for n := range host {
			taps[n] = true
		}
	}
	unit, e := firstFree(units)
	if e != nil {
		return v, e
	}
	tap, e := firstFree(taps)
	if e != nil {
		return v, e
	}
	address, e := addressFor(c.Config.LabCIDR, 10+tap)
	if e != nil {
		return v, e
	}
	hidden := guest.os == model.FreeBSD && guest.provisioning == model.ProvisionSeed
	v, e = c.createDisks(r.Name, t, data, hidden)
	if e != nil {
		return v, e
	}
	defer func() {
		if err != nil {
			_ = c.removeDisks(v)
			if r.Share9P {
				_ = os.RemoveAll(c.share(r.Name))
			}
		}
	}()
	v = model.VM{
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
		RootDevice:     t.RootDevice,
		GuestDebug:     r.GuestDebug,
		CPUs:           cpus,
		Memory:         mem,
		StorageBackend: v.StorageBackend,
		Dataset:        v.Dataset,
		Disk:           v.Disk,
		DumpDataset:    v.DumpDataset,
		DumpDevice:     v.DumpDevice,
		DumpMethod:     guest.dumpMethod,
		DataDisks:      v.DataDisks,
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
		v.ArchName = guest.arch
	}
	if r.Share9P {
		if e = os.MkdirAll(c.share(r.Name), 0700); e != nil {
			return v, e
		}
		if e = os.Chmod(c.share(r.Name), 0700); e != nil {
			return v, e
		}
	}
	return v, c.save(v)
}

// caller is the user who sent the current request, or nil when its context
// carries no peer credentials, as in tests that call Handle directly.
func (c *Controller) caller() *model.Owner {
	id, ok := peer.FromContext(c.ctx)
	if !ok {
		return nil
	}
	o := &model.Owner{UID: id.UID}
	if u, e := user.LookupId(strconv.FormatUint(uint64(id.UID), 10)); e == nil {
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
		k, e := sshkey.Parse(r.PublicKey)
		if e != nil {
			return "", e
		}
		line = k.String()
	}
	keys, e := c.authorizedKeys(model.VM{Name: r.Name, PublicKey: line})
	if e != nil {
		return "", e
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
	keys, e := c.hostKeys()
	switch {
	case e != nil:
		check.OK, check.Detail = false, e.Error()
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
		return fmt.Errorf("host initialization requires --confirm")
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
