package controller

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"vmlab/internal/config"
	"vmlab/internal/kerneldump"
	"vmlab/internal/model"
	"vmlab/internal/protocol"
	"vmlab/internal/runner"
	"vmlab/internal/store"
)

func qemuController(t *testing.T, backend string) (string, *runner.Real, *Controller) {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Default()
	cfg.Hypervisor = config.QEMU
	cfg.Swtpm = config.SwtpmPrograms[1]
	cfg.SocketPath = filepath.Join(dir, "run/control.sock")
	cfg.StateRoot = filepath.Join(dir, "state")
	cfg.ArtifactRoot = filepath.Join(dir, "artifacts")
	cfg.ZFSRoot = "tank/vmlab"
	cfg.StorageBackend = backend
	cfg.DryRun = true
	cfg.Firmware = filepath.Join(dir, "OVMF_CODE.fd")
	cfg.FirmwareVars = filepath.Join(dir, "OVMF_VARS.fd")
	cfg.SSHAuthorizedKeys = filepath.Join(dir, "key.pub")
	cfg.AllowedImportRoots = []string{dir}
	writeTest(t, cfg.Firmware, "code")
	writeTest(t, cfg.FirmwareVars, "vars")
	writeTest(t, cfg.SSHAuthorizedKeys, testPublicKey+"\n")
	r := &runner.Real{DryRun: true}
	c, err := New(cfg, r)
	if err != nil {
		t.Fatal(err)
	}
	if backend == "file" {
		if err = c.initFileStorage(); err != nil {
			t.Fatal(err)
		}
	}
	c.Clock = fakeClock{}
	return dir, r, c
}

// seedLinux registers a Linux template and a kernel build tree.
func seedLinux(t *testing.T, c *Controller, dir string) {
	t.Helper()
	writeTest(t, filepath.Join(dir, "linux.raw"), "disk")
	if _, err := c.importTemplate(protocol.Request{
		Name:       "debian",
		Source:     filepath.Join(dir, "linux.raw"),
		GuestOS:    model.Linux,
		RootDevice: "/dev/vda1",
	}); err != nil {
		t.Fatal(err)
	}
	tree := filepath.Join(dir, "linux-build")
	for p, body := range map[string]string{
		"arch/x86/boot/bzImage":         "bzimage",
		"vmlinux":                       "vmlinux",
		"System.map":                    "map",
		".config":                       "CONFIG_PVPANIC=y",
		"include/config/kernel.release": "6.12.0-vmlab\n",
		"lib/modules/6.12.0-vmlab/kernel/drivers/misc/panic_open.ko": "ko",
		"lib/modules/6.12.0-vmlab/modules.dep":                       "dep",
		// Real module trees have names that differ only in case.
		"lib/modules/6.12.0-vmlab/kernel/net/netfilter/xt_DSCP.ko": "upper",
		"lib/modules/6.12.0-vmlab/kernel/net/netfilter/xt_dscp.ko": "lower",
		"drivers/misc/panic_open.o":                                "not copied",
	} {
		writeTest(t, filepath.Join(tree, p), body)
	}
	if err := os.Symlink(tree, filepath.Join(tree, "lib/modules/6.12.0-vmlab/build")); err != nil {
		t.Fatal(err)
	}
	if _, err := c.registerKernel(protocol.Request{
		Name:    "linux-debug",
		Source:  tree,
		Kind:    model.KernelKindBuild,
		GuestOS: model.Linux,
	}); err != nil {
		t.Fatal(err)
	}
}

func qemuArgs(t *testing.T, c *Controller, vm model.VM) []string {
	t.Helper()
	args, err := c.engineFor(vm).args(vm)
	if err != nil {
		t.Fatal(err)
	}
	return args
}

func argAfter(args []string, flag, prefix string) string {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag && strings.HasPrefix(args[i+1], prefix) {
			return args[i+1]
		}
	}
	return ""
}

func TestLinuxSymbolsFromBuildTree(t *testing.T) {
	dir, _, c := qemuController(t, "zfs")
	seedLinux(t, c, dir)
	kern, err := c.namedKernel("linux-debug")
	if err != nil {
		t.Fatal(err)
	}
	paths := []string{}
	for _, f := range kern.Files {
		paths = append(paths, filepath.ToSlash(f.Path))
	}
	want := []string{"System.map", "bzImage", "config", "lib/modules/6.12.0-vmlab/kernel/drivers/misc/panic_open.ko", "lib/modules/6.12.0-vmlab/kernel/net/netfilter/xt_DSCP.ko", "lib/modules/6.12.0-vmlab/kernel/net/netfilter/xt_dscp.ko", "lib/modules/6.12.0-vmlab/modules.dep", "vmlinux"}
	if !slices.Equal(paths, want) || kern.Release != "6.12.0-vmlab" || kern.GuestOS() != model.Linux {
		t.Fatal(paths, kern.Release, kern.GuestOS())
	}
	writeTest(t, filepath.Join(dir, "partial/vmlinux"), "x")
	if _, err := c.registerKernel(protocol.Request{
		Name:    "partial",
		Source:  filepath.Join(dir, "partial"),
		Kind:    model.KernelKindBundle,
		GuestOS: model.Linux,
	}); err == nil {
		t.Fatal("accepted Linux symbols without a kernel image")
	}
}

