package controller

import (
	"context"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"vmlab/internal/config"
	"vmlab/internal/model"
	"vmlab/internal/peer"
	"vmlab/internal/protocol"
	"vmlab/internal/runner"
	"vmlab/internal/store"
)

func bhyveArgs(c *Controller, vm model.VM) []string {
	args, err := (&bhyveEngine{c}).args(vm)
	if err != nil {
		panic(err)
	}
	return args
}
func writeTest(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

// readTest is the contents of the file at path.
func readTest(t *testing.T, path string) string {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

// testPublicKey and userPublicKey are throwaway ed25519 keys with no private
// halves kept.
const (
	testPublicKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIFshvXtKYM7jaPWBGNZKrlCdPfCobBOIt9+VhWyGtnTZ lab@test"
	userPublicKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAINNk1MGD6D00Vh82/MSoojx+2MmE0O/+wmScmxFgBR7R user@test"
)

// makeGuestRoot makes the FreeBSD root a mounted guest disk needs: etc, boot
// and an sshd_config for the managed key settings.
func makeGuestRoot(root string) error {
	for _, d := range []string{"etc/ssh", "boot"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0700); err != nil {
			return err
		}
	}
	return os.WriteFile(filepath.Join(root, "etc/ssh/sshd_config"), nil, 0644)
}

func testController(t *testing.T) (string, *runner.Real, *Controller) {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Default()
	cfg.SocketPath = filepath.Join(dir, "run/control.sock")
	cfg.StateRoot = filepath.Join(dir, "state")
	cfg.ArtifactRoot = filepath.Join(dir, "artifacts")
	cfg.ZFSRoot = "tank/vmlab"
	cfg.Hypervisor = config.Bhyve
	cfg.Swtpm = config.SwtpmPrograms[0]
	cfg.DryRun = true
	cfg.Firmware = filepath.Join(dir, "firmware")
	cfg.FirmwareVars = filepath.Join(dir, "firmware-vars")
	cfg.AllowedImportRoots = []string{dir}
	cfg.SSHAuthorizedKeys = filepath.Join(dir, "authorized_keys")
	writeTest(t, cfg.Firmware, "firmware")
	writeTest(t, cfg.FirmwareVars, "vars")
	writeTest(t, cfg.SSHAuthorizedKeys, testPublicKey+"\n")
	r := &runner.Real{DryRun: true}
	c, err := New(cfg, r)
	if err != nil {
		t.Fatal(err)
	}
	// Tests don't depend on the host's hw.vmm.maxcpu.
	c.VMMMaxCPUs = func() (uint16, bool) { return 0, false }
	// One clock from creation to collection, as on a host: a run is only
	// the VM's when collected after it was created.
	c.Clock = fakeClock{}
	return dir, r, c
}
func seed(t *testing.T, c *Controller, dir string) {
	t.Helper()
	writeTest(t, filepath.Join(dir, "base.raw"), "disk")
	if _, err := c.importTemplate(protocol.Request{Name: "base", Source: filepath.Join(dir, "base.raw")}); err != nil {
		t.Fatal(err)
	}
	writeTest(t, filepath.Join(dir, "symbols/kernel"), "kernel")
	writeTest(t, filepath.Join(dir, "symbols/kernel.debug"), "debug")
	if _, err := c.registerKernel(protocol.Request{
		Name:   "debug",
		Source: filepath.Join(dir, "symbols"),
		Kind:   model.KernelKindBundle,
	}); err != nil {
		t.Fatal(err)
	}
}
func createTest(t *testing.T, c *Controller, name string, share, disposable bool) model.VM {
	t.Helper()
	vm, err := c.create(protocol.Request{
		Name:       name,
		Template:   "base",
		Kernel:     "debug",
		Disposable: disposable,
		Share9P:    share,
	})
	if err != nil {
		t.Fatal(err)
	}
	return vm
}
func TestCreatesDisposableVMWithExactResources(t *testing.T) {
	dir, r, c := testController(t)
	seed(t, c, dir)
	vm := createTest(t, c, "case-one", false, true)
	if vm.Dataset != "tank/vmlab/vms/case-one" || vm.Disk != "/dev/zvol/"+vm.Dataset+"/disk" || vm.DumpDataset != vm.Dataset+"/dump" || vm.ConsoleUnit != 0 || vm.Address != "10.231.0.10" {
		t.Fatalf("%+v", vm)
	}
	for _, args := range [][]string{{"create", "-p", "-o", "canmount=off", "-o", "mountpoint=none", "tank/vmlab/vms"}, {"create", "-o", "canmount=off", "-o", "mountpoint=none", vm.Dataset}, {"clone", "tank/vmlab/templates/base@ready", vm.Dataset + "/disk"}} {
		found := false
		for _, record := range r.Records() {
			found = found || reflect.DeepEqual(args, record.Args)
		}
		if !found {
			t.Fatalf("missing command %v", args)
		}
	}
	second := createTest(t, c, "case-two", false, true)
	if second.ConsoleUnit != 1 || second.Tap != "tap1" || second.Address != "10.231.0.11" {
		t.Fatal(second)
	}
}
func TestCreateRecordsTheCallerAsOwner(t *testing.T) {
	dir, _, c := testController(t)
	seed(t, c, dir)
	uid := uint32(os.Getuid())
	ctx := peer.NewContext(context.Background(), peer.Identity{UID: uid, GIDs: []uint32{uint32(os.Getgid())}})
	response := c.Handle(ctx, protocol.Request{
		Version:    protocol.Version,
		Operation:  protocol.VMCreate,
		Name:       "owned",
		Template:   "base",
		Kernel:     "debug",
		Disposable: true,
	})
	if !response.OK {
		t.Fatal(response.Message)
	}
	vm, err := c.load("owned")
	if err != nil {
		t.Fatal(err)
	}
	want := &model.Owner{UID: uid}
	if u, err := user.Current(); err == nil {
		want.User = u.Username
	}
	if !reflect.DeepEqual(vm.Owner, want) {
		t.Fatalf("owner %+v, want %+v", vm.Owner, want)
	}
	// A request with no peer credentials, as from these tests' direct
	// calls, records no owner rather than a wrong one.
	if anonymous := createTest(t, c, "anonymous", false, true); anonymous.Owner != nil {
		t.Fatalf("owner %+v without credentials", anonymous.Owner)
	}
}
func TestNinePShareIsConfinedToVMState(t *testing.T) {
	dir, _, c := testController(t)
	seed(t, c, dir)
	vm := createTest(t, c, "shared", true, true)
	share := c.share(vm.Name)
	info, err := os.Stat(share)
	if err != nil || info.Mode().Perm() != 0700 {
		t.Fatal(info, err)
	}
	if !slices.Contains(bhyveArgs(c, vm), "30,virtio-9p,labshare="+share) {
		t.Fatal(bhyveArgs(c, vm))
	}
	writeTest(t, filepath.Join(share, "guest-dir/nested-file"), "data")
	if err = c.destroy(vm.Name, false); err != nil {
		t.Fatal(err)
	}
	if exists(share) {
		t.Fatal("share remains")
	}
}
func TestRejectsPassthroughOutsideAllowlist(t *testing.T) {
	dir, _, c := testController(t)
	seed(t, c, dir)
	if _, err := c.create(protocol.Request{
		Name:        "case",
		Template:    "base",
		Kernel:      "debug",
		Passthrough: []string{"0/1/0"},
	}); err == nil {
		t.Fatal("accepted passthrough")
	}
}
func TestNonDisposableDestroyNeedsConfirmation(t *testing.T) {
	dir, _, c := testController(t)
	seed(t, c, dir)
	createTest(t, c, "keeper", false, false)
	if c.destroy("keeper", false) == nil {
		t.Fatal("destroyed without confirmation")
	}
	if err := c.destroy("keeper", true); err != nil {
		t.Fatal(err)
	}
}
func TestBhyveKeepsGuestRTCInUTC(t *testing.T) {
	dir, _, c := testController(t)
	seed(t, c, dir)
	for _, os := range []string{model.FreeBSD, model.Linux} {
		vm := createTest(t, c, "rtc-"+os, false, true)
		vm.GuestOSName = os
		if args := bhyveArgs(c, vm); !slices.Contains(args, "-u") {
			t.Fatal(os, args)
		}
	}
}
func TestBhyveDebugServerIsLoopbackOnly(t *testing.T) {
	dir, _, c := testController(t)
	seed(t, c, dir)
	port := uint16(2345)
	vm, err := c.create(protocol.Request{
		Name:     "debugger",
		Template: "base",
		Kernel:   "debug",
		GDBPort:  &port,
	})
	if err != nil {
		t.Fatal(err)
	}
	args := bhyveArgs(c, vm)
	if !slices.Contains(args, "127.0.0.1:2345") {
		t.Fatal(args)
	}
	port = 22
	if _, err = c.create(protocol.Request{
		Name:     "bad",
		Template: "base",
		Kernel:   "debug",
		GDBPort:  &port,
	}); err == nil {
		t.Fatal("accepted privileged GDB port")
	}
}
func TestMountedGuestGetsKernelNetworkAndDumpSettings(t *testing.T) {
	dir, _, c := testController(t)
	seed(t, c, dir)
	vm := createTest(t, c, "prepared", false, true)
	symbols, err := c.namedKernel("debug")
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(dir, "guest")
	for _, p := range []string{"etc", "boot", "etc/ssh", "root"} {
		if err := os.MkdirAll(filepath.Join(root, p), 0700); err != nil {
			t.Fatal(err)
		}
	}
	writeTest(t, filepath.Join(root, "etc/ssh/sshd_config"), "PermitRootLogin no\n")
	if err := c.configureGuest(vm, symbols, root); err != nil {
		t.Fatal(err)
	}
	rc, err := os.ReadFile(filepath.Join(root, "etc/rc.conf"))
	if err != nil || !strings.Contains(string(rc), `ifconfig_vtnet0="inet 10.231.0.10/24"`) || !strings.Contains(string(rc), `dumpdev="/dev/vtbd1"`) {
		t.Fatalf("%s %v", rc, err)
	}
	data, err := os.ReadFile(filepath.Join(root, "boot/kernel/kernel"))
	if err != nil || string(data) != "kernel" {
		t.Fatal(string(data), err)
	}
	ssh, err := os.ReadFile(filepath.Join(root, "etc/ssh/sshd_config"))
	if err != nil || !strings.HasPrefix(string(ssh), managedStart) {
		t.Fatal(string(ssh), err)
	}
	outside := filepath.Join(dir, "outside")
	writeTest(t, outside, "original")
	if err = os.Remove(filepath.Join(root, "etc/rc.conf")); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(outside, filepath.Join(root, "etc/rc.conf")); err != nil {
		t.Fatal(err)
	}
	if c.configureGuest(vm, symbols, root) == nil {
		t.Fatal("guest symlink escaped mount")
	}
	data, err = os.ReadFile(outside)
	if err != nil || string(data) != "original" {
		t.Fatal("outside changed")
	}
}
func TestSymbolImportSymlinks(t *testing.T) {
	dir, _, c := testController(t)
	seed(t, c, dir)
	source := filepath.Join(dir, "symbols")
	if err := os.Symlink("kernel", filepath.Join(source, "alias.ko")); err != nil {
		t.Fatal(err)
	}
	if _, err := c.registerKernel(protocol.Request{
		Name:   "unsafe",
		Source: source,
		Kind:   model.KernelKindBundle,
	}); err == nil {
		t.Fatal("accepted symbol symlink")
	}
	if err := os.Remove(filepath.Join(source, "alias.ko")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(source, filepath.Join(source, "machine")); err != nil {
		t.Fatal(err)
	}
	s, err := c.registerKernel(protocol.Request{
		Name:   "compat",
		Source: source,
		Kind:   model.KernelKindBuild,
	})
	if err != nil || len(s.Files) != 2 {
		t.Fatal(s, err)
	}
}
func TestManagedSettings(t *testing.T) {
	first := managedBlock("zfs_enable=\"YES\"\n", "hostname=\"one\"", false)
	second := managedBlock(first, "hostname=\"two\"", false)
	if !strings.Contains(second, `zfs_enable="YES"`) || strings.Contains(second, `hostname="one"`) || strings.Count(second, managedStart) != 1 {
		t.Fatal(second)
	}
	first = managedBlock("PermitRootLogin no\n", "PermitRootLogin prohibit-password", true)
	second = managedBlock(first, "PermitRootLogin prohibit-password", true)
	if !strings.HasPrefix(second, managedStart) || strings.Count(second, managedStart) != 1 || !strings.HasSuffix(second, "PermitRootLogin no\n") {
		t.Fatal(second)
	}
	legacy := "a=1\n\n" + legacyManagedStart + "\nhostname=\"old\"\n" + legacyManagedEnd + "\n"
	replaced := managedBlock(legacy, "hostname=\"new\"", false)
	if strings.Contains(replaced, "old") || strings.Contains(replaced, legacyManagedStart) || strings.Count(replaced, managedStart) != 1 || !strings.HasPrefix(replaced, "a=1\n") {
		t.Fatal(replaced)
	}
}
func TestKernelPartitionIdentityAndBridgeParsing(t *testing.T) {
	modules := "1 kernel\n Contains modules:\n390 if_tap\n16 vmm.ko (/boot/kernel/vmm.ko)\n541 vmm\n"
	if !kernelRegistered(modules, []string{"if_tuntap", "if_tap"}) || !kernelRegistered(modules, []string{"vmm"}) || kernelRegistered(modules, []string{"nmdm"}) {
		t.Fatal("module parser")
	}
	provider := "zvol/tank/vmlab/vms/case-one/disk"
	text := "40 1024 " + provider + "p1 freebsd-boot\n1064 42 " + provider + "p2 freebsd-ufs\n"
	if guestPartition(text, provider) != provider+"p2" || guestPartition(text, provider+"other") != "" {
		t.Fatal("partition parser")
	}
	for _, line := range []string{"12 vmlab-supervise 1501501 " + supervisorProgram, "12 vmlab-supervise 1501501 -"} {
		if !identityMatches("PID COMM OSREL PATH\n"+line+"\n", supervisorProgram) {
			t.Fatal(line)
		}
	}
	if identityMatches("PID COMM OSREL PATH\n12 unrelated 1501501 -\n", supervisorProgram) {
		t.Fatal("unrelated process accepted")
	}
	if !bridgeMember("bridge99: flags\n member: tap0 flags=143\n", "tap0") || bridgeMember("member: tap0 flags\n", "tap1") {
		t.Fatal("bridge parser")
	}
}
func TestCoreVerification(t *testing.T) {
	dir := t.TempDir()
	writeTest(t, filepath.Join(dir, "vmcore.0"), "core")
	writeTest(t, filepath.Join(dir, "info.0"), "info")
	if err := verifyCore(dir); err != nil {
		t.Fatal(err)
	}
	writeTest(t, filepath.Join(dir, "info.0"), "")
	if verifyCore(dir) == nil {
		t.Fatal("empty info accepted")
	}
}
func TestAnalysisModulesAndKgdbOrdering(t *testing.T) {
	dir, _, c := testController(t)
	source := filepath.Join(dir, "driver.ko")
	writeTest(t, source, "module")
	writeTest(t, source+".debug", "debug")
	run := filepath.Join(dir, "analysis-run")
	module, err := c.snapshotModule(run, source, true)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(module.Module)
	if err != nil || string(data) != "module" {
		t.Fatal(string(data), err)
	}
	sum, err := hashFile(source)
	if err != nil || sum != module.ModuleSHA256 {
		t.Fatal(module, err)
	}
	// The module search is set before the core is opened, and the panic
	// after it.
	commands, err := kgdbCommands("/run/kld", "/run/vmcore.0")
	if err != nil {
		t.Fatal(err)
	}
	order := []string{"set sysroot /run/kld/no-sysroot\n", "set debug-file-directory /run/kld/no-debug\n", "set solib-search-path /run/kld\n", "cd /run/kld\n", "target vmcore /run/vmcore.0\n", "p panicstr"}
	for i := 1; i < len(order); i++ {
		if before, after := strings.Index(commands, order[i-1]), strings.Index(commands, order[i]); before < 0 || after < before {
			t.Fatalf("%q must come before %q:\n%s", order[i-1], order[i], commands)
		}
	}
	if _, err = kgdbCommands("/tmp/a b", "/run/vmcore.0"); err == nil {
		t.Fatal("accepted whitespace")
	}
	if _, err = kgdbCommands("/run/kld", "/run/vmcore.0;shell"); err == nil {
		t.Fatal("accepted a command separator")
	}
	if err = os.Remove(source + ".debug"); err != nil {
		t.Fatal(err)
	}
	if _, err = c.snapshotModule(run, source, true); err == nil {
		t.Fatal("accepted missing debug")
	}
	outside := filepath.Join(t.TempDir(), "outside.ko")
	writeTest(t, outside, "module")
	writeTest(t, outside+".debug", "debug")
	if _, err = c.snapshotModule(run, outside, true); err == nil {
		t.Fatal("accepted outside module")
	}
}
func TestImportConfinement(t *testing.T) {
	dir, _, c := testController(t)
	outside := filepath.Join(t.TempDir(), "outside.raw")
	writeTest(t, outside, "data")
	link := filepath.Join(dir, "link.raw")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := c.openImport(link); err == nil {
		t.Fatal("symlink escaped import root")
	}
	for _, ds := range []string{"tank/vmlab-other/vms/x", "tank/vmlab/vms/../x", "tank/vmlab/vms/x@snap"} {
		if c.datasetChild(ds) == nil {
			t.Fatal(ds)
		}
	}
}
func TestDryRunLifecycle(t *testing.T) {
	dir, r, c := testController(t)
	seed(t, c, dir)
	response := c.Handle(context.Background(), protocol.Request{
		Version:   protocol.Version,
		Operation: protocol.RunStart,
		Name:      "case",
		Template:  "base",
		Kernel:    "debug",
	})
	if !response.OK {
		t.Fatal(response.Message)
	}
	// Starting it again succeeds without a second hypervisor, unless the
	// request asks for something only a start does.
	again := c.Handle(context.Background(), protocol.Request{
		Version:   protocol.Version,
		Operation: protocol.VMStart,
		Name:      "case",
	})
	if !again.OK || again.Message != "VM was already running" {
		t.Fatalf("start again: %v %q", again.OK, again.Message)
	}
	again = c.Handle(context.Background(), protocol.Request{
		Version:   protocol.Version,
		Operation: protocol.VMStart,
		Name:      "case",
		Repair:    true,
	})
	if again.OK || again.Message != "VM case is already running; stop it first" {
		t.Fatalf("start --repair: %v %q", again.OK, again.Message)
	}
	// The second stop finds the VM already down, which succeeds.
	stops := []string{"VM stopped", "VM was not running"}
	for _, op := range []protocol.Operation{protocol.RunStatus, protocol.VMReset, protocol.VMConsole, protocol.VMLogs, protocol.VMStop, protocol.VMStop, protocol.RunClean} {
		response = c.Handle(context.Background(), protocol.Request{
			Version:   protocol.Version,
			Operation: op,
			Name:      "case",
			Lines:     200,
		})
		if !response.OK {
			t.Fatal(op, response.Message)
		}
		if op == protocol.VMStop {
			if response.Message != stops[0] {
				t.Fatalf("stop: %q, want %q", response.Message, stops[0])
			}
			stops = stops[1:]
		}
	}
	if len(r.Records()) == 0 {
		t.Fatal("no host commands")
	}
}

type fakeClock struct{}

func (fakeClock) Now() time.Time      { return time.Unix(12345, 0) }
func (fakeClock) Sleep(time.Duration) {}

type fakeProcesses struct {
	owned, live bool
	signaled    []uint32
}

func (p *fakeProcesses) Owned(context.Context, uint32, string, string) bool { return p.owned }
func (p *fakeProcesses) Live(uint32) bool                                   { return p.live }
func (p *fakeProcesses) Signal(pid uint32) error {
	p.signaled = append(p.signaled, pid)
	p.live = false
	p.owned = false
	return nil
}
func TestRestartRecoveryAndPIDReuse(t *testing.T) {
	dir, _, c := testController(t)
	seed(t, c, dir)
	vm := createTest(t, c, "case", false, true)
	c.Config.DryRun = false
	c.Clock = fakeClock{}
	p := &fakeProcesses{owned: true, live: true}
	c.Processes = p
	writeTest(t, filepath.Join(c.runtime(vm.Name), "hypervisor.pid"), "42\n")
	vm, err := c.status(vm.Name)
	if err != nil || vm.Phase != model.Running || vm.PID == nil || *vm.PID != 42 {
		t.Fatal(vm, err)
	}
	p.owned = false
	vm, err = c.status(vm.Name)
	if err != nil || vm.Phase != model.Stopped || len(p.signaled) != 0 {
		t.Fatal(vm, err)
	}
	p.owned = true
	p.live = true
	vm, err = c.stop(vm.Name, false)
	if err != nil || vm.Phase != model.Stopped || !slices.Equal(p.signaled, []uint32{42}) {
		t.Fatal(vm, err, p.signaled)
	}
}

type failingRunner struct {
	records []runner.Command
	fail    string
	extract bool
}

func (r *failingRunner) Run(_ context.Context, p string, args []string, input []byte) (runner.Output, error) {
	r.records = append(r.records, runner.Command{Program: p, Args: append([]string{}, args...)})
	joined := p + " " + strings.Join(args, " ")
	if r.fail != "" && strings.Contains(joined, r.fail) {
		return runner.Output{}, fmt.Errorf("injected failure")
	}
	if p == savecore && args[0] == "-k" && r.extract {
		if err := os.WriteFile(filepath.Join(args[1], "vmcore.0"), []byte("core"), 0600); err != nil {
			return runner.Output{}, err
		}
		if err := os.WriteFile(filepath.Join(args[1], "info.0"), []byte("info"), 0600); err != nil {
			return runner.Output{}, err
		}
	}
	return runner.Output{Stdout: []byte("report")}, nil
}
func TestCollectionFailuresPreserveEvidence(t *testing.T) {
	for _, scenario := range []struct {
		name, fail       string
		extract, success bool
	}{{"snapshot", "snapshot", true, false}, {"extract", "-k", true, false}, {"verify", "", false, false}, {"clear", "-c", true, false}, {"complete", "", true, true}} {
		t.Run(scenario.name, func(t *testing.T) {
			dir, _, c := testController(t)
			seed(t, c, dir)
			createTest(t, c, "case", false, true)
			c.Clock = fakeClock{}
			r := &failingRunner{fail: scenario.fail, extract: scenario.extract}
			c.Runner = r
			out, err := c.collect("case")
			if (err == nil) != scenario.success {
				t.Fatal(out, err)
			}
			vm, err := c.load("case")
			if err != nil {
				t.Fatal(err)
			}
			if (vm.Phase == model.Collected) != scenario.success {
				t.Fatal(vm.Phase)
			}
			clear := false
			for _, record := range r.records {
				if record.Program == savecore && record.Args[0] == "-c" {
					clear = true
				}
			}
			if clear && (!scenario.extract || scenario.fail == "-k" || scenario.fail == "snapshot") {
				t.Fatal("cleared unverified dump")
			}
			if scenario.fail != "snapshot" {
				if !exists(filepath.Join(c.Config.ArtifactRoot, "case-12345", "collection.json")) {
					t.Fatal("collection metadata missing")
				}
			}
			if scenario.success {
				if report, err := c.analyze("case", nil); err != nil || !exists(report) {
					t.Fatal(report, err)
				}
				found := false
				for _, cmd := range r.records {
					if cmd.Program == c.Config.KGDB {
						found = true
						if len(cmd.Args) != 2 || cmd.Args[0] != "-q" {
							t.Fatal("unsupported native kgdb arguments", cmd.Args)
						}
					}
				}
				if !found {
					t.Fatal("kgdb did not execute")
				}
			}
		})
	}
}
func TestCreateRollback(t *testing.T) {
	dir, _, c := testController(t)
	seed(t, c, dir)
	r := &failingRunner{fail: "clone"}
	c.Runner = r
	if _, err := c.create(protocol.Request{
		Name:     "failed",
		Template: "base",
		Kernel:   "debug",
	}); err == nil {
		t.Fatal("failure ignored")
	}
	if exists(c.path("vms", "failed")) {
		t.Fatal("saved failed VM")
	}
	last := r.records[len(r.records)-1]
	if !slices.Equal(last.Args, []string{"destroy", "-r", c.Config.VMDataset("failed")}) {
		t.Fatal(last)
	}
}
func FuzzGuestPartition(f *testing.F) {
	f.Add("40 10 zvol/tank/lab/diskp2 freebsd-ufs", "zvol/tank/lab/disk")
	f.Fuzz(func(t *testing.T, text, provider string) {
		p := guestPartition(text, provider)
		if p != "" && !strings.HasPrefix(p, provider+"p") {
			t.Fatal("partition escaped provider")
		}
	})
}

func TestHostInitIsScopedAndRequiresConfirmation(t *testing.T) {
	_, _, c := testController(t)
	r := &failingRunner{fail: "list"}
	c.Runner = r
	if response := c.Handle(context.Background(), protocol.Request{Version: protocol.Version, Operation: protocol.HostInit}); response.OK {
		t.Fatal("unconfirmed initialization succeeded")
	}
	if len(r.records) != 0 {
		t.Fatal("unconfirmed initialization ran commands")
	}
	if response := c.Handle(context.Background(), protocol.Request{
		Version:   protocol.Version,
		Operation: protocol.HostInit,
		Confirm:   true,
	}); !response.OK {
		t.Fatal(response.Message)
	}
	last := r.records[len(r.records)-1]
	if last.Program != zfs || !slices.Equal(last.Args, []string{"create", "-p", "-o", "canmount=off", "-o", "mountpoint=none", c.Config.ZFSRoot}) {
		t.Fatal(last)
	}
	r.fail = ""
	before := len(r.records)
	if err := c.initHost(true); err != nil {
		t.Fatal(err)
	}
	if len(r.records) != before+1 {
		t.Fatal("existing root recreated")
	}
	c.Config.ZFSRoot = "tank"
	if err := c.initHost(true); err == nil {
		t.Fatal("pool-only namespace accepted")
	}
}

func TestDestroyReleasesKernelVMBeforeDisksAndRetainsStateOnFailure(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprint(fail), func(t *testing.T) {
			dir, _, c := testController(t)
			seed(t, c, dir)
			createTest(t, c, "reset-case", false, true)
			r := &failingRunner{}
			if fail {
				r.fail = "--destroy"
			}
			c.Runner = r
			err := c.destroy("reset-case", false)
			if (err != nil) != fail {
				t.Fatal(err)
			}
			if r.records[0].Program != bhyvectl || !slices.Equal(r.records[0].Args, []string{"--vm=reset-case", "--destroy"}) {
				t.Fatal(r.records)
			}
			if fail {
				if len(r.records) != 1 || !exists(c.path("vms", "reset-case")) {
					t.Fatal("failed kernel cleanup lost ownership")
				}
			} else {
				if r.records[2].Program != zfs || r.records[2].Args[0] != "destroy" {
					t.Fatal(r.records)
				}
				if exists(c.path("vms", "reset-case")) {
					t.Fatal("VM state remains")
				}
			}
		})
	}
}

