package controller

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"vmlab/internal/config"
	"vmlab/internal/model"
	"vmlab/internal/protocol"
	"vmlab/internal/runner"
	"vmlab/internal/store"
	"vmlab/internal/upgrade"
)

// findCheck is the check named name in checks.
func findCheck(t *testing.T, checks []protocol.DoctorCheck, name string) protocol.DoctorCheck {
	t.Helper()
	for _, check := range checks {
		if check.Name == name {
			return check
		}
	}
	t.Fatalf("no check %s in %+v", name, checks)
	return protocol.DoctorCheck{}
}

// A VM's next start under the current settings is reported from its record:
// a move to another address, or why the start would be refused.
func TestVMChecks(t *testing.T) {
	dir, _, c := testController(t)
	seed(t, c, dir)
	vm := createTest(t, c, "case", false, true)
	if got := findCheck(t, c.vmChecks(), "vms"); got.Warn || got.Detail != "the VM starts as recorded" {
		t.Fatalf("%+v", got)
	}
	c.Config.LabCIDR = "172.30.9.0/24"
	if got := findCheck(t, c.vmChecks(), "vm:case"); !got.OK || !got.Warn || got.Detail != "moves from 10.231.0.10 to 172.30.9.10 at its next start, as lab_cidr is 172.30.9.0/24" {
		t.Fatalf("%+v", got)
	}
	c.Config.LabCIDR = "10.231.0.0/24"
	// The valid size comes last, for the checks below.
	for _, tc := range []struct{ memory, want string }{
		{memory: "4096", want: `won't start: VM case: memory "4096" needs a unit`},
		{memory: "2G", want: ""},
	} {
		vm.Memory = tc.memory
		if err := c.save(vm); err != nil {
			t.Fatal(err)
		}
		if got := c.vmProblem("case"); !strings.HasPrefix(got, tc.want) || (tc.want == "") != (got == "") {
			t.Errorf("%s: %q", tc.memory, got)
		}
	}
	// vm start's other refusals: a VM made for another hypervisor, and
	// sockets too long under a new socket_path.
	c.Config.Hypervisor = config.QEMU
	if got := c.vmProblem("case"); !strings.Contains(got, "was created for bhyve; this host runs qemu") {
		t.Fatal(got)
	}
	c.Config.Hypervisor = config.Bhyve
	socketPath := c.Config.SocketPath
	c.Config.SocketPath = filepath.Join(dir, strings.Repeat("s", 120), "control.sock")
	socketPathMax = realSocketPathMax
	got := c.vmProblem("case")
	socketPathMax = 1 << 16
	if !strings.Contains(got, "use a shorter VM name or socket_path") {
		t.Fatal(got)
	}
	c.Config.SocketPath = socketPath
	vm.Network = model.NetworkOutbound
	if err := c.save(vm); err != nil {
		t.Fatal(err)
	}
	if got := c.vmProblem("case"); !strings.Contains(got, "no recorded owner") {
		t.Fatal(got)
	}
	// host doctor runs the same checks.
	if got := findCheck(t, c.doctor(), "vm:case"); !got.Warn {
		t.Fatalf("%+v", got)
	}
}