func TestTemplateAndSymbolGuestsMustMatch(t *testing.T) {
	dir, _, c := qemuController(t, "zfs")
	seedLinux(t, c, dir)
	writeTest(t, filepath.Join(dir, "symbols/kernel"), "kernel")
	writeTest(t, filepath.Join(dir, "symbols/kernel.debug"), "debug")
	if _, err := c.registerKernel(protocol.Request{
		Name:   "freebsd-debug",
		Source: filepath.Join(dir, "symbols"),
		Kind:   model.KernelKindBundle,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.create(protocol.Request{
		Name:     "mixed",
		Template: "debian",
		Kernel:   "freebsd-debug",
	}); err == nil || !strings.Contains(err.Error(), "but kernel") {
		t.Fatal("accepted mismatched guest OS", err)
	}
	if _, err := c.importTemplate(protocol.Request{
		Name:    "noroot",
		Source:  filepath.Join(dir, "linux.raw"),
		GuestOS: model.Linux,
	}); err == nil {
		t.Fatal("accepted Linux template without root device")
	}
	for _, args := range []string{"quiet; reboot", "a\"b", "$(id)"} {
		if _, err := c.create(protocol.Request{
			Name:       "bad-args",
			Template:   "debian",
			Kernel:     "linux-debug",
			KernelArgs: args,
		}); err == nil {
			t.Fatal("accepted kernel arguments", args)
		}
	}
	if _, err := c.create(protocol.Request{
		Name:       "bad-dump",
		Template:   "debian",
		Kernel:     "linux-debug",
		DumpMethod: model.DumpDisk,
	}); err == nil {
		t.Fatal("accepted a FreeBSD dump method for Linux")
	}
}

func TestQEMULinuxGuestArguments(t *testing.T) {
	dir, _, c := qemuController(t, "zfs")
	seedLinux(t, c, dir)
	port := uint16(2345)
	vm, err := c.create(protocol.Request{
		Name:       "linux-one",
		Template:   "debian",
		Kernel:     "linux-debug",
		KernelArgs: "oops=panic nokaslr",
		Share9P:    true,
		GDBPort:    &port,
	})
	if err != nil {
		t.Fatal(err)
	}
	if vm.Hypervisor() != config.QEMU || vm.GuestOS() != model.Linux || vm.Provisioning() != model.ProvisionSeed || vm.DumpMethodName() != model.DumpGuestMemory || vm.MAC != "02:76:6d:00:00:00" {
		t.Fatalf("%+v", vm)
	}
	if vm, err = c.writeSeeds(vm); err != nil {
		t.Fatal(err)
	}
	args := qemuArgs(t, c, vm)
	private := filepath.Join(c.runtime(vm.Name), model.QEMUPrivateDir)
	for _, want := range [][2]string{
		{"-machine", "q35,accel=kvm"},
		{"-action", "reboot=shutdown,shutdown=poweroff,panic=pause"},
		{"-qmp", "unix:" + private + "/qmp.sock,server=on,wait=off"},
		{"-chardev", "socket,id=serial0,path=" + private + "/serial.sock,server=off"},
		{"-device", "pvpanic"},
		{"-device", "virtio-blk-pci,drive=dump0,bus=pcie.0,addr=0x4,serial=vmlab-dump"},
		{"-device", "virtio-net-pci,netdev=net0,bus=pcie.0,addr=0x7,mac=02:76:6d:00:00:00"},
		{"-netdev", "tap,id=net0,ifname=tap0,script=no,downscript=no"},
		{"-kernel", kernelBlob(t, c, "linux-debug", "bzImage")},
		{"-append", "root=/dev/vda1 ro console=ttyS0,115200 panic=10 oops=panic nokaslr"},
		{"-gdb", "tcp:127.0.0.1:2345"},
		{"-drive", "if=none,id=seed0,format=raw,readonly=on,file=" + vm.Seed},
		{"-drive", "if=none,id=payload0,format=raw,readonly=on,file=" + vm.Payload},
	} {
		if got := argAfter(args, want[0], want[1]); got != want[1] {
			t.Errorf("missing %s %s", want[0], want[1])
		}
	}
	if argAfter(args, "-fsdev", "local,id=labshare,path="+c.share(vm.Name)) == "" {
		t.Error("missing 9p share")
	}
	flags := c.engineFor(vm).supervisorFlags(vm)
	if !slices.Equal(flags, []string{"--qmp-events", private + "/qmp-events.sock"}) {
		t.Fatal(flags)
	}
	if !slices.Equal(c.engineFor(vm).consoleFlags(vm), []string{"--serial-socket", private + "/serial.sock"}) {
		t.Fatal(c.engineFor(vm).consoleFlags(vm))
	}
	kdump, err := c.create(protocol.Request{
		Name:       "linux-kdump",
		Template:   "debian",
		Kernel:     "linux-debug",
		DumpMethod: model.DumpKdump,
	})
	if err != nil {
		t.Fatal(err)
	}
	args = qemuArgs(t, c, kdump)
	if slices.Contains(args, "pvpanic") || !strings.Contains(argAfter(args, "-append", "root="), "crashkernel=256M") || argAfter(args, "-action", "reboot=shutdown") != "reboot=shutdown,shutdown=poweroff" {
		t.Fatal("kdump guest arguments", args)
	}
}

func TestQEMUValuesEscapeCommas(t *testing.T) {
	if qemuValue("/a,b") != "/a,,b" {
		t.Fatal(qemuValue("/a,b"))
	}
}

// readFAT extracts a file from a FAT image with mtools when available.
func readFAT(t *testing.T, image, path string) string {
	t.Helper()
	if _, err := exec.LookPath("mtype"); err != nil {
		t.Skip("mtools not installed")
	}
	cmd := exec.Command("mtype", "-i", image, "::/"+path)
	cmd.Env = append(os.Environ(), "MTOOLSRC=/dev/null")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v %s", path, err, out)
	}
	return string(out)
}

func TestLinuxSeedAndPayload(t *testing.T) {
	dir, _, c := qemuController(t, "zfs")
	seedLinux(t, c, dir)
	vm, err := c.create(protocol.Request{
		Name:       "seeded",
		Template:   "debian",
		Kernel:     "linux-debug",
		DumpMethod: model.DumpKdump,
	})
	if err != nil {
		t.Fatal(err)
	}
	if vm, err = c.writeSeeds(vm); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(c.seedDir(vm.Name))
	if err != nil || info.Mode().Perm() != 0700 {
		t.Fatal("seed directory is not private", err)
	}
	network := readFAT(t, vm.Seed, "network-config")
	if !strings.Contains(network, `macaddress: "02:76:6d:00:00:00"`) || !strings.Contains(network, `"10.231.0.10/24"`) {
		t.Fatal(network)
	}
	user := readFAT(t, vm.Seed, "user-data")
	if !strings.HasPrefix(user, "#cloud-config\n") || !strings.Contains(user, "ssh_deletekeys: false\n") || !strings.Contains(user, "/dev/disk/by-label/CIDATA") {
		t.Fatal(user)
	}
	// cloud-init writes SSH settings only on the first boot, unflushed; the
	// guest script installs them from the seed at every boot instead.
	if strings.Contains(user, "ssh_authorized_keys") || strings.Contains(user, "write_files") {
		t.Fatal("user-data still has per-instance SSH writes", user)
	}
	if readFAT(t, vm.Seed, "vmlab/authorized_keys") != testPublicKey+"\n" || readFAT(t, vm.Seed, "vmlab/sshd_config") != sshdSettings+"\n" {
		t.Fatal("seed SSH files")
	}
	script := readFAT(t, vm.Seed, "vmlab/linux-guest.sh")
	if !strings.Contains(script, `release="6.12.0-vmlab"`) || !strings.Contains(script, "kdump=true") || !strings.Contains(script, "install=false") {
		t.Fatal(script)
	}
	if strings.Contains(user, "runcmd") {
		t.Fatal("runcmd without guest_proxy_apt_http", user)
	}
	// Debian cloud images rewrite apt's mirror lists with https:// after
	// bootcmd on an instance's first boot, so the switch runs again later.
	c.Config.GuestProxy, c.Config.GuestProxyAptHTTP = "http://10.231.0.1:3128", true
	if vm, err = c.writeSeeds(vm); err != nil {
		t.Fatal(err)
	}
	user = readFAT(t, vm.Seed, "user-data")
	if !strings.Contains(user, "runcmd:\n") || !strings.Contains(user, "/bin/sh /run/vmlab/seed/vmlab/apt-http.sh") {
		t.Fatal(user)
	}
	if readFAT(t, vm.Seed, "vmlab/apt-http.sh") != c.linuxAptHTTPScript(vm, "") {
		t.Fatal("apt-http.sh")
	}
	root := t.TempDir()
	writeTest(t, filepath.Join(root, "etc/apt/mirrors/debian.list"), "https://deb.debian.org/debian\n")
	apt := filepath.Join(t.TempDir(), "apt-http.sh")
	writeTest(t, apt, c.linuxAptHTTPScript(vm, root))
	if out, err := exec.Command("/bin/sh", apt).CombinedOutput(); err != nil {
		t.Fatal(string(out), err)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "etc/apt/mirrors/debian.list")); string(b) != "http://deb.debian.org/debian\n" {
		t.Fatalf("%q", b)
	}
	c.Config.GuestProxy, c.Config.GuestProxyAptHTTP = "", false
	archive := readFAT(t, vm.Payload, "modules/6.12.0-vmlab.tar")
	tr := tar.NewReader(strings.NewReader(archive))
	names := map[string]string{}
	for {
		h, err := tr.Next()
		if err != nil {
			break
		}
		b, _ := io.ReadAll(tr)
		names[h.Name] = string(b)
	}
	if names["kernel/drivers/misc/panic_open.ko"] != "ko" || names["kernel/net/netfilter/xt_DSCP.ko"] != "upper" || names["kernel/net/netfilter/xt_dscp.ko"] != "lower" || len(names) != 4 {
		t.Fatal("payload module archive", names)
	}
	if vm.PayloadManifest == "" || strings.TrimSpace(readFAT(t, vm.Payload, "MANIFEST")) != vm.PayloadManifest {
		t.Fatal("payload manifest")
	}
	// Seeds are regenerated on every start and removed with the VM.
	if _, err = c.writeSeeds(vm); err != nil {
		t.Fatal(err)
	}
	if err = c.destroy(vm.Name, false); err == nil {
		t.Fatal("destroyed a non-disposable VM")
	}
	if err = c.destroy(vm.Name, true); err != nil || exists(c.seedDir(vm.Name)) {
		t.Fatal("seeds remain", err)
	}
}