type functionRunner func(context.Context, string, []string, []byte) (runner.Output, error)

func (f functionRunner) Run(ctx context.Context, p string, args []string, input []byte) (runner.Output, error) {
	return f(ctx, p, args, input)
}
func TestGuestPreparationKeepsConsoleParentAccessibleToLabGroup(t *testing.T) {
	dir, _, c := testController(t)
	seed(t, c, dir)
	vm := createTest(t, c, "prepared-access", false, true)
	c.Config.DryRun = false
	c.Runner = functionRunner(func(_ context.Context, p string, _ []string, _ []byte) (runner.Output, error) {
		if p == "/sbin/gpart" {
			return runner.Output{Stdout: []byte("40 100 " + strings.TrimPrefix(vm.Disk, "/dev/") + "p2 freebsd-ufs\n")}, nil
		}
		return runner.Output{}, nil
	})
	// The fake mount contains no guest root, so preparation fails after creating
	// the directories. Their permissions must still preserve console traversal.
	if _, err := c.start(vm.Name); err == nil {
		t.Fatal("empty mounted root accepted")
	}
	info, err := os.Stat(c.runtime(vm.Name))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0750 {
		t.Fatal("console parent is not accessible to the lab group", info.Mode())
	}
	info, err = os.Stat(filepath.Join(c.runtime(vm.Name), "mount"))
	if err != nil || info.Mode().Perm() != 0700 {
		t.Fatal("mount directory is not private", err)
	}
}
func TestLoadRejectsTamperedPassthrough(t *testing.T) {
	dir, _, c := testController(t)
	seed(t, c, dir)
	vm := createTest(t, c, "tampered", false, true)
	vm.Passthrough = []string{"0/1/0"}
	if err := c.save(vm); err != nil {
		t.Fatal(err)
	}
	if _, err := c.start(vm.Name); err == nil || !strings.Contains(err.Error(), "not allowlisted") {
		t.Fatal("started VM with tampered passthrough", err)
	}
	info, err := os.Stat(c.path("vms", vm.Name))
	if err != nil || info.Mode().Perm() != 0640 {
		t.Fatal("VM state is writable by the lab group", info.Mode(), err)
	}
}
func plantSymlink(t *testing.T) (dir, target, link string) {
	t.Helper()
	dir = t.TempDir()
	target = filepath.Join(dir, "target")
	writeTest(t, target, "original")
	link = filepath.Join(dir, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	return dir, target, link
}
func TestCopyRefusesPlantedSymlinks(t *testing.T) {
	dir, target, link := plantSymlink(t)
	writeTest(t, filepath.Join(dir, "source"), "copied")
	if err := copyFile(filepath.Join(dir, "source"), link); err == nil {
		t.Fatal("copied through destination symlink")
	}
	if b, _ := os.ReadFile(target); string(b) != "original" {
		t.Fatal("copy followed symlink:", string(b))
	}
	if err := copyFile(link, filepath.Join(dir, "out")); err == nil {
		t.Fatal("copied from source symlink")
	}
}
func TestReportReplacesPlantedSymlink(t *testing.T) {
	_, target, link := plantSymlink(t)
	if err := replaceFile(link, []byte("report")); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(target); string(b) != "original" {
		t.Fatal("report followed symlink:", string(b))
	}
	if info, err := os.Lstat(link); err != nil || !info.Mode().IsRegular() {
		t.Fatal("report did not replace symlink", err)
	}
}
func TestAnalyzeRejectsEscapingSymbolName(t *testing.T) {
	dir, _, c := testController(t)
	seed(t, c, dir)
	vm := createTest(t, c, "forged", false, true)
	run := filepath.Join(c.Config.ArtifactRoot, vm.Name+"-99999")
	if err := store.Write(filepath.Join(run, "collection.json"), collectionRecord{
		Record:     model.NewRecord(),
		SavecoreOK: true,
		Verified:   true,
		ClearOK:    true,
	}); err != nil {
		t.Fatal(err)
	}
	forged := model.Kernel{
		Record: model.NewRecord(),
		Name:   "forged",
		Files:  []model.KernelFile{{Path: "../../../elsewhere/kernel.debug", SHA256: strings.Repeat("a", 64)}},
	}
	if err := store.Write(filepath.Join(run, "kernel.json"), forged); err != nil {
		t.Fatal(err)
	}
	if _, err := c.analyze(vm.Name, nil); err == nil || !strings.Contains(err.Error(), "unsafe kernel file") {
		t.Fatal("accepted an escaping kernel path", err)
	}
}
func TestLatestRunIgnoresOtherVMsAndOrdersNumerically(t *testing.T) {
	root := t.TempDir()
	for _, d := range []string{"foo-999", "foo-1000", "foo-bar-2000", "foo-0999x", "foo-01001"} {
		if err := os.Mkdir(filepath.Join(root, d), 0700); err != nil {
			t.Fatal(err)
		}
	}
	got, err := latestRun(root, "foo", 0)
	if err != nil || filepath.Base(got) != "foo-1000" {
		t.Fatal(got, err)
	}
	if _, err = latestRun(root, "fo", 0); err == nil {
		t.Fatal("matched another VM's runs")
	}
}

func TestRunsOfAReplacedVMAreIgnored(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{"vm-100", "vm-200"} {
		if err := os.Mkdir(filepath.Join(root, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	// A VM created at 150 owns only the run collected at 200.
	if got, err := latestRun(root, "vm", 150); err != nil || filepath.Base(got) != "vm-200" {
		t.Fatal(got, err)
	}
	// A VM created after both has no runs yet, and is told why.
	if _, err := latestRun(root, "vm", 300); err == nil || !strings.Contains(err.Error(), "from a VM it replaced") {
		t.Fatal(err)
	}
	// Collection in the second the VM was created counts.
	if got, err := latestRun(root, "vm", 200); err != nil || filepath.Base(got) != "vm-200" {
		t.Fatal(got, err)
	}
}
func TestImportSwappedForSymlinkCannotEscapeRoot(t *testing.T) {
	dir, _, c := testController(t)
	outside := filepath.Join(t.TempDir(), "secret")
	writeTest(t, outside, "secret")
	staged := filepath.Join(dir, "stage", "image.raw")
	writeTest(t, staged, "image")
	root, rel, _, err := c.openImport(staged)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	// Swap a path component after the check, as a racing lab user could.
	if err = os.Rename(filepath.Join(dir, "stage"), filepath.Join(dir, "stage.old")); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(filepath.Dir(outside), filepath.Join(dir, "stage")); err != nil {
		t.Fatal(err)
	}
	if err = os.Rename(outside, filepath.Join(filepath.Dir(outside), "image.raw")); err != nil {
		t.Fatal(err)
	}
	if f, err := root.Open(rel); err == nil {
		_ = f.Close()
		t.Fatal("opened a file outside the import root")
	}
}
func TestWriteVolumeCopiesWholeImage(t *testing.T) {
	dir := t.TempDir()
	image := strings.Repeat("0123456789abcdef", 100000)
	device := filepath.Join(dir, "zvol")
	writeTest(t, device, "")
	if err := writeVolume(device, strings.NewReader(image)); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(device); string(b) != image {
		t.Fatal("volume content differs", len(b))
	}
	if err := writeVolume(filepath.Join(dir, "missing"), strings.NewReader(image)); err == nil {
		t.Fatal("created a missing device node")
	}
}

type programProcesses struct {
	owned    map[string]bool
	live     bool
	signaled []uint32
}

func (p *programProcesses) Owned(_ context.Context, _ uint32, program, _ string) bool {
	return p.live && p.owned[program]
}
func (p *programProcesses) Live(uint32) bool { return p.live }
func (p *programProcesses) Signal(pid uint32) error {
	p.signaled = append(p.signaled, pid)
	p.live = false
	return nil
}
func TestFailedStartReleasesConsoleAndTap(t *testing.T) {
	for _, scenario := range []struct {
		name          string
		consoleReady  bool
		bhyveMayRun   bool
		wantSignal    bool
		wantTapDelete bool
	}{
		{"console never ready", false, false, false, true},
		{"supervisor exited", true, false, true, true},
		{"supervisor unverified but alive", true, true, false, false},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			dir, _, c := testController(t)
			seed(t, c, dir)
			vm := createTest(t, c, "failing", false, true)
			c.Config.DryRun = false
			c.Clock = fakeClock{}
			p := &programProcesses{owned: map[string]bool{c.helper(consoleProgram): scenario.consoleReady}, live: true}
			c.Processes = p
			var records []string
			c.Runner = functionRunner(func(_ context.Context, program string, args []string, _ []byte) (runner.Output, error) {
				joined := program + " " + strings.Join(args, " ")
				records = append(records, joined)
				switch {
				case program == "/sbin/gpart":
					return runner.Output{Stdout: []byte("40 100 " + strings.TrimPrefix(vm.Disk, "/dev/") + "p2 freebsd-ufs\n")}, nil
				case program == "/sbin/mount":
					if err := makeGuestRoot(args[len(args)-1]); err != nil {
						return runner.Output{}, err
					}
				case joined == ifconfig+" "+vm.Tap:
					return runner.Output{}, fmt.Errorf("interface %s does not exist", vm.Tap)
				case program == c.helper(consoleProgram):
					writeTest(t, filepath.Join(c.runtime(vm.Name), "console.pid"), "50\n")
					writeTest(t, filepath.Join(c.runtime(vm.Name), "console.sock"), "")
				case program == c.helper(supervisorProgram) && scenario.bhyveMayRun:
					writeTest(t, filepath.Join(c.runtime(vm.Name), "hypervisor.pid"), "60\n")
				}
				return runner.Output{}, nil
			})
			if _, err := c.start(vm.Name); err == nil {
				t.Fatal("start succeeded")
			}
			if got := len(p.signaled) > 0; got != scenario.wantSignal {
				t.Fatal("console signaled:", p.signaled)
			}
			if got := slices.Contains(records, ifconfig+" "+vm.Tap+" destroy"); got != scenario.wantTapDelete {
				t.Fatal("tap destroyed:", got, records)
			}
		})
	}
}
func TestCreateRejectsDeviceAndPortClashes(t *testing.T) {
	dir, _, c := testController(t)
	seed(t, c, dir)
	c.Config.AllowedPassthrough = []string{"0/1/0", "0/2/0"}
	port := uint16(2345)
	request := func(name string, pci []string, gdb *uint16) protocol.Request {
		return protocol.Request{
			Name:        name,
			Template:    "base",
			Kernel:      "debug",
			Passthrough: pci,
			GDBPort:     gdb,
		}
	}
	if _, err := c.create(request("first", []string{"0/1/0"}, &port)); err != nil {
		t.Fatal(err)
	}
	for _, r := range []protocol.Request{
		request("twice", []string{"0/2/0", "0/2/0"}, nil),
		request("device", []string{"0/1/0"}, nil),
		request("port", nil, &port),
	} {
		if _, err := c.create(r); err == nil {
			t.Fatal("accepted clash for", r.Name)
		}
		if exists(c.path("vms", r.Name)) {
			t.Fatal("left state for", r.Name)
		}
	}
	other := uint16(2346)
	if _, err := c.create(request("second", []string{"0/2/0"}, &other)); err != nil {
		t.Fatal(err)
	}
}
func TestCreateKeepsLeftoverDataset(t *testing.T) {
	for _, operation := range []string{"vm", "template"} {
		t.Run(operation, func(t *testing.T) {
			dir, _, c := testController(t)
			seed(t, c, dir)
			ds := c.Config.VMDataset("orphan")
			if operation == "template" {
				ds = c.Config.TemplateDataset("orphan")
			}
			// Only creating the dataset itself fails, as zfs does for an existing
			// target when -p is not given.
			r := &failingRunner{fail: "create -o canmount=off -o mountpoint=none " + ds}
			if operation == "template" {
				r.fail = "create -V 1048576 " + ds
			}
			c.Runner = r
			var err error
			if operation == "vm" {
				_, err = c.create(protocol.Request{
					Name:     "orphan",
					Template: "base",
					Kernel:   "debug",
				})
			} else {
				_, err = c.importTemplate(protocol.Request{Name: "orphan", Source: filepath.Join(dir, "base.raw")})
			}
			if err == nil {
				t.Fatal("reused an existing dataset")
			}
			for _, record := range r.records {
				if record.Program == zfs && record.Args[0] == "destroy" {
					t.Fatal("destroyed a dataset it did not create:", record.Args)
				}
			}
		})
	}
}
func TestTapParsing(t *testing.T) {
	units := tapUnits("igc0 lo0 bridge99 tap0 tailscale0 tap2 tap02 tapx tap")
	if !reflect.DeepEqual(units, map[uint16]bool{0: true, 2: true}) {
		t.Fatal(units)
	}
	status := "tap0: flags=8902<BROADCAST> metric 0 mtu 1500\n\tdescription: vmlab:case\n\tgroups: tap\n"
	if d := interfaceDescription(status); d != "vmlab:case" {
		t.Fatal(d)
	}
	if d := interfaceDescription("tap0: flags=8902<BROADCAST>\n\tgroups: tap\n"); d != "" {
		t.Fatal(d)
	}
}

// hostNetwork fakes ifconfig for a host with the given interfaces, tap
// descriptions and lab bridge members, recording every call.
type hostNetwork struct {
	interfaces   []string
	descriptions map[string]string
	members      []string
	calls        []string
}

func (h *hostNetwork) Run(_ context.Context, program string, args []string, _ []byte) (runner.Output, error) {
	h.calls = append(h.calls, strings.Join(args, " "))
	if program != ifconfig {
		return runner.Output{}, nil
	}
	switch {
	case len(args) == 1 && args[0] == "-l":
		return runner.Output{Stdout: []byte(strings.Join(h.interfaces, " ") + "\n")}, nil
	case len(args) == 1 && strings.HasPrefix(args[0], "bridge") && slices.Contains(h.interfaces, args[0]):
		out := args[0] + ": flags=8843<UP>\n"
		for _, m := range h.members {
			out += "\tmember: " + m + " flags=143<LEARNING>\n"
		}
		return runner.Output{Stdout: []byte(out)}, nil
	case len(args) == 1:
		if !slices.Contains(h.interfaces, args[0]) {
			return runner.Output{}, fmt.Errorf("interface %s does not exist", args[0])
		}
		out := args[0] + ": flags=8902<BROADCAST>\n"
		if d := h.descriptions[args[0]]; d != "" {
			out += "\tdescription: " + d + "\n"
		}
		return runner.Output{Stdout: []byte(out)}, nil
	}
	return runner.Output{}, nil
}
func TestCreateSkipsHostTaps(t *testing.T) {
	dir, _, c := testController(t)
	seed(t, c, dir)
	c.Config.DryRun = false
	c.Runner = &hostNetwork{interfaces: []string{"igc0", "bridge99", "tap0", "tap2"}}
	first, err := c.create(protocol.Request{
		Name:     "first",
		Template: "base",
		Kernel:   "debug",
	})
	if err != nil || first.Tap != "tap1" || first.Address != "10.231.0.11" {
		t.Fatal(first.Tap, first.Address, err)
	}
	second, err := c.create(protocol.Request{
		Name:     "second",
		Template: "base",
		Kernel:   "debug",
	})
	if err != nil || second.Tap != "tap3" {
		t.Fatal(second.Tap, err)
	}
}
func TestTapOwnershipAtStartAndDestroy(t *testing.T) {
	for _, scenario := range []struct {
		name        string
		exists      bool
		description string
		member      bool
		owned       bool
	}{
		{"absent", false, "", false, true},
		{"labelled for this VM", true, "vmlab:case", true, true},
		{"labelled for this VM by bhyve-lab", true, "bhyve-lab:case", true, true},
		{"labelled for another VM by bhyve-lab", true, "bhyve-lab:other", true, false},
		{"unlabelled lab bridge member", true, "", true, true},
		{"labelled for another VM", true, "vmlab:other", true, false},
		{"another tool's tap", true, "", false, false},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			dir, _, c := testController(t)
			seed(t, c, dir)
			vm := createTest(t, c, "case", false, true)
			c.Config.DryRun = false
			h := &hostNetwork{interfaces: []string{"bridge99"}, descriptions: map[string]string{vm.Tap: scenario.description}}
			if scenario.exists {
				h.interfaces = append(h.interfaces, vm.Tap)
			}
			if scenario.member {
				h.members = []string{vm.Tap}
			}
			c.Runner = h
			_, err := c.platform.network(vm, vm.Tap, c.Config.Bridge, true)
			if (err == nil) != scenario.owned {
				t.Fatal("network:", err)
			}
			labelled := slices.Contains(h.calls, vm.Tap+" description vmlab:case")
			if labelled != scenario.owned {
				t.Fatal("labelled:", labelled, h.calls)
			}
			if !scenario.exists {
				return
			}
			h.calls = nil
			if err = c.destroy(vm.Name, false); err != nil {
				t.Fatal(err)
			}
			if destroyed := slices.Contains(h.calls, vm.Tap+" destroy"); destroyed != scenario.owned {
				t.Fatal("destroyed:", destroyed, h.calls)
			}
			if exists(c.path("vms", vm.Name)) {
				t.Fatal("VM state kept")
			}
		})
	}
}