// The upgrade report compares the settings with the snapshot the running
// vmlabd saved: a changed default is named with how to keep the old value.
func TestUpgradeReportSettings(t *testing.T) {
	_, _, c := testController(t)
	inspect, err := Inspect(c.Config)
	if err != nil {
		t.Fatal(err)
	}
	if got := findCheck(t, inspect.UpgradeReport(), "settings"); got.Warn || !strings.Contains(got.Detail, "no record") {
		t.Fatalf("%+v", got)
	}
	if err = upgrade.Save(c.Config); err != nil {
		t.Fatal(err)
	}
	if got := findCheck(t, inspect.UpgradeReport(), "settings"); got.Warn || got.Detail != "the same as when vmlabd last started" {
		t.Fatalf("%+v", got)
	}
	// The running release had another lab_cidr default and no max_cpus.
	old, err := upgrade.Capture(c.Config)
	if err != nil {
		t.Fatal(err)
	}
	old.Settings["lab_cidr"] = upgrade.Setting{Value: []byte(`"192.0.2.0/24"`)}
	delete(old.Settings, "max_cpus")
	if err = store.Write(upgrade.Path(c.Config), old); err != nil {
		t.Fatal(err)
	}
	report := inspect.UpgradeReport()
	if got := findCheck(t, report, "setting:lab_cidr"); !got.Warn || got.Detail != `its default changes from "192.0.2.0/24" to "10.231.0.0/24"; to keep the old value, add lab_cidr = "192.0.2.0/24" to vmlab.toml` {
		t.Fatalf("%+v", got)
	}
	if got := findCheck(t, report, "new-settings"); got.Warn || !strings.HasPrefix(got.Detail, "max_cpus: new in this release") {
		t.Fatalf("%+v", got)
	}
	// A new setting vmlab.toml already sets is named with its value.
	added := upgrade.Change{
		Key:   "max_cpus",
		New:   upgrade.Setting{Value: []byte("8"), FromFile: true},
		Added: true,
	}
	if got := changeDetail(added); got != "new in this release; vmlab.toml sets it to 8" {
		t.Fatal(got)
	}
}

// make install runs the check on a new host, before vmlabd has created
// state_root: there is nothing to report.
func TestUpgradeReportFirstInstall(t *testing.T) {
	dir, _, c := testController(t)
	cfg := c.Config
	cfg.StateRoot = filepath.Join(dir, "new-state")
	inspect, err := Inspect(cfg)
	if err != nil {
		t.Fatal(err)
	}
	report := inspect.UpgradeReport()
	if len(report) != 1 || report[0].Warn || !strings.HasPrefix(report[0].Detail, "a first install") {
		t.Fatalf("%+v", report)
	}
}

// A lab_cidr an earlier release's example set, unchanged by the upgrade,
// is still named when it overlaps the ranges guests' tests use.
func TestUpgradeReportLabCIDR(t *testing.T) {
	_, _, c := testController(t)
	inspect, err := Inspect(c.Config)
	if err != nil {
		t.Fatal(err)
	}
	for _, check := range inspect.UpgradeReport() {
		if check.Name == "lab-cidr" {
			t.Fatalf("the default lab_cidr was reported: %+v", check)
		}
	}
	inspect.Config.LabCIDR = "192.0.2.0/24"
	if got := findCheck(t, inspect.UpgradeReport(), "lab-cidr"); !got.Warn || !strings.Contains(got.Detail, "Changing lab_cidr") {
		t.Fatalf("%+v", got)
	}
}

// runFunc is a runner.Runner made of a function.
type runFunc func(program string, args []string) (runner.Output, error)

func (f runFunc) Run(_ context.Context, program string, args []string, _ []byte) (runner.Output, error) {
	return f(program, args)
}