// seedFreeBSD registers a FreeBSD template and kernel on a QEMU controller.
func seedFreeBSD(t *testing.T, c *Controller, dir string) {
	t.Helper()
	writeTest(t, filepath.Join(dir, "base.raw"), "disk")
	if _, err := c.importTemplate(protocol.Request{Name: "base", Source: filepath.Join(dir, "base.raw")}); err != nil {
		t.Fatal(err)
	}
	writeTest(t, filepath.Join(dir, "symbols/kernel"), "kernel")
	writeTest(t, filepath.Join(dir, "symbols/kernel.debug"), "debug")
	writeTest(t, filepath.Join(dir, "symbols/panic_open.ko"), "module")
	if _, err := c.registerKernel(protocol.Request{
		Name:   "debug",
		Source: filepath.Join(dir, "symbols"),
		Kind:   model.KernelKindBundle,
	}); err != nil {
		t.Fatal(err)
	}
}

func TestFreeBSDGuestOnQEMU(t *testing.T) {
	dir, _, c := qemuController(t, "zfs")
	seedFreeBSD(t, c, dir)
	vm, err := c.create(protocol.Request{
		Name:     "bsd",
		Template: "base",
		Kernel:   "debug",
	})
	if err != nil {
		t.Fatal(err)
	}
	if vm.Provisioning() != model.ProvisionSeed || vm.DumpMethodName() != model.DumpDisk {
		t.Fatalf("%+v", vm)
	}
	if vm, err = c.writeSeeds(vm); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(readFAT(t, vm.Seed, "vmlab/rc.conf"), `dumpdev="/dev/vtbd1"`) {
		t.Fatal("FreeBSD rc.conf block")
	}
	if readFAT(t, vm.Payload, "boot/kernel/kernel") != "kernel" || readFAT(t, vm.Payload, "boot/kernel/panic_open.ko") != "module" {
		t.Fatal("FreeBSD payload")
	}
	// Every guest reboot ends QEMU; the supervisor restarts it once, and only
	// when the guest marked the reboot on its dump disk.
	args := qemuArgs(t, c, vm)
	if argAfter(args, "-action", "reboot=") != "reboot=shutdown,shutdown=poweroff" || slices.Contains(args, "-kernel") || slices.Contains(args, "pvpanic") {
		t.Fatal(args)
	}
	flags := c.engineFor(vm).supervisorFlags(vm)
	if i := slices.Index(flags, "--reboot-disk"); !slices.Contains(flags, "--reboots") || i < 0 || flags[i+1] != vm.DumpDevice {
		t.Fatal(flags)
	}
}

