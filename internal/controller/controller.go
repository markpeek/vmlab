// Package controller owns privileged policy and serializes lab mutations.
package controller

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"bhyve-automation-go/internal/config"
	"bhyve-automation-go/internal/model"
	"bhyve-automation-go/internal/protocol"
	"bhyve-automation-go/internal/runner"
	"bhyve-automation-go/internal/stats"
	"bhyve-automation-go/internal/store"
)

const (
	zfs               = "/sbin/zfs"
	bhyve             = "/usr/sbin/bhyve"
	bhyvectl          = "/usr/sbin/bhyvectl"
	daemonProgram     = "/usr/sbin/daemon"
	savecore          = "/sbin/savecore"
	kgdb              = "/usr/local/bin/kgdb"
	ifconfig          = "/sbin/ifconfig"
	supervisorProgram = "/usr/local/libexec/bhyve-lab-supervise"
	consoleProgram    = "/usr/local/libexec/bhyve-lab-console"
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
	mu         sync.Mutex
	ctx        context.Context
}

func New(cfg config.Config, r runner.Runner) (*Controller, error) {
	cfg.Normalize()
	if e := cfg.Validate(); e != nil {
		return nil, e
	}
	for _, dir := range []string{cfg.ArtifactRoot, filepath.Join(cfg.RuntimeRoot(), "vms"), filepath.Join(cfg.StateRoot, "templates"), filepath.Join(cfg.StateRoot, "symbols"), filepath.Join(cfg.StateRoot, "vms")} {
		if e := os.MkdirAll(dir, 0750); e != nil {
			return nil, e
		}
	}
	c := &Controller{Config: cfg, Runner: r, Statistics: nativeStats{}, Clock: realClock{}, ctx: context.Background()}
	c.Processes = hostProcesses{r}
	return c, nil
}
func (c *Controller) Handle(ctx context.Context, r protocol.Request) protocol.Response {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ctx = ctx
	if e := r.Validate(); e != nil {
		return protocol.Failure(e)
	}
	if r.Operation != "host_init" && r.Operation != "host_doctor" && r.Operation != "template_list" && r.Operation != "symbols_list" {
		if e := config.Name(r.Name); e != nil {
			return protocol.Failure(e)
		}
	}
	data, msg, e := c.dispatch(r)
	if e != nil {
		return protocol.Failure(e)
	}
	if r.Operation == "host_doctor" {
		checks := data.([]protocol.DoctorCheck)
		ok := true
		for _, check := range checks {
			ok = ok && check.OK
		}
		return protocol.Status(ok, msg, data)
	}
	return protocol.Success(msg, data)
}
func (c *Controller) dispatch(r protocol.Request) (any, string, error) {
	switch r.Operation {
	case "host_init":
		return nil, "configured ZFS root is ready", c.initHost(r.Confirm)
	case "host_doctor":
		checks := c.doctor()
		message := "host is ready"
		for _, v := range checks {
			if !v.OK {
				message = "host has failed checks"
			}
		}
		return checks, message, nil
	case "template_import":
		v, e := c.importTemplate(r)
		return v, "template imported", e
	case "template_list":
		v, e := store.List[model.Template](c.stateDir("templates"))
		return v, "templates", e
	case "template_remove":
		e := c.removeTemplate(r)
		return nil, "template removed", e
	case "symbols_register":
		v, e := c.registerSymbols(r)
		return v, "symbols registered", e
	case "symbols_list":
		v, e := store.List[model.SymbolSet](c.stateDir("symbols"))
		return v, "symbol sets", e
	case "vm_create":
		v, e := c.create(r)
		return v, "VM created", e
	case "vm_start":
		v, e := c.start(r.Name)
		return v, "VM started", e
	case "vm_status", "run_status":
		v, e := c.status(r.Name)
		return v, "VM status", e
	case "vm_stats":
		v, e := c.status(r.Name)
		if e != nil {
			return nil, "", e
		}
		if v.Phase != model.Running {
			return nil, "", fmt.Errorf("VM is not running")
		}
		s, e := c.Statistics.Read(v.Name, v.CPUs)
		return s, "VM stats", e
	case "vm_stop":
		v, e := c.stop(r.Name, r.Force)
		return v, "stop requested", e
	case "vm_reset":
		v, e := c.status(r.Name)
		if e == nil && v.Phase != model.Running {
			e = fmt.Errorf("VM is not running")
		}
		if e == nil {
			_, e = c.run(bhyvectl, "--vm="+r.Name, "--force-reset")
		}
		return v, "VM reset", e
	case "vm_destroy", "run_clean":
		e := c.destroy(r.Name, r.Confirm && r.Operation == "vm_destroy")
		return nil, "VM destroyed", e
	case "vm_console":
		v, e := c.status(r.Name)
		if e == nil && v.Phase != model.Running {
			e = fmt.Errorf("VM is not running")
		}
		return filepath.Join(c.runtime(r.Name), "console.sock"), "console broker ready", e
	case "vm_logs":
		v, e := c.logs(r.Name, r.Lines)
		return v, "VM logs", e
	case "run_start":
		r = protocol.Request{Name: r.Name, Template: r.Template, Symbols: r.Symbols, Disposable: true}
		if _, e := c.create(r); e != nil {
			return nil, "", e
		}
		v, e := c.start(r.Name)
		return v, "run started", e
	case "run_collect":
		v, e := c.collect(r.Name)
		return v, "run collected", e
	case "run_analyze":
		v, e := c.analyze(r.Name, r.Modules)
		return v, "run analyzed", e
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
func (c *Controller) share(name string) string {
	return filepath.Join(c.Config.StateRoot, "shares", name)
}
func (c *Controller) save(v model.VM) error { return store.Write(c.path("vms", v.Name), v) }
func (c *Controller) load(name string) (model.VM, error) {
	var v model.VM
	if e := config.Name(name); e != nil {
		return v, e
	}
	if e := store.Read(c.path("vms", name), &v); e != nil {
		return v, e
	}
	if v.Name != name || v.Dataset != c.Config.VMDataset(name) || v.Disk != "/dev/zvol/"+v.Dataset+"/disk" || v.DumpDataset != v.Dataset+"/dump" || v.DumpDevice != "/dev/zvol/"+v.DumpDataset {
		return v, fmt.Errorf("VM state does not match owned resources")
	}
	if e := config.Name(v.Symbols); e != nil {
		return v, e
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
	return v, nil
}
func (c *Controller) validateDevices(passthrough []string, share9P bool, gdbPort *uint16) error {
	for i, p := range passthrough {
		if e := config.PCI(p); e != nil {
			return e
		}
		if slices.Contains(passthrough[:i], p) {
			return fmt.Errorf("PCI device %s is listed twice", p)
		}
		if !slices.Contains(c.Config.AllowedPassthrough, p) {
			return fmt.Errorf("PCI device %s is not allowlisted", p)
		}
	}
	if len(passthrough) > 26 || (share9P && len(passthrough) > 25) {
		return fmt.Errorf("PCI passthrough slots exhausted")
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
func (c *Controller) doctor() []protocol.DoctorCheck {
	checks := []protocol.DoctorCheck{}
	for _, p := range []string{zfs, bhyve, bhyvectl, daemonProgram, savecore, kgdb, ifconfig, "/sbin/gpart", "/sbin/mount", "/sbin/umount", c.helper(supervisorProgram), c.helper(consoleProgram)} {
		info, e := os.Stat(p)
		ok := e == nil && info.Mode().IsRegular()
		detail := "missing"
		if ok {
			detail = "present"
		}
		checks = append(checks, protocol.DoctorCheck{Name: "binary:" + p, OK: ok, Detail: detail})
	}
	modules, _ := c.run("/sbin/kldstat", "-v")
	for _, item := range []struct {
		name    string
		aliases []string
	}{{"vmm", []string{"vmm"}}, {"nmdm", []string{"nmdm"}}, {"tuntap", []string{"if_tuntap", "if_tap"}}, {"bridge", []string{"if_bridge"}}} {
		ok := kernelRegistered(modules, item.aliases)
		checks = append(checks, protocol.DoctorCheck{Name: "kernel:" + item.name, OK: ok, Detail: map[bool]string{true: "available (built-in or loaded)", false: "not available"}[ok]})
	}
	for name, p := range map[string]string{"firmware": c.Config.Firmware, "ssh-authorized-key": c.Config.SSHAuthorizedKey} {
		if p == "" {
			continue
		}
		s, e := os.Stat(p)
		checks = append(checks, protocol.DoctorCheck{Name: name, OK: e == nil && s.Mode().IsRegular(), Detail: p})
	}
	_, e := c.run(zfs, "list", "-H", "-o", "name", c.Config.ZFSRoot)
	return append(checks, protocol.DoctorCheck{Name: "zfs-root", OK: e == nil, Detail: c.Config.ZFSRoot})
}
func (c *Controller) create(r protocol.Request) (v model.VM, err error) {
	for _, s := range []string{r.Name, r.Template, r.Symbols} {
		if e := config.Name(s); e != nil {
			return v, e
		}
	}
	if exists(c.path("vms", r.Name)) {
		return v, fmt.Errorf("VM already exists")
	}
	var t model.Template
	if e := store.Read(c.path("templates", r.Template), &t); e != nil {
		return v, e
	}
	if t.Dataset != c.Config.TemplateDataset(r.Template) || t.Snapshot != t.Dataset+"@ready" {
		return v, fmt.Errorf("invalid template state")
	}
	var symbols model.SymbolSet
	if e := store.Read(c.path("symbols", r.Symbols), &symbols); e != nil {
		return v, e
	}
	if e := c.validateDevices(r.Passthrough, r.Share9P, r.GDBPort); e != nil {
		return v, e
	}
	mem := c.Config.DefaultMemory
	if r.Memory != nil {
		mem = *r.Memory
	}
	if e := config.Size(mem); e != nil {
		return v, e
	}
	cpus := c.Config.DefaultCPUs
	if r.CPUs != nil {
		cpus = *r.CPUs
	}
	if cpus == 0 {
		return v, fmt.Errorf("cpus must be positive")
	}
	used, e := store.List[model.VM](c.stateDir("vms"))
	if e != nil {
		return v, e
	}
	units, taps := map[uint16]bool{}, map[uint16]bool{}
	for _, vm := range used {
		// A device or port held by another VM would only fail later, in bhyve.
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
		list, e := c.run(ifconfig, "-l")
		if e != nil {
			return v, e
		}
		for n := range tapUnits(list) {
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
	ds := c.Config.VMDataset(r.Name)
	if e = c.datasetChild(ds); e != nil {
		return v, e
	}
	// zfs create -p and clone -p succeed silently when the target exists, so
	// -p is used only for the shared parent. Creating ds itself then fails on a
	// leftover dataset instead of letting the rollback below destroy it.
	if _, e = c.run(zfs, "create", "-p", "-o", "canmount=off", "-o", "mountpoint=none", c.Config.ZFSRoot+"/vms"); e != nil {
		return v, e
	}
	if _, e = c.run(zfs, "create", "-o", "canmount=off", "-o", "mountpoint=none", ds); e != nil {
		return v, e
	}
	defer func() {
		if err != nil {
			_, _ = c.run(zfs, "destroy", "-r", ds)
			if r.Share9P {
				_ = os.RemoveAll(c.share(r.Name))
			}
		}
	}()
	if _, e = c.run(zfs, "clone", t.Snapshot, ds+"/disk"); e != nil {
		return v, e
	}
	if _, e = c.run(zfs, "create", "-V", c.Config.DumpSize, ds+"/dump"); e != nil {
		return v, e
	}
	v = model.VM{Record: model.NewRecord(), Name: r.Name, Template: r.Template, Symbols: r.Symbols, Dataset: ds, Disk: "/dev/zvol/" + ds + "/disk", DumpDataset: ds + "/dump", DumpDevice: "/dev/zvol/" + ds + "/dump", Memory: mem, CPUs: cpus, ConsoleUnit: unit, Tap: fmt.Sprintf("tap%d", tap), Address: address, Disposable: r.Disposable, Passthrough: append([]string{}, r.Passthrough...), Share9P: r.Share9P, GDBPort: r.GDBPort, Phase: model.Created, CreatedAt: c.now()}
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

func (c *Controller) helper(program string) string {
	return filepath.Join(c.Config.HelperRoot, filepath.Base(program))
}

// initHost only creates the administrator-configured namespace. No dataset
// name or host command is supplied by the requesting client.
func (c *Controller) initHost(confirm bool) error {
	if !confirm {
		return fmt.Errorf("host initialization requires --confirm")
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