func TestProcstatIdentityAfterUpgrade(t *testing.T) {
	const program = "/usr/local/libexec/vmlab-console"
	header := "  PID COMM                OSREL PATH\n"
	args := "  PID COMM             ARGS\n 9032 vmlab-console    " + program + " --socket /run/vm/console.sock\n"
	root := "  PID COMM EUID RUID SVUID EGID RGID SVGID UMASK FLAGS GROUPS\n 9032 vmlab-console 0 0 0 0 0 0 022 - 0\n"
	user := strings.Replace(root, " 0 0 0 0 0 0 ", " 1001 1001 1001 1001 1001 1001 ", 1)
	for _, tc := range []struct {
		name, binary, args, creds string
		owned                     bool
	}{
		{"path known", header + " 9032 vmlab-console 1501000 " + program + "\n", args, root, true},
		{"binary replaced", header, args, root, true},
		{"binary replaced, lab user", header, args, user, false},
		{"path known, lab user", header + " 9032 vmlab-console 1501000 " + program + "\n", args, user, false},
		{"other program, binary replaced", header, "  PID COMM ARGS\n 9032 sh /bin/sh " + program + " /run/vm/console.sock\n", root, false},
		{"other path", header + " 9032 vmlab-console 1501000 /tmp/vmlab-console\n", args, root, false},
		{"other identity", header, strings.Replace(args, "/run/vm/", "/run/other/", 1), root, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := functionRunner(func(_ context.Context, _ string, a []string, _ []byte) (runner.Output, error) {
				switch a[0] {
				case "-b":
					return runner.Output{Stdout: []byte(tc.binary)}, nil
				case "-s":
					return runner.Output{Stdout: []byte(tc.creds)}, nil
				}
				return runner.Output{Stdout: []byte(tc.args)}, nil
			})
			p := procstatProcesses{r: r, uid: 0}
			if got := p.Owned(context.Background(), uint32(os.Getpid()), program, "/run/vm/console.sock"); got != tc.owned {
				t.Fatal(got)
			}
		})
	}
}