// dumpImage writes a FreeBSD kernel dump at the end of a raw dump disk.
func dumpImage(t *testing.T, path string, data []byte) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	size := info.Size()
	header := make([]byte, kerneldump.HeaderSize)
	copy(header, kerneldump.MagicDump)
	copy(header[20:], "amd64")
	binary.BigEndian.PutUint32(header[32:], kerneldump.Version)
	binary.BigEndian.PutUint64(header[40:], uint64(len(data)))  // dumplength
	binary.BigEndian.PutUint32(header[60:], 512)                // blocksize
	binary.BigEndian.PutUint64(header[496:], uint64(len(data))) // dumpextent
	binary.BigEndian.PutUint32(header[508:], kerneldump.Parity(header))
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	trailer := size - 512
	leader := trailer - int64(len(data)) - 512
	for off, b := range map[int64][]byte{leader: header, leader + 512: data, trailer: header} {
		if _, err = f.WriteAt(b, off); err != nil {
			t.Fatal(err)
		}
	}
}

func TestFreeBSDDumpCollectedWithoutSavecore(t *testing.T) {
	dir, _, c := qemuController(t, "file")
	c.Config.DumpSize = "1M"
	seedFreeBSD(t, c, dir)
	vm, err := c.create(protocol.Request{
		Name:       "bsd",
		Template:   "base",
		Kernel:     "debug",
		Disposable: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	core := bytes.Repeat([]byte("minidump"), 1000)
	dumpImage(t, vm.DumpDevice, core)
	c.Clock = fakeClock{}
	// Only the artifact chmod reaches the runner; extraction is in-process.
	c.Config.DryRun = false
	var records []runner.Command
	c.Runner = functionRunner(func(_ context.Context, p string, args []string, _ []byte) (runner.Output, error) {
		records = append(records, runner.Command{Program: p, Args: args})
		return runner.Output{}, nil
	})
	c.Processes = &fakeProcesses{}
	out, err := c.collect(vm.Name)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(out, "vmcore.0"))
	if err != nil || !bytes.Equal(got, core) {
		t.Fatal("extracted core", err)
	}
	if !exists(filepath.Join(out, "raw/dump.raw")) {
		t.Fatal("raw dump copy missing")
	}
	if _, _, err = kerneldump.Extract(vm.DumpDevice, t.TempDir()); err != kerneldump.ErrNoDump {
		t.Fatal("dump not cleared", err)
	}
	for _, cmd := range records {
		if cmd.Program == savecore || cmd.Program == mdconfig {
			t.Fatal("ran a FreeBSD tool on a Linux host:", cmd.Program)
		}
	}
	// Without kgdb on the host, analysis explains where the run is.
	c.Config.KGDB = filepath.Join(dir, "missing-kgdb")
	if _, err = c.analyze(vm.Name, nil); err == nil || !strings.Contains(err.Error(), "offline analysis") {
		t.Fatal(err)
	}
}

func TestGuestMemoryCollectionAndCrashAnalysis(t *testing.T) {
	dir, _, c := qemuController(t, "zfs")
	seedLinux(t, c, dir)
	c.Clock = fakeClock{}
	response := c.Handle(context.Background(), protocol.Request{
		Version:   protocol.Version,
		Operation: protocol.RunStart,
		Name:      "panicky",
		Template:  "debian",
		Kernel:    "linux-debug",
	})
	if !response.OK {
		t.Fatal(response.Message)
	}
	out, err := c.collect("panicky")
	if err != nil {
		t.Fatal(err)
	}
	vm, err := c.load("panicky")
	if err != nil || vm.Phase != model.Collected {
		t.Fatal(vm.Phase, err)
	}
	var record collectionRecord
	if err = store.Read(filepath.Join(out, "collection.json"), &record); err != nil || record.Method != model.DumpGuestMemory || !record.Verified {
		t.Fatalf("%+v %v", record, err)
	}
	crash := filepath.Join(dir, "crash")
	writeTest(t, crash, "")
	c.Config.Crash = crash
	r := &failingRunner{}
	c.Runner = r
	report, err := c.analyze("panicky", nil)
	if err != nil || filepath.Base(report) != "crash.txt" {
		t.Fatal(report, err)
	}
	found := false
	for _, cmd := range r.records {
		if cmd.Program == crash {
			found = true
			if !slices.Equal(cmd.Args, []string{"-s", kernelBlob(t, c, "linux-debug", "vmlinux"), filepath.Join(out, guestMemoryCore)}) {
				t.Fatal(cmd.Args)
			}
		}
	}
	if !found {
		t.Fatal("crash did not run")
	}
	var analysis struct {
		Analyzer   string `json:"analyzer"`
		Conclusive bool   `json:"conclusive"`
	}
	if err = store.Read(filepath.Join(out, "analysis.json"), &analysis); err != nil || analysis.Analyzer != "crash" || analysis.Conclusive {
		t.Fatalf("%+v %v", analysis, err)
	}
}

func TestCrashCommandsLoadModules(t *testing.T) {
	script, err := crashCommands([]model.AnalysisModule{{Module: "/run/modules/x/panic-open.ko"}}, "")
	if err != nil || !strings.Contains(script, "mod -s panic_open /run/modules/x/panic-open.ko\n") || !strings.HasSuffix(script, "exit\n") {
		t.Fatal(script, err)
	}
	if script, err = crashCommands(nil, "/state/lib/modules/6.12"); err != nil || !strings.Contains(script, "mod -S /state/lib/modules/6.12\n") {
		t.Fatal(script, err)
	}
	if _, err = crashCommands([]model.AnalysisModule{{Module: "/x;y.ko"}}, ""); err == nil {
		t.Fatal("accepted unsafe module path")
	}
	if !conclusiveReport(true, "      PANIC: \"Kernel panic - not syncing\"") || conclusiveReport(true, "no panic") {
		t.Fatal("crash conclusiveness")
	}
	if !conclusiveReport(false, "=== panic ===\n$1 = 0xffffffff81 \"page fault\"") || conclusiveReport(false, "=== panic ===\n$1 = 0x0") {
		t.Fatal("kgdb conclusiveness")
	}
}

// ipHost fakes iproute2 JSON output for a host with the given links.
type ipHost struct {
	links []ipLink
	calls []string
}

func (h *ipHost) Run(_ context.Context, program string, args []string, _ []byte) (runner.Output, error) {
	h.calls = append(h.calls, strings.Join(args, " "))
	if program != ipProgram || len(args) == 0 || args[0] != "-j" {
		return runner.Output{}, nil
	}
	selected := h.links
	if i := slices.Index(args, "dev"); i >= 0 {
		selected = nil
		for _, l := range h.links {
			if l.Name == args[i+1] {
				selected = append(selected, l)
			}
		}
		if len(selected) == 0 {
			return runner.Output{}, fmt.Errorf("Device \"%s\" does not exist", args[i+1])
		}
	}
	b, _ := json.Marshal(selected)
	return runner.Output{Stdout: b}, nil
}

func TestLinuxNetworkOwnership(t *testing.T) {
	for _, scenario := range []struct {
		name  string
		tap   *ipLink
		owned bool
	}{
		{"absent", nil, true},
		{"alias for this VM", &ipLink{
			Name:   "tap0",
			Alias:  "vmlab:case",
			Master: "bridge99",
		}, true},
		{"unaliased bridge member", &ipLink{Name: "tap0", Master: "bridge99"}, true},
		{"alias for another VM", &ipLink{Name: "tap0", Alias: "vmlab:other"}, false},
		{"another tool's tap", &ipLink{Name: "tap0"}, false},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			dir, _, c := qemuController(t, "zfs")
			seedLinux(t, c, dir)
			vm, err := c.create(protocol.Request{
				Name:       "case",
				Template:   "debian",
				Kernel:     "linux-debug",
				Disposable: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			c.Config.DryRun = false
			h := &ipHost{}
			if scenario.tap != nil {
				h.links = append(h.links, *scenario.tap)
			}
			c.Runner = h
			created, err := c.platform.network(vm, vm.Tap, c.Config.Bridge, true)
			if (err == nil) != scenario.owned {
				t.Fatal(err)
			}
			if created != (scenario.tap == nil) {
				t.Fatal("created", created)
			}
			if got := slices.Contains(h.calls, "link set dev tap0 alias vmlab:case"); got != scenario.owned {
				t.Fatal("alias", h.calls)
			}
			if scenario.owned && !slices.Contains(h.calls, "link add name bridge99 type bridge") {
				t.Fatal("bridge not created", h.calls)
			}
			h.calls = nil
			if err = c.platform.releaseTap(vm, vm.Tap, c.Config.Bridge); err != nil {
				t.Fatal(err)
			}
			if deleted := slices.Contains(h.calls, "link del dev tap0"); deleted != (scenario.owned && scenario.tap != nil) {
				t.Fatal("deleted", deleted, h.calls)
			}
		})
	}
}

func TestLinuxImageAttachmentParsing(t *testing.T) {
	_, _, c := qemuController(t, "file")
	c.Config.DryRun = false
	c.Runner = functionRunner(func(_ context.Context, p string, args []string, _ []byte) (runner.Output, error) {
		switch p {
		case findmnt:
			return runner.Output{Stdout: []byte("/dev/loop3p1 /run/vmlab/vms/a/mount\nproc /proc\n")}, nil
		case losetup:
			if args[0] == "--list" {
				return runner.Output{Stdout: []byte(`{"loopdevices":[{"name":"/dev/loop3","back-file":"/s/vms/a/disk.raw"},{"name":"/dev/loop4","back-file":"/s/vms/b/disk.raw (deleted)"},{"name":"/dev/loop5","back-file":"/other"}]}`)}, nil
			}
			return runner.Output{Stdout: []byte("/dev/loop7\n")}, nil
		}
		return runner.Output{}, nil
	})
	got, err := c.platform.attachedImages("/s/vms/b/disk.raw")
	if err != nil || !slices.Equal(got, []string{"loop4"}) {
		t.Fatal(got, err)
	}
	m, err := c.platform.mounts()
	if err != nil || m[0] != (mountEntry{"loop3p1", "/run/vmlab/vms/a/mount"}) {
		t.Fatal(m, err)
	}
	if d, err := c.platform.attachImage("/s/x.raw", true); err != nil || d != "/dev/loop7" {
		t.Fatal(d, err)
	}
}

func TestProcIdentity(t *testing.T) {
	root := t.TempDir()
	pid := uint32(os.Getpid())
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, fmt.Sprint(pid))
	writeTest(t, filepath.Join(dir, "cmdline"), "/usr/local/libexec/vmlab-supervise\x00--status\x00/run/vm/exit.json\x00")
	if err = os.Symlink(self, filepath.Join(dir, "exe")); err != nil {
		t.Fatal(err)
	}
	p := procProcesses{root: root, uid: 0}
	if p.Owned(context.Background(), pid, self, "/run/vm/exit.json") {
		t.Fatal("accepted a process without root credentials")
	}
	writeTest(t, filepath.Join(dir, "status"), "Name:\tvmlab-supervise\nUid:\t1000\t0\t0\t0\n")
	if p.Owned(context.Background(), pid, self, "/run/vm/exit.json") {
		t.Fatal("accepted a non-root real UID")
	}
	writeTest(t, filepath.Join(dir, "status"), "Name:\tvmlab-supervise\nUid:\t0\t0\t0\t0\n")
	if !p.Owned(context.Background(), pid, self, "/run/vm/exit.json") {
		t.Fatal("own process not recognized")
	}
	if p.Owned(context.Background(), pid, self, "/run/other/exit.json") || p.Owned(context.Background(), pid, "/usr/bin/other", "/run/vm/exit.json") {
		t.Fatal("identity mismatch accepted")
	}
}

