package controller

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"vmlab/internal/config"
	"vmlab/internal/model"
	"vmlab/internal/peer"
	"vmlab/internal/protocol"
	"vmlab/internal/runner"
	"vmlab/internal/store"
	"vmlab/internal/upgrade"
)

// Inspect returns a controller that reads cfg's state without changing it.
// Unlike New it creates no directories and moves nothing, so vmlabd --check
// can run it while an earlier release's vmlabd still owns the state.
func Inspect(cfg config.Config) (*Controller, error) {
	cfg.Normalize()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if err := cfg.ResolveStorageRoots(); err != nil {
		return nil, err
	}
	allow, err := peer.ParseAllow(cfg.OutboundAllow)
	if err != nil {
		return nil, fmt.Errorf("outbound_allow: %w", err)
	}
	real := &runner.Real{DryRun: cfg.DryRun}
	c := &Controller{
		Config:        cfg,
		Runner:        queryRunner{real},
		Clock:         realClock{},
		VMMMaxCPUs:    vmmMaxCPUs,
		outboundAllow: allow,
		ctx:           context.Background(),
	}
	real.Limits = c.commandLimits
	// vm start's refusals depend on the host, as an emulated VM's does.
	hostOS, hostArch := hostSystem(cfg)
	c.hostArch, c.platform = hostArch, newPlatform(c, hostOS)
	return c, nil
}

// queryRunner runs only zfs get, the one host command the upgrade report
// needs (for the free space under zfs_root), so the controller Inspect
// returns can't change the host.
type queryRunner struct{ runner.Runner }

func (q queryRunner) Run(ctx context.Context, program string, args []string, stdin []byte) (runner.Output, error) {
	if program != zfs || len(args) == 0 || args[0] != "get" {
		return runner.Output{}, fmt.Errorf("vmlabd --check runs only zfs get, not %s %s", program, strings.Join(args, " "))
	}
	return q.Runner.Run(ctx, program, args, stdin)
}

// UpgradeReport lists what starting this release's vmlabd changes: settings
// whose values differ from those the running vmlabd recorded, upgrade steps
// the running vmlabd's release hasn't had, and VMs that will move or refuse
// to start. Findings are warnings: none stops vmlabd from starting.
func (c *Controller) UpgradeReport() []protocol.DoctorCheck {
	// make install runs the check on a new host too, before vmlabd has
	// created its state: no settings, upgrade steps or VMs to report.
	if _, err := os.Stat(c.Config.StateRoot); errors.Is(err, fs.ErrNotExist) {
		return []protocol.DoctorCheck{{
			Name:   "settings",
			OK:     true,
			Detail: fmt.Sprintf("a first install: %s doesn't exist yet, so there is nothing to upgrade", c.Config.StateRoot),
		}}
	}
	checks, generation := c.settingChecks()
	// Defaults that can be wrong for this host, which no setting change
	// shows: a lab_cidr kept from an earlier release's default overlaps the
	// subnets FreeBSD's network tests use, and data disks, on by default,
	// may be allowed more than the free space.
	for _, check := range []protocol.DoctorCheck{c.labCIDRCheck(), c.dataDisksCheck()} {
		if check.Warn || !check.OK {
			checks = append(checks, check)
		}
	}
	checks = append(checks, c.upgradeNotes(generation)...)
	return append(checks, c.vmChecks()...)
}