func TestListReportsLivePhaseOfEveryVM(t *testing.T) {
	dir, _, c := testController(t)
	seed(t, c, dir)
	response := c.Handle(context.Background(), protocol.Request{Version: protocol.Version, Operation: protocol.VMList})
	if !response.OK || string(response.Data) != "[]" {
		t.Fatal(response)
	}
	createTest(t, c, "case-one", false, true)
	running := createTest(t, c, "case-two", false, true)
	c.Config.DryRun = false
	c.Processes = &fakeProcesses{owned: true, live: true}
	writeTest(t, filepath.Join(c.runtime(running.Name), "hypervisor.pid"), "42\n")
	vms, err := c.list()
	if err != nil || len(vms) != 2 {
		t.Fatal(vms, err)
	}
	if vms[0].Name != "case-one" || vms[0].Phase != model.Created || vms[0].PID != nil {
		t.Fatalf("%+v", vms[0])
	}
	if vms[1].Name != "case-two" || vms[1].Phase != model.Running || vms[1].PID == nil || *vms[1].PID != 42 {
		t.Fatalf("%+v", vms[1])
	}
}

// kernelBlob is where the store keeps a file of a named kernel.
func kernelBlob(t *testing.T, c *Controller, kernel, path string) string {
	t.Helper()
	kern, err := c.namedKernel(kernel)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range kern.Files {
		if f.Path == path {
			return c.blob(f.SHA256)
		}
	}
	t.Fatal("no", path, "in", kernel)
	return ""
}