func TestQEMUStatsAndVersion(t *testing.T) {
	raw := json.RawMessage(`[{"provider":"kvm","qom-path":"/machine/unattached/device[0]","stats":[{"name":"exits","value":42},{"name":"halt_wait_hist","value":[1,2]}]}]`)
	s, err := qemuStats("vm", raw, time.Unix(10, 0))
	if err != nil || len(s.VCPUs) != 1 || len(s.VCPUs[0].Counters) != 1 || s.VCPUs[0].Counters[0].Description != "kvm:exits" || s.VCPUs[0].Counters[0].Value != 42 {
		t.Fatalf("%+v %v", s, err)
	}
	for out, ok := range map[string]bool{"QEMU emulator version 10.0.13 (Debian)": true, "QEMU emulator version 7.1.0": false, "QEMU emulator version 7.2.0": true, "nonsense": false} {
		if _, got := qemuVersion(out); got != ok {
			t.Error(out, got)
		}
	}
}

func TestDoctorReportsCapabilities(t *testing.T) {
	_, _, c := qemuController(t, "zfs")
	response := c.Handle(context.Background(), protocol.Request{Version: protocol.Version, Operation: protocol.HostDoctor})
	var d protocol.Doctor
	if err := json.Unmarshal(response.Data, &d); err != nil {
		t.Fatal(err)
	}
	if d.Capabilities.Hypervisor != config.QEMU || !slices.Contains(d.Capabilities.DumpMethods, model.DumpGuestMemory) || len(d.Checks) == 0 {
		t.Fatalf("%+v", d)
	}
}