// settingChecks compares the effective settings with the snapshot the
// running vmlabd saved, and returns that snapshot's generation: 0 when
// there is none.
func (c *Controller) settingChecks() ([]protocol.DoctorCheck, int) {
	check := protocol.DoctorCheck{
		Name: "settings",
		OK:   true,
	}
	old, found, err := upgrade.Load(c.Config)
	switch {
	case err != nil:
		check.Warn = true
		check.Detail = fmt.Sprintf("can't read the settings vmlabd last started with: %v; run vmlabd --check as root", err)
		return []protocol.DoctorCheck{check}, upgrade.Generation
	case !found:
		check.Detail = "no record of the settings vmlabd last started with (releases before this one keep none), so changed defaults can't be listed; the vm checks show their effect"
		return []protocol.DoctorCheck{check}, 0
	}
	cur, err := upgrade.Capture(c.Config)
	if err != nil {
		check.OK, check.Detail = false, err.Error()
		return []protocol.DoctorCheck{check}, old.Generation
	}
	checks := []protocol.DoctorCheck{}
	added := []string{}
	for _, change := range upgrade.Diff(old, cur) {
		if change.Added && !change.New.FromFile {
			added = append(added, change.Key)
			continue
		}
		checks = append(checks, protocol.DoctorCheck{
			Name:   "setting:" + change.Key,
			OK:     true,
			Detail: changeDetail(change),
			Warn:   true,
		})
	}
	if len(added) > 0 {
		checks = append(checks, protocol.DoctorCheck{
			Name:   "new-settings",
			OK:     true,
			Detail: strings.Join(added, ", ") + ": new in this release, at their defaults (vmlab.toml.example describes them)",
		})
	}
	if len(checks) == 0 {
		check.Detail = "the same as when vmlabd last started"
		checks = append(checks, check)
	}
	return checks, old.Generation
}

// changeDetail says how a setting changes and, for a changed default, how
// to keep the old value.
func changeDetail(change upgrade.Change) string {
	was, now := upgrade.Show(change.Old.Value), upgrade.Show(change.New.Value)
	switch {
	case change.Added:
		return fmt.Sprintf("new in this release; vmlab.toml sets it to %s", now)
	case change.New.FromFile:
		return fmt.Sprintf("vmlab.toml changes it from %s to %s", was, now)
	case change.Old.FromFile:
		return fmt.Sprintf("vmlab.toml no longer sets it, so it changes from %s to the default %s", was, now)
	}
	return fmt.Sprintf("its default changes from %s to %s; to keep the old value, add %s = %s to vmlab.toml", was, now, change.Key, was)
}

// upgradeNote is an upgrade step that settings can't show. since is the
// upgrade.Generation that brought it; check returns its detail, or "" when
// this host doesn't need it.
type upgradeNote struct {
	name  string
	since int
	check func(c *Controller) string
}

var upgradeNotes = []upgradeNote{
	{
		name:  "rc-script",
		since: 1,
		check: (*Controller).rcScriptNote,
	},
	{
		name:  "guest-hook",
		since: 1,
		check: (*Controller).guestHookNote,
	},
	{
		name:  "skill",
		since: 1,
		check: (*Controller).skillNote,
	},
}

// upgradeNotes returns the notes for releases after generation that apply
// to this host.
func (c *Controller) upgradeNotes(generation int) []protocol.DoctorCheck {
	checks := []protocol.DoctorCheck{}
	for _, note := range upgradeNotes {
		if note.since <= generation {
			continue
		}
		if detail := note.check(c); detail != "" {
			checks = append(checks, protocol.DoctorCheck{
				Name:   "upgrade:" + note.name,
				OK:     true,
				Detail: detail,
				Warn:   true,
			})
		}
	}
	return checks
}

// rcRuntime is where rc.d/vmlabd keeps its pidfiles, whatever socket_path
// says; a variable for tests.
var rcRuntime = "/var/run/vmlab"

// rcScriptNote finds a vmlabd started by the FreeBSD rc script from before
// daemon(8) supervised it. That script's daemon.pid holds vmlabd's own PID
// and it wrote no vmlabd.pid; the current script checks daemon.pid for
// daemon(8), so `service vmlabd stop` no longer finds the old vmlabd.
func (c *Controller) rcScriptNote() string {
	if runtime.GOOS != "freebsd" {
		return ""
	}
	daemonPID := filepath.Join(rcRuntime, "daemon.pid")
	pid, err := readPID(daemonPID)
	if err != nil || !processLive(pid) || exists(filepath.Join(rcRuntime, "vmlabd.pid")) {
		return ""
	}
	return fmt.Sprintf("the running vmlabd was started by an earlier rc script that service vmlabd can't stop; stop it with kill $(cat %s), then run service vmlabd start", daemonPID)
}