func TestMissingRecordsAreNamed(t *testing.T) {
	_, _, c := testController(t)
	for _, tc := range []struct {
		request protocol.Request
		want    string
	}{
		{protocol.Request{Operation: protocol.VMStatus, Name: "nope"}, "no VM named nope"},
		{protocol.Request{Operation: protocol.VMDestroy, Name: "nope"}, "no VM named nope"},
		{protocol.Request{
			Operation: protocol.TemplateRemove,
			Name:      "nope",
			Confirm:   true,
		}, "no template named nope"},
		{protocol.Request{Operation: protocol.KernelRemove, Name: "nope"}, "no kernel named nope"},
		{protocol.Request{
			Operation: protocol.VMCreate,
			Name:      "vm1",
			Template:  "nope",
			Kernel:    "k",
		}, "no template named nope"},
	} {
		tc.request.Version = protocol.Version
		if got := c.Handle(context.Background(), tc.request); got.OK || got.Message != tc.want {
			t.Errorf("%s: %q, want %q", tc.request.Operation, got.Message, tc.want)
		}
	}
}

func TestRefusalsThatConfirmLiftsAreMarked(t *testing.T) {
	dir, _, c := testController(t)
	seed(t, c, dir)
	createTest(t, c, "kept", false, false)
	for _, r := range []protocol.Request{
		{Operation: protocol.VMDestroy, Name: "kept"},
		{Operation: protocol.TemplateRemove, Name: "base"},
		{Operation: protocol.HostInit},
	} {
		r.Version = protocol.Version
		if got := c.Handle(context.Background(), r); got.OK || !got.NeedsConfirm {
			t.Errorf("%s: %+v", r.Operation, got)
		}
	}
	// Other failures aren't, so a client never offers to confirm them.
	got := c.Handle(context.Background(), protocol.Request{
		Version:   protocol.Version,
		Operation: protocol.TemplateRemove,
		Name:      "nope",
	})
	if got.OK || got.NeedsConfirm || got.Message != "no template named nope" {
		t.Fatalf("%+v", got)
	}
}

// run clean never destroys a kept VM, so its refusal isn't one a yes could
// lift: it names vm destroy instead.
func TestRunCleanRefusesKeptVMs(t *testing.T) {
	dir, _, c := testController(t)
	seed(t, c, dir)
	createTest(t, c, "keeper", false, false)
	clean := request(protocol.RunClean, "keeper")
	clean.Confirm = true
	got := c.Handle(context.Background(), clean)
	if got.OK || got.NeedsConfirm || !strings.Contains(got.Message, "use vm destroy keeper --confirm") {
		t.Fatalf("%+v", got)
	}
	if !exists(c.path("vms", "keeper")) {
		t.Fatal("run clean destroyed a kept VM")
	}
}