func TestVFIOBinding(t *testing.T) {
	sysfs := t.TempDir()
	for dev, driver := range map[string]string{"0000:03:00.0": "vfio-pci", "0000:04:00.0": "igb"} {
		if err := os.MkdirAll(filepath.Join(sysfs, dev), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("../../../bus/pci/drivers/"+driver, filepath.Join(sysfs, dev, "driver")); err != nil {
			t.Fatal(err)
		}
	}
	if !vfioCheck(sysfs, "0000:03:00.0").OK || vfioCheck(sysfs, "0000:04:00.0").OK || vfioCheck(sysfs, "0000:05:00.0").OK {
		t.Fatal("vfio binding checks")
	}
	_, _, c := qemuController(t, "zfs")
	c.Config.AllowedPassthrough = []string{"0000:03:00.0"}
	if err := c.validateDevices([]string{"0/1/0"}, false, nil); err == nil {
		t.Fatal("accepted a bhyve selector on QEMU")
	}
	if err := c.validateDevices([]string{"0000:03:00.0"}, false, nil); err != nil {
		t.Fatal(err)
	}
}

func TestKdumpCollectionReassemblesFlattenedCores(t *testing.T) {
	mount, dest := t.TempDir(), t.TempDir()
	crash := filepath.Join(mount, "202611172131")
	flat := make([]byte, 4096)
	copy(flat, "makedumpfile")
	binary.BigEndian.PutUint64(flat[16:], 1)
	record := func(off int64, data string) []byte {
		b := make([]byte, 16)
		binary.BigEndian.PutUint64(b, uint64(off))
		binary.BigEndian.PutUint64(b[8:], uint64(len(data)))
		return append(b, data...)
	}
	flat = append(flat, record(0, "KDUMP   body")...)
	flat = append(flat, record(-1, "")[:8]...)
	flat = append(flat, bytes.Repeat([]byte{0xff}, 8)...)
	writeTest(t, filepath.Join(crash, "dump.202611172131"), string(flat))
	writeTest(t, filepath.Join(crash, "dmesg.202611172131"), "Kernel panic")
	if err := copyKdump(mount, filepath.Join(dest, "kdump"), 0, 1<<30); err != nil {
		t.Fatal(err)
	}
	core, err := linuxCore(dest)
	if err != nil || filepath.Base(core) != "dump.202611172131.kdump" {
		t.Fatal(core, err)
	}
	if err = verifyLinuxCore(dest); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(core); string(b) != "KDUMP   body" {
		t.Fatalf("%q", b)
	}
}

func TestLinuxGuestScriptOnBhyve(t *testing.T) {
	vm := model.VM{
		Name:           "case",
		GuestOSName:    model.Linux,
		HypervisorName: config.Bhyve,
		KernelArgs:     "oops=panic",
		DumpDevice:     "/dev/zvol/tank/vmlab/vms/case/dump",
		DumpMethod:     model.DumpKdump,
		Payload:        "/p",
	}
	script := linuxGuestScript(vm, model.Kernel{Release: "6.12.117+deb13-amd64"}, "")
	for _, want := range []string{"install=true", `extra="oops=panic"`, "grub-set-default", "grubby --set-default", `printf 'VMLAB-REBOOT %s\n' "$release" | dd of="$dump"`, `echo "GRUB_CMDLINE_LINUX=\"\$GRUB_CMDLINE_LINUX $extra\""`} {
		if !strings.Contains(script, want) {
			t.Errorf("script lacks %q", want)
		}
	}
	if strings.Contains(script, "kexec") || strings.Contains(script, "%!") {
		t.Fatal("script uses kexec or has a formatting error")
	}
	// A rebuild with the same release is installed too: the manifest of the
	// kernel last installed, recorded before the reboot into it, decides.
	install := strings.Index(script, `[ "$manifest" != "$(cat "$kernel_marker" 2>/dev/null)" ]`)
	record := strings.Index(script, `mkdir -p "${kernel_marker%/*}" && echo "$manifest" > "$kernel_marker"`)
	reboot := strings.Index(script, "systemctl reboot")
	if install < 0 || record < install || reboot < record || !strings.Contains(script, "kernel_marker=/var/lib/vmlab/kernel-manifest") {
		t.Fatal("script doesn't reinstall a same-release kernel", install, record, reboot)
	}
	// The marker is written with the dump disk unmounted, since some
	// kernels refuse writes to a mounted device, and before the kernel is
	// recorded as installed; without it the guest doesn't reboot.
	unmount := strings.Index(script, "umount /var/crash")
	mark := strings.Index(script, `| dd of="$dump"`)
	if unmount < 0 || mark < unmount || record < mark || strings.Contains(script, `dd of="$dump" bs=512 count=1 conv=sync 2>/dev/null`) {
		t.Fatal("the reboot marker is written to a mounted disk, after the kernel is recorded, or silently", unmount, mark, record)
	}
	failed := strings.Index(script, "could not mark the reboot")
	if failed < reboot || strings.Contains(script[failed:], "systemctl reboot") {
		t.Fatal("a guest that couldn't mark its reboot reboots anyway")
	}
	for _, want := range []string{`"$instance" != "$(cat /var/lib/vmlab/host-keys`, "ssh-keygen -A", `install -m 0600 "$here/authorized_keys" /root/.ssh/authorized_keys`, `"$here/sshd_config" /etc/ssh/sshd_config.d/50-vmlab.conf`} {
		if !strings.Contains(script, want) {
			t.Errorf("script lacks %q", want)
		}
	}
	// Modules are flushed before they replace the installed tree, and the
	// marker that skips an unchanged set is written after a second flush.
	order := []string{`"$manifest" != "$(cat "$modules/.vmlab-manifest"`, `tar -xf`, `sync &&`, `mv "$modules.vmlab-new" "$modules"`, `depmod -a "$release"`, `sync &&`, `echo "$manifest" > "$modules/.vmlab-manifest"`, `sync &&`}
	rest := script
	for _, want := range order {
		i := strings.Index(rest, want)
		if i < 0 {
			t.Fatalf("module install lacks %q in order", want)
		}
		rest = rest[i+len(want):]
	}
	path := filepath.Join(t.TempDir(), "linux-guest.sh")
	writeTest(t, path, script)
	if out, err := exec.Command("/bin/sh", "-n", path).CombinedOutput(); err != nil {
		t.Fatalf("shell syntax: %v %s", err, out)
	}
	if flags := rebootFlags(nil, vm); !slices.Equal(flags, []string{"--reboots", "1", "--reboot-disk", vm.DumpDevice}) {
		t.Fatal(flags)
	}
	vm.HypervisorName = config.QEMU
	if flags := rebootFlags(nil, vm); flags != nil {
		t.Fatal("QEMU boots Linux kernels directly and needs no reboot", flags)
	}
}
