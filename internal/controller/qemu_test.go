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
	c, e := New(cfg, r)
	if e != nil {
		t.Fatal(e)
	}
	if backend == "file" {
		if e = c.initFileStorage(); e != nil {
			t.Fatal(e)
		}
	}
	return dir, r, c
}

// seedLinux registers a Linux template and a kernel build tree.
func seedLinux(t *testing.T, c *Controller, dir string) {
	t.Helper()
	writeTest(t, filepath.Join(dir, "linux.raw"), "disk")
	if _, e := c.importTemplate(protocol.Request{
		Name:       "debian",
		Source:     filepath.Join(dir, "linux.raw"),
		GuestOS:    model.Linux,
		RootDevice: "/dev/vda1",
	}); e != nil {
		t.Fatal(e)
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
	if e := os.Symlink(tree, filepath.Join(tree, "lib/modules/6.12.0-vmlab/build")); e != nil {
		t.Fatal(e)
	}
	if _, e := c.registerKernel(protocol.Request{
		Name:    "linux-debug",
		Source:  tree,
		Kind:    model.KernelKindBuild,
		GuestOS: model.Linux,
	}); e != nil {
		t.Fatal(e)
	}
}

func qemuArgs(t *testing.T, c *Controller, v model.VM) []string {
	t.Helper()
	args, e := c.engineFor(v).args(v)
	if e != nil {
		t.Fatal(e)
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
	s, e := c.namedKernel("linux-debug")
	if e != nil {
		t.Fatal(e)
	}
	paths := []string{}
	for _, f := range s.Files {
		paths = append(paths, filepath.ToSlash(f.Path))
	}
	want := []string{"System.map", "bzImage", "config", "lib/modules/6.12.0-vmlab/kernel/drivers/misc/panic_open.ko", "lib/modules/6.12.0-vmlab/kernel/net/netfilter/xt_DSCP.ko", "lib/modules/6.12.0-vmlab/kernel/net/netfilter/xt_dscp.ko", "lib/modules/6.12.0-vmlab/modules.dep", "vmlinux"}
	if !slices.Equal(paths, want) || s.Release != "6.12.0-vmlab" || s.GuestOS() != model.Linux {
		t.Fatal(paths, s.Release, s.GuestOS())
	}
	writeTest(t, filepath.Join(dir, "partial/vmlinux"), "x")
	if _, e := c.registerKernel(protocol.Request{
		Name:    "partial",
		Source:  filepath.Join(dir, "partial"),
		Kind:    model.KernelKindBundle,
		GuestOS: model.Linux,
	}); e == nil {
		t.Fatal("accepted Linux symbols without a kernel image")
	}
}

func TestTemplateAndSymbolGuestsMustMatch(t *testing.T) {
	dir, _, c := qemuController(t, "zfs")
	seedLinux(t, c, dir)
	writeTest(t, filepath.Join(dir, "symbols/kernel"), "kernel")
	writeTest(t, filepath.Join(dir, "symbols/kernel.debug"), "debug")
	if _, e := c.registerKernel(protocol.Request{
		Name:   "freebsd-debug",
		Source: filepath.Join(dir, "symbols"),
		Kind:   model.KernelKindBundle,
	}); e != nil {
		t.Fatal(e)
	}
	if _, e := c.create(protocol.Request{
		Name:     "mixed",
		Template: "debian",
		Kernel:   "freebsd-debug",
	}); e == nil || !strings.Contains(e.Error(), "but kernel") {
		t.Fatal("accepted mismatched guest OS", e)
	}
	if _, e := c.importTemplate(protocol.Request{
		Name:    "noroot",
		Source:  filepath.Join(dir, "linux.raw"),
		GuestOS: model.Linux,
	}); e == nil {
		t.Fatal("accepted Linux template without root device")
	}
	for _, args := range []string{"quiet; reboot", "a\"b", "$(id)"} {
		if _, e := c.create(protocol.Request{
			Name:       "bad-args",
			Template:   "debian",
			Kernel:     "linux-debug",
			KernelArgs: args,
		}); e == nil {
			t.Fatal("accepted kernel arguments", args)
		}
	}
	if _, e := c.create(protocol.Request{
		Name:       "bad-dump",
		Template:   "debian",
		Kernel:     "linux-debug",
		DumpMethod: model.DumpDisk,
	}); e == nil {
		t.Fatal("accepted a FreeBSD dump method for Linux")
	}
}

func TestQEMULinuxGuestArguments(t *testing.T) {
	dir, _, c := qemuController(t, "zfs")
	seedLinux(t, c, dir)
	port := uint16(2345)
	v, e := c.create(protocol.Request{
		Name:       "linux-one",
		Template:   "debian",
		Kernel:     "linux-debug",
		KernelArgs: "oops=panic nokaslr",
		Share9P:    true,
		GDBPort:    &port,
	})
	if e != nil {
		t.Fatal(e)
	}
	if v.Hypervisor() != config.QEMU || v.GuestOS() != model.Linux || v.Provisioning() != model.ProvisionSeed || v.DumpMethodName() != model.DumpGuestMemory || v.MAC != "02:76:6d:00:00:00" {
		t.Fatalf("%+v", v)
	}
	if v, e = c.writeSeeds(v); e != nil {
		t.Fatal(e)
	}
	args := qemuArgs(t, c, v)
	private := filepath.Join(c.runtime(v.Name), model.QEMUPrivateDir)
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
		{"-drive", "if=none,id=seed0,format=raw,readonly=on,file=" + v.Seed},
		{"-drive", "if=none,id=payload0,format=raw,readonly=on,file=" + v.Payload},
	} {
		if got := argAfter(args, want[0], want[1]); got != want[1] {
			t.Errorf("missing %s %s", want[0], want[1])
		}
	}
	if argAfter(args, "-fsdev", "local,id=labshare,path="+c.share(v.Name)) == "" {
		t.Error("missing 9p share")
	}
	flags := c.engineFor(v).supervisorFlags(v)
	if !slices.Equal(flags, []string{"--qmp-events", private + "/qmp-events.sock"}) {
		t.Fatal(flags)
	}
	if !slices.Equal(c.engineFor(v).consoleFlags(v), []string{"--serial-socket", private + "/serial.sock"}) {
		t.Fatal(c.engineFor(v).consoleFlags(v))
	}
	kdump, e := c.create(protocol.Request{
		Name:       "linux-kdump",
		Template:   "debian",
		Kernel:     "linux-debug",
		DumpMethod: model.DumpKdump,
	})
	if e != nil {
		t.Fatal(e)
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
	if _, e := exec.LookPath("mtype"); e != nil {
		t.Skip("mtools not installed")
	}
	cmd := exec.Command("mtype", "-i", image, "::/"+path)
	cmd.Env = append(os.Environ(), "MTOOLSRC=/dev/null")
	out, e := cmd.CombinedOutput()
	if e != nil {
		t.Fatalf("%s: %v %s", path, e, out)
	}
	return string(out)
}

func TestLinuxSeedAndPayload(t *testing.T) {
	dir, _, c := qemuController(t, "zfs")
	seedLinux(t, c, dir)
	v, e := c.create(protocol.Request{
		Name:       "seeded",
		Template:   "debian",
		Kernel:     "linux-debug",
		DumpMethod: model.DumpKdump,
	})
	if e != nil {
		t.Fatal(e)
	}
	if v, e = c.writeSeeds(v); e != nil {
		t.Fatal(e)
	}
	info, e := os.Stat(c.seedDir(v.Name))
	if e != nil || info.Mode().Perm() != 0700 {
		t.Fatal("seed directory is not private", e)
	}
	network := readFAT(t, v.Seed, "network-config")
	if !strings.Contains(network, `macaddress: "02:76:6d:00:00:00"`) || !strings.Contains(network, `"192.0.2.10/24"`) {
		t.Fatal(network)
	}
	user := readFAT(t, v.Seed, "user-data")
	if !strings.HasPrefix(user, "#cloud-config\n") || !strings.Contains(user, "ssh_deletekeys: false\n") || !strings.Contains(user, "/dev/disk/by-label/CIDATA") {
		t.Fatal(user)
	}
	// cloud-init writes SSH settings only on the first boot, unflushed; the
	// guest script installs them from the seed at every boot instead.
	if strings.Contains(user, "ssh_authorized_keys") || strings.Contains(user, "write_files") {
		t.Fatal("user-data still has per-instance SSH writes", user)
	}
	if readFAT(t, v.Seed, "vmlab/authorized_keys") != testPublicKey+"\n" || readFAT(t, v.Seed, "vmlab/sshd_config") != sshdSettings+"\n" {
		t.Fatal("seed SSH files")
	}
	script := readFAT(t, v.Seed, "vmlab/linux-guest.sh")
	if !strings.Contains(script, `release="6.12.0-vmlab"`) || !strings.Contains(script, "kdump=true") || !strings.Contains(script, "install=false") {
		t.Fatal(script)
	}
	if strings.Contains(user, "runcmd") {
		t.Fatal("runcmd without guest_proxy_apt_http", user)
	}
	// Debian cloud images rewrite apt's mirror lists with https:// after
	// bootcmd on an instance's first boot, so the switch runs again later.
	c.Config.GuestProxy, c.Config.GuestProxyAptHTTP = "http://192.0.2.1:3128", true
	if v, e = c.writeSeeds(v); e != nil {
		t.Fatal(e)
	}
	user = readFAT(t, v.Seed, "user-data")
	if !strings.Contains(user, "runcmd:\n") || !strings.Contains(user, "/bin/sh /run/vmlab/seed/vmlab/apt-http.sh") {
		t.Fatal(user)
	}
	if readFAT(t, v.Seed, "vmlab/apt-http.sh") != c.linuxAptHTTPScript("") {
		t.Fatal("apt-http.sh")
	}
	root := t.TempDir()
	writeTest(t, filepath.Join(root, "etc/apt/mirrors/debian.list"), "https://deb.debian.org/debian\n")
	apt := filepath.Join(t.TempDir(), "apt-http.sh")
	writeTest(t, apt, c.linuxAptHTTPScript(root))
	if out, e := exec.Command("/bin/sh", apt).CombinedOutput(); e != nil {
		t.Fatal(string(out), e)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "etc/apt/mirrors/debian.list")); string(b) != "http://deb.debian.org/debian\n" {
		t.Fatalf("%q", b)
	}
	c.Config.GuestProxy, c.Config.GuestProxyAptHTTP = "", false
	archive := readFAT(t, v.Payload, "modules/6.12.0-vmlab.tar")
	tr := tar.NewReader(strings.NewReader(archive))
	names := map[string]string{}
	for {
		h, e := tr.Next()
		if e != nil {
			break
		}
		b, _ := io.ReadAll(tr)
		names[h.Name] = string(b)
	}
	if names["kernel/drivers/misc/panic_open.ko"] != "ko" || names["kernel/net/netfilter/xt_DSCP.ko"] != "upper" || names["kernel/net/netfilter/xt_dscp.ko"] != "lower" || len(names) != 4 {
		t.Fatal("payload module archive", names)
	}
	if v.PayloadManifest == "" || strings.TrimSpace(readFAT(t, v.Payload, "MANIFEST")) != v.PayloadManifest {
		t.Fatal("payload manifest")
	}
	// Seeds are regenerated on every start and removed with the VM.
	if _, e = c.writeSeeds(v); e != nil {
		t.Fatal(e)
	}
	if e = c.destroy(v.Name, false); e == nil {
		t.Fatal("destroyed a non-disposable VM")
	}
	if e = c.destroy(v.Name, true); e != nil || exists(c.seedDir(v.Name)) {
		t.Fatal("seeds remain", e)
	}
}

// seedFreeBSD registers a FreeBSD template and kernel on a QEMU controller.
func seedFreeBSD(t *testing.T, c *Controller, dir string) {
	t.Helper()
	writeTest(t, filepath.Join(dir, "base.raw"), "disk")
	if _, e := c.importTemplate(protocol.Request{Name: "base", Source: filepath.Join(dir, "base.raw")}); e != nil {
		t.Fatal(e)
	}
	writeTest(t, filepath.Join(dir, "symbols/kernel"), "kernel")
	writeTest(t, filepath.Join(dir, "symbols/kernel.debug"), "debug")
	writeTest(t, filepath.Join(dir, "symbols/panic_open.ko"), "module")
	if _, e := c.registerKernel(protocol.Request{
		Name:   "debug",
		Source: filepath.Join(dir, "symbols"),
		Kind:   model.KernelKindBundle,
	}); e != nil {
		t.Fatal(e)
	}
}

func TestFreeBSDGuestOnQEMU(t *testing.T) {
	dir, _, c := qemuController(t, "zfs")
	seedFreeBSD(t, c, dir)
	v, e := c.create(protocol.Request{
		Name:     "bsd",
		Template: "base",
		Kernel:   "debug",
	})
	if e != nil {
		t.Fatal(e)
	}
	if v.Provisioning() != model.ProvisionSeed || v.DumpMethodName() != model.DumpDisk {
		t.Fatalf("%+v", v)
	}
	if v, e = c.writeSeeds(v); e != nil {
		t.Fatal(e)
	}
	if !strings.Contains(readFAT(t, v.Seed, "vmlab/rc.conf"), `dumpdev="/dev/vtbd1"`) {
		t.Fatal("FreeBSD rc.conf block")
	}
	if readFAT(t, v.Payload, "boot/kernel/kernel") != "kernel" || readFAT(t, v.Payload, "boot/kernel/panic_open.ko") != "module" {
		t.Fatal("FreeBSD payload")
	}
	// Every guest reboot ends QEMU; the supervisor restarts it once, and only
	// when the guest marked the reboot on its dump disk.
	args := qemuArgs(t, c, v)
	if argAfter(args, "-action", "reboot=") != "reboot=shutdown,shutdown=poweroff" || slices.Contains(args, "-kernel") || slices.Contains(args, "pvpanic") {
		t.Fatal(args)
	}
	flags := c.engineFor(v).supervisorFlags(v)
	if i := slices.Index(flags, "--reboot-disk"); !slices.Contains(flags, "--reboots") || i < 0 || flags[i+1] != v.DumpDevice {
		t.Fatal(flags)
	}
}

// dumpImage writes a FreeBSD kernel dump at the end of a raw dump disk.
func dumpImage(t *testing.T, path string, data []byte) {
	t.Helper()
	info, e := os.Stat(path)
	if e != nil {
		t.Fatal(e)
	}
	size := info.Size()
	h := make([]byte, kerneldump.HeaderSize)
	copy(h, kerneldump.MagicDump)
	copy(h[20:], "amd64")
	binary.BigEndian.PutUint32(h[32:], kerneldump.Version)
	binary.BigEndian.PutUint64(h[40:], uint64(len(data)))  // dumplength
	binary.BigEndian.PutUint32(h[60:], 512)                // blocksize
	binary.BigEndian.PutUint64(h[496:], uint64(len(data))) // dumpextent
	binary.BigEndian.PutUint32(h[508:], kerneldump.Parity(h))
	f, e := os.OpenFile(path, os.O_WRONLY, 0)
	if e != nil {
		t.Fatal(e)
	}
	defer func() { _ = f.Close() }()
	trailer := size - 512
	leader := trailer - int64(len(data)) - 512
	for off, b := range map[int64][]byte{leader: h, leader + 512: data, trailer: h} {
		if _, e = f.WriteAt(b, off); e != nil {
			t.Fatal(e)
		}
	}
}

func TestFreeBSDDumpCollectedWithoutSavecore(t *testing.T) {
	dir, _, c := qemuController(t, "file")
	c.Config.DumpSize = "1M"
	seedFreeBSD(t, c, dir)
	v, e := c.create(protocol.Request{
		Name:       "bsd",
		Template:   "base",
		Kernel:     "debug",
		Disposable: true,
	})
	if e != nil {
		t.Fatal(e)
	}
	core := bytes.Repeat([]byte("minidump"), 1000)
	dumpImage(t, v.DumpDevice, core)
	c.Clock = fakeClock{}
	// Only the artifact chmod reaches the runner; extraction is in-process.
	c.Config.DryRun = false
	var records []runner.Command
	c.Runner = functionRunner(func(_ context.Context, p string, args []string, _ []byte) (runner.Output, error) {
		records = append(records, runner.Command{Program: p, Args: args})
		return runner.Output{}, nil
	})
	c.Processes = &fakeProcesses{}
	out, e := c.collect(v.Name)
	if e != nil {
		t.Fatal(e)
	}
	got, e := os.ReadFile(filepath.Join(out, "vmcore.0"))
	if e != nil || !bytes.Equal(got, core) {
		t.Fatal("extracted core", e)
	}
	if !exists(filepath.Join(out, "raw/dump.raw")) {
		t.Fatal("raw dump copy missing")
	}
	if _, _, e = kerneldump.Extract(v.DumpDevice, t.TempDir()); e != kerneldump.ErrNoDump {
		t.Fatal("dump not cleared", e)
	}
	for _, cmd := range records {
		if cmd.Program == savecore || cmd.Program == mdconfig {
			t.Fatal("ran a FreeBSD tool on a Linux host:", cmd.Program)
		}
	}
	// Without kgdb on the host, analysis explains where the run is.
	c.Config.KGDB = filepath.Join(dir, "missing-kgdb")
	if _, e = c.analyze(v.Name, nil); e == nil || !strings.Contains(e.Error(), "offline analysis") {
		t.Fatal(e)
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
	out, e := c.collect("panicky")
	if e != nil {
		t.Fatal(e)
	}
	v, e := c.load("panicky")
	if e != nil || v.Phase != model.Collected {
		t.Fatal(v.Phase, e)
	}
	var record collectionRecord
	if e = store.Read(filepath.Join(out, "collection.json"), &record); e != nil || record.Method != model.DumpGuestMemory || !record.Verified {
		t.Fatalf("%+v %v", record, e)
	}
	crash := filepath.Join(dir, "crash")
	writeTest(t, crash, "")
	c.Config.Crash = crash
	r := &failingRunner{}
	c.Runner = r
	report, e := c.analyze("panicky", nil)
	if e != nil || filepath.Base(report) != "crash.txt" {
		t.Fatal(report, e)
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
	if e = store.Read(filepath.Join(out, "analysis.json"), &analysis); e != nil || analysis.Analyzer != "crash" || analysis.Conclusive {
		t.Fatalf("%+v %v", analysis, e)
	}
}

func TestCrashCommandsLoadModules(t *testing.T) {
	s, e := crashCommands([]model.AnalysisModule{{Module: "/run/modules/x/panic-open.ko"}}, "")
	if e != nil || !strings.Contains(s, "mod -s panic_open /run/modules/x/panic-open.ko\n") || !strings.HasSuffix(s, "exit\n") {
		t.Fatal(s, e)
	}
	if s, e = crashCommands(nil, "/state/lib/modules/6.12"); e != nil || !strings.Contains(s, "mod -S /state/lib/modules/6.12\n") {
		t.Fatal(s, e)
	}
	if _, e = crashCommands([]model.AnalysisModule{{Module: "/x;y.ko"}}, ""); e == nil {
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
			v, e := c.create(protocol.Request{
				Name:       "case",
				Template:   "debian",
				Kernel:     "linux-debug",
				Disposable: true,
			})
			if e != nil {
				t.Fatal(e)
			}
			c.Config.DryRun = false
			h := &ipHost{}
			if scenario.tap != nil {
				h.links = append(h.links, *scenario.tap)
			}
			c.Runner = h
			created, e := c.platform.network(v)
			if (e == nil) != scenario.owned {
				t.Fatal(e)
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
			if e = c.platform.releaseTap(v); e != nil {
				t.Fatal(e)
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
	got, e := c.platform.attachedImages("/s/vms/b/disk.raw")
	if e != nil || !slices.Equal(got, []string{"loop4"}) {
		t.Fatal(got, e)
	}
	m, e := c.platform.mounts()
	if e != nil || m[0] != (mountEntry{"loop3p1", "/run/vmlab/vms/a/mount"}) {
		t.Fatal(m, e)
	}
	if d, e := c.platform.attachImage("/s/x.raw", true); e != nil || d != "/dev/loop7" {
		t.Fatal(d, e)
	}
}

func TestProcIdentity(t *testing.T) {
	root := t.TempDir()
	pid := uint32(os.Getpid())
	self, e := os.Executable()
	if e != nil {
		t.Fatal(e)
	}
	dir := filepath.Join(root, fmt.Sprint(pid))
	writeTest(t, filepath.Join(dir, "cmdline"), "/usr/local/libexec/vmlab-supervise\x00--status\x00/run/vm/exit.json\x00")
	if e = os.Symlink(self, filepath.Join(dir, "exe")); e != nil {
		t.Fatal(e)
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
	s, e := qemuStats("vm", raw, time.Unix(10, 0))
	if e != nil || len(s.VCPUs) != 1 || len(s.VCPUs[0].Counters) != 1 || s.VCPUs[0].Counters[0].Description != "kvm:exits" || s.VCPUs[0].Counters[0].Value != 42 {
		t.Fatalf("%+v %v", s, e)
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
	if e := json.Unmarshal(response.Data, &d); e != nil {
		t.Fatal(e)
	}
	if d.Capabilities.Hypervisor != config.QEMU || !slices.Contains(d.Capabilities.DumpMethods, model.DumpGuestMemory) || len(d.Checks) == 0 {
		t.Fatalf("%+v", d)
	}
}

func TestVFIOBinding(t *testing.T) {
	sysfs := t.TempDir()
	for dev, driver := range map[string]string{"0000:03:00.0": "vfio-pci", "0000:04:00.0": "igb"} {
		if e := os.MkdirAll(filepath.Join(sysfs, dev), 0700); e != nil {
			t.Fatal(e)
		}
		if e := os.Symlink("../../../bus/pci/drivers/"+driver, filepath.Join(sysfs, dev, "driver")); e != nil {
			t.Fatal(e)
		}
	}
	if !vfioCheck(sysfs, "0000:03:00.0").OK || vfioCheck(sysfs, "0000:04:00.0").OK || vfioCheck(sysfs, "0000:05:00.0").OK {
		t.Fatal("vfio binding checks")
	}
	_, _, c := qemuController(t, "zfs")
	c.Config.AllowedPassthrough = []string{"0000:03:00.0"}
	if e := c.validateDevices([]string{"0/1/0"}, false, nil); e == nil {
		t.Fatal("accepted a bhyve selector on QEMU")
	}
	if e := c.validateDevices([]string{"0000:03:00.0"}, false, nil); e != nil {
		t.Fatal(e)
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
	if e := copyKdump(mount, filepath.Join(dest, "kdump"), 0, 1<<30); e != nil {
		t.Fatal(e)
	}
	core, e := linuxCore(dest)
	if e != nil || filepath.Base(core) != "dump.202611172131.kdump" {
		t.Fatal(core, e)
	}
	if e = verifyLinuxCore(dest); e != nil {
		t.Fatal(e)
	}
	if b, _ := os.ReadFile(core); string(b) != "KDUMP   body" {
		t.Fatalf("%q", b)
	}
}

func TestLinuxGuestScriptOnBhyve(t *testing.T) {
	v := model.VM{
		Name:           "case",
		GuestOSName:    model.Linux,
		HypervisorName: config.Bhyve,
		KernelArgs:     "oops=panic",
		DumpDevice:     "/dev/zvol/tank/vmlab/vms/case/dump",
		DumpMethod:     model.DumpKdump,
		Payload:        "/p",
	}
	script := linuxGuestScript(v, model.Kernel{Release: "6.12.117+deb13-amd64"}, "")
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
	if out, e := exec.Command("/bin/sh", "-n", path).CombinedOutput(); e != nil {
		t.Fatalf("shell syntax: %v %s", e, out)
	}
	if flags := rebootFlags(nil, v); !slices.Equal(flags, []string{"--reboots", "1", "--reboot-disk", v.DumpDevice}) {
		t.Fatal(flags)
	}
	v.HypervisorName = config.QEMU
	if flags := rebootFlags(nil, v); flags != nil {
		t.Fatal("QEMU boots Linux kernels directly and needs no reboot", flags)
	}
}