// Data disks, on by default, are reported when their total limit exceeds
// the free space; the report's runner allows only zfs get to learn it.
func TestUpgradeReportDataDisks(t *testing.T) {
	_, _, c := testController(t)
	inspect, err := Inspect(c.Config)
	if err != nil {
		t.Fatal(err)
	}
	ran := []string{}
	inspect.Runner = queryRunner{runFunc(func(program string, args []string) (runner.Output, error) {
		ran = append(ran, program+" "+strings.Join(args, " "))
		return runner.Output{Stdout: []byte("1073741824\n")}, nil
	})}
	if got := findCheck(t, inspect.UpgradeReport(), "data-disks"); !got.Warn || !strings.Contains(got.Detail, "max_data_disk_total 256G exceeds the 1.0G free") || !strings.HasSuffix(got.Detail, "Lower max_data_disk_total, or set max_data_disks = 0, or set a ZFS quota on "+c.Config.ZFSRoot) {
		t.Fatalf("%+v", got)
	}
	// File storage has no quota to suggest.
	zfsConfig := inspect.Config
	inspect.Config.StorageBackend, inspect.Config.StorageRoot, inspect.Config.MaxDataDiskTotal = config.StorageFile, t.TempDir(), "100000T"
	got := findCheck(t, inspect.UpgradeReport(), "data-disks")
	inspect.Config = zfsConfig
	if !got.Warn || !strings.HasSuffix(got.Detail, "Lower max_data_disk_total, or set max_data_disks = 0") {
		t.Fatalf("%+v", got)
	}
	for _, total := range []string{"512M", ""} {
		inspect.Config.MaxDataDiskTotal = total
		if total == "" {
			inspect.Config.MaxDataDisks = 0
		}
		for _, check := range inspect.UpgradeReport() {
			if check.Name == "data-disks" {
				t.Fatalf("%q: %+v", total, check)
			}
		}
	}
	if _, err = inspect.run(zfs, "destroy", "-r", c.Config.ZFSRoot); err == nil || !strings.Contains(err.Error(), "runs only zfs get") {
		t.Fatal(err)
	}
	for _, command := range ran {
		if !strings.HasPrefix(command, zfs+" get ") {
			t.Fatalf("ran %s", command)
		}
	}
}

// Upgrade notes apply only to hosts whose running vmlabd predates them, and
// only where this host needs them.
func TestUpgradeNotes(t *testing.T) {
	dir, _, c := testController(t)
	seed(t, c, dir)
	// Notes read files installed next to helper_root.
	c.Config.HelperRoot = filepath.Join(dir, "libexec")
	if got := c.upgradeNotes(0); len(got) != 0 {
		t.Fatalf("%+v", got)
	}
	var tmpl model.Template
	if err := store.Read(c.path("templates", "base"), &tmpl); err != nil {
		t.Fatal(err)
	}
	tmpl.RootFS = model.RootZFS
	if err := store.Write(c.path("templates", "base"), tmpl); err != nil {
		t.Fatal(err)
	}
	got := c.upgradeNotes(0)
	if len(got) != 1 || got[0].Name != "upgrade:guest-hook" || !strings.HasPrefix(got[0].Detail, "template base boots FreeBSD") {
		t.Fatalf("%+v", got)
	}
	if got = c.upgradeNotes(upgrade.Generation); len(got) != 0 {
		t.Fatalf("%+v", got)
	}
	// make install put the skill users' agents should link to.
	share := filepath.Join(filepath.Dir(c.Config.HelperRoot), "share/vmlab/skills/vmlab")
	writeTest(t, filepath.Join(share, "SKILL.md"), "---\nname: vmlab\n---\n")
	if got = c.upgradeNotes(0); len(got) != 2 || got[1].Name != "upgrade:skill" || !strings.HasSuffix(got[1].Detail, "link DIR/vmlab to "+share) {
		t.Fatalf("%+v", got)
	}
	if err := os.RemoveAll(share); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "freebsd" {
		return
	}
	// The earlier rc script left daemon.pid naming a live vmlabd and no
	// vmlabd.pid.
	run := t.TempDir()
	rcRuntime = run
	t.Cleanup(func() { rcRuntime = "/var/run/vmlab" })
	writeTest(t, filepath.Join(run, "daemon.pid"), fmt.Sprintf("%d\n", os.Getpid()))
	if got = c.upgradeNotes(0); len(got) != 2 || got[0].Name != "upgrade:rc-script" || !strings.Contains(got[0].Detail, "kill $(cat "+run+"/daemon.pid)") {
		t.Fatalf("%+v", got)
	}
	writeTest(t, filepath.Join(run, "vmlabd.pid"), fmt.Sprintf("%d\n", os.Getpid()))
	if got = c.upgradeNotes(0); len(got) != 1 {
		t.Fatalf("%+v", got)
	}
}