// guestHookNote names the templates whose FreeBSD guests apply their seed
// with the rc.d hook in the image, which this release changed: the hook now
// prints the line vm wait looks for and removes a zfs.ko that wouldn't
// match a delivered kernel.
func (c *Controller) guestHookNote() string {
	templates, err := store.List[model.Template](c.stateDir("templates"))
	if err != nil {
		return ""
	}
	vms, err := store.List[model.VM](c.stateDir("vms"))
	if err != nil {
		return ""
	}
	seeded := map[string]bool{}
	for _, vm := range vms {
		if vm.GuestOS() == model.FreeBSD && vm.Provisioning() == model.ProvisionSeed {
			seeded[vm.Template] = true
		}
	}
	names := []string{}
	for _, tmpl := range templates {
		if tmpl.GuestOS() == model.FreeBSD && (seeded[tmpl.Name] || tmpl.RootFS == model.RootZFS || c.Config.Hypervisor == config.QEMU) {
			names = append(names, tmpl.Name)
		}
	}
	if len(names) == 0 {
		return ""
	}
	slices.Sort(names)
	hook := filepath.Join(c.shareRoot(), "guest/freebsd/vmlab")
	subject := "template " + names[0] + " boots"
	if len(names) > 1 {
		subject = "templates " + strings.Join(names, ", ") + " boot"
	}
	return fmt.Sprintf("%s FreeBSD by seed provisioning; where an image's /etc/rc.d/vmlab is from an earlier release, install %s in it (guest/freebsd/README.md)", subject, hook)
}

// shareRoot is the share/vmlab directory make install filled. It installs
// the helpers in PREFIX/libexec, so helper_root names the prefix.
func (c *Controller) shareRoot() string {
	return filepath.Join(filepath.Dir(c.Config.HelperRoot), "share/vmlab")
}

// skillNote asks users to link their agents' vmlab skill to the one make
// install now keeps under share. Earlier releases' make install-skill copied
// it, and upgrades never updated those copies; vmlabd can't see them in
// users' home directories, so the note names the step for every user.
func (c *Controller) skillNote() string {
	share := filepath.Join(c.shareRoot(), "skills/vmlab")
	if !exists(filepath.Join(share, "SKILL.md")) {
		return ""
	}
	return fmt.Sprintf("agents' vmlab skills installed by an earlier release are copies that upgrades don't update; as each user, run make install-skill SKILLS_DIR=DIR (such as ~/.claude/skills) to link DIR/vmlab to %s", share)
}

// vmChecks reports VMs whose next start moves them to another address or
// is refused under the current settings, from their records alone.
func (c *Controller) vmChecks() []protocol.DoctorCheck {
	entries, err := os.ReadDir(c.stateDir("vms"))
	if err != nil {
		return []protocol.DoctorCheck{{
			Name:   "vms",
			OK:     true,
			Detail: fmt.Sprintf("can't read the VM records: %v", err),
			Warn:   true,
		}}
	}
	checks := []protocol.DoctorCheck{}
	count := 0
	for _, entry := range entries {
		name, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || config.Name(name) != nil {
			continue
		}
		count++
		if detail := c.vmProblem(name); detail != "" {
			checks = append(checks, protocol.DoctorCheck{
				Name:   "vm:" + name,
				OK:     true,
				Detail: detail,
				Warn:   true,
			})
		}
	}
	if len(checks) > 0 {
		return checks
	}
	detail := fmt.Sprintf("all %d VMs start as recorded", count)
	switch count {
	case 0:
		detail = "no VMs"
	case 1:
		detail = "the VM starts as recorded"
	}
	return []protocol.DoctorCheck{{
		Name:   "vms",
		OK:     true,
		Detail: detail,
	}}
}

// vmProblem says what the VM named name's next start does differently from
// its last, or "" when nothing.
func (c *Controller) vmProblem(name string) string {
	vm, err := c.load(name)
	if err != nil {
		return fmt.Sprintf("can't read its record: %v", err)
	}
	if err = c.startRefusal(vm); err != nil {
		return "won't start: " + err.Error()
	}
	address, err := c.labAddress(vm)
	if err != nil {
		return "won't start: " + err.Error()
	}
	if vm.Address != "" && vm.Address != address {
		return fmt.Sprintf("moves from %s to %s at its next start, as lab_cidr is %s", vm.Address, address, c.Config.LabCIDR)
	}
	return ""
}
