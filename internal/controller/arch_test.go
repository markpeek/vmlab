package controller

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"vmlab/internal/config"
	"vmlab/internal/model"
	"vmlab/internal/protocol"
	"vmlab/internal/runner"
	"vmlab/internal/store"
)

// elfHeader is the start of a little-endian 64-bit ELF file.
func elfHeader(machine byte) string {
	return "\x7fELF\x02\x01\x01" + strings.Repeat("\x00", 9) + "\x02\x00" + string([]byte{machine, 0}) + "rest"
}

const (
	machineI386  = 3
	machineAMD64 = 62
	machineARM64 = 183
)

// emulatedController is a FreeBSD/amd64 host that allows emulation.
func emulatedController(t *testing.T) (string, *runner.Real, *Controller) {
	t.Helper()
	dir, r, c := testController(t)
	c.Config.AllowEmulation = true
	c.Config.ARM64QEMUBinary = config.EmulatorPrograms[model.ARM64][0]
	c.Config.ARM64Firmware = filepath.Join(dir, "arm64-code.fd")
	c.Config.ARM64FirmwareVars = filepath.Join(dir, "arm64-vars.fd")
	c.Config.AMD64QEMUBinary = config.EmulatorPrograms[model.AMD64][0]
	c.Config.AMD64Firmware = filepath.Join(dir, "amd64-code.fd")
	c.Config.AMD64FirmwareVars = filepath.Join(dir, "amd64-vars.fd")
	writeTest(t, c.Config.ARM64Firmware, "arm64 code")
	writeTest(t, c.Config.ARM64FirmwareVars, "arm64 vars")
	writeTest(t, c.Config.AMD64Firmware, "amd64 code")
	writeTest(t, c.Config.AMD64FirmwareVars, "amd64 vars")
	return dir, r, c
}

func registerKernel(c *Controller, t *testing.T, dir, name string, machines ...byte) (model.Kernel, error) {
	t.Helper()
	for i, file := range []string{"kernel", "kernel.debug", "if_test.ko"} {
		if i < len(machines) {
			writeTest(t, filepath.Join(dir, name, file), elfHeader(machines[i]))
		}
	}
	return c.registerKernel(protocol.Request{
		Name:   name,
		Source: filepath.Join(dir, name),
		Kind:   model.KernelKindBundle,
	})
}

func seedARM64(t *testing.T, c *Controller, dir string) {
	t.Helper()
	seed(t, c, dir)
	if _, err := c.importTemplate(protocol.Request{
		Name:   "arm",
		Source: filepath.Join(dir, "base.raw"),
		Arch:   model.ARM64,
	}); err != nil {
		t.Fatal(err)
	}
	if s, err := registerKernel(c, t, dir, "arm-debug", machineARM64, machineARM64, machineARM64); err != nil || s.Arch() != model.ARM64 {
		t.Fatal(s.Arch(), err)
	}
}

func TestSymbolArchitectureComesFromKernel(t *testing.T) {
	dir, _, c := testController(t)
	if s, err := registerKernel(c, t, dir, "amd", machineAMD64, machineAMD64); err != nil || s.Arch() != model.AMD64 || s.ArchName != "" {
		t.Fatal(s, err)
	}
	if s, err := registerKernel(c, t, dir, "arm", machineARM64, machineARM64); err != nil || s.ArchName != model.ARM64 {
		t.Fatal(s, err)
	}
	if s, err := registerKernel(c, t, dir, "i386", machineI386, machineI386); err != nil || s.ArchName != model.I386 {
		t.Fatal(s, err)
	}
	if _, err := registerKernel(c, t, dir, "mixed", machineARM64, machineARM64, machineAMD64); err == nil || !strings.Contains(err.Error(), "other files are for") {
		t.Fatal(err)
	}
	if exists(c.kernelPath("mixed")) {
		t.Fatal("kept a refused kernel")
	}
}

func TestTemplateArchitecture(t *testing.T) {
	dir, _, c := testController(t)
	writeTest(t, filepath.Join(dir, "x.raw"), "disk")
	for arch, want := range map[string]string{"sparc": "unsupported architecture"} {
		if _, err := c.importTemplate(protocol.Request{
			Name:   "x",
			Source: filepath.Join(dir, "x.raw"),
			Arch:   arch,
		}); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatal(arch, err)
		}
	}
	if _, err := c.importTemplate(protocol.Request{
		Name:       "x",
		Source:     filepath.Join(dir, "x.raw"),
		GuestOS:    model.Linux,
		Arch:       model.ARM64,
		RootDevice: "/dev/vda1",
	}); err == nil || !strings.Contains(err.Error(), "must be FreeBSD") {
		t.Fatal(err)
	}
	if _, err := c.importTemplate(protocol.Request{
		Name:       "x",
		Source:     filepath.Join(dir, "x.raw"),
		GuestOS:    model.Linux,
		Arch:       model.I386,
		RootDevice: "/dev/vda1",
	}); err == nil || !strings.Contains(err.Error(), "must be FreeBSD") {
		t.Fatal(err)
	}
	if v, err := c.importTemplate(protocol.Request{
		Name:   "x86",
		Source: filepath.Join(dir, "x.raw"),
		Arch:   model.I386,
	}); err != nil || v.ArchName != model.I386 {
		t.Fatal(v, err)
	}
	if v, err := c.importTemplate(protocol.Request{
		Name:   "x",
		Source: filepath.Join(dir, "x.raw"),
		Arch:   model.AMD64,
	}); err != nil || v.ArchName != "" {
		t.Fatal(v, err)
	}
}

func TestEmulationNeedsAdministrator(t *testing.T) {
	dir, _, c := testController(t)
	seedARM64(t, c, dir)
	_, err := c.create(protocol.Request{
		Name:     "arm",
		Template: "arm",
		Kernel:   "arm-debug",
	})
	if err == nil || !strings.Contains(err.Error(), "allow_emulation") {
		t.Fatal(err)
	}
	if got := c.capabilities().Architectures; len(got) != 2 || got[model.AMD64] != "hardware" || got[model.I386] != "hardware" {
		t.Fatal(got)
	}
	c.Config.AllowEmulation = true
	if got := c.capabilities().Architectures; got[model.ARM64] != "emulated" {
		t.Fatal(got)
	}
}

func TestBhyveAndEmulatedVMsShareAHost(t *testing.T) {
	dir, r, c := emulatedController(t)
	seedARM64(t, c, dir)
	native := createTest(t, c, "native", false, true)
	arm, err := c.create(protocol.Request{
		Name:       "arm",
		Template:   "arm",
		Kernel:     "arm-debug",
		Disposable: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if native.Hypervisor() != config.Bhyve || native.Emulated || native.Arch() != model.AMD64 {
		t.Fatalf("%+v", native)
	}
	if arm.Hypervisor() != config.QEMU || !arm.Emulated || arm.Arch() != model.ARM64 || arm.Provisioning() != model.ProvisionMount || arm.DumpMethodName() != model.DumpDisk {
		t.Fatalf("%+v", arm)
	}
	programs := []string{}
	for _, name := range []string{"native", "arm"} {
		if _, err = c.start(name); err != nil {
			t.Fatal(name, err)
		}
		args := supervisorArgs(t, r, c)
		programs = append(programs, args[slices.Index(args, "--")+1])
	}
	if !slices.Equal(programs, []string{bhyve, config.EmulatorPrograms[model.ARM64][0]}) {
		t.Fatal(programs)
	}
	args := strings.Join(supervisorArgs(t, r, c), " ")
	if strings.Contains(args, "-sandbox") || strings.Contains(args, "kvm") || !strings.Contains(args, "-machine virt,gic-version=3 -accel tcg,thread=multi -cpu cortex-a72") || !strings.Contains(args, "file="+c.Config.ARM64Firmware) {
		t.Fatal(args)
	}
	if b, err := os.ReadFile(filepath.Join(c.Config.StateRoot, "nvram", "arm.fd")); err != nil || string(b) != "arm64 vars" {
		t.Fatal(string(b), err)
	}
	// Both are listed, and turning emulation off stops a later start only.
	if vms, err := c.list(); err != nil || len(vms) != 2 {
		t.Fatal(vms, err)
	}
	if _, err = c.stop("arm", true); err != nil {
		t.Fatal(err)
	}
	c.Config.AllowEmulation = false
	if _, err = c.start("arm"); err == nil || !strings.Contains(err.Error(), "allow_emulation") {
		t.Fatal(err)
	}
	if err = c.destroy("arm", false); err != nil {
		t.Fatal(err)
	}
}

func TestEmulatedVMsRefuseFeatures(t *testing.T) {
	dir, _, c := emulatedController(t)
	seedARM64(t, c, dir)
	c.Config.AllowedPassthrough = []string{"1/0/0"}
	for want, r := range map[string]protocol.Request{
		"--passthrough": {Passthrough: []string{"1/0/0"}},
		"TPM":           {TPM: model.TPMSwtpm},
		"dump method":   {DumpMethod: model.DumpGuestMemory},
	} {
		r.Name, r.Template, r.Kernel = "arm", "arm", "arm-debug"
		if _, err := c.create(r); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatal(want, err)
		}
	}
	for _, r := range []protocol.Request{{Template: "arm", Kernel: "debug"}, {Template: "base", Kernel: "arm-debug"}} {
		r.Name = "mixed"
		if _, err := c.create(r); err == nil || !strings.Contains(err.Error(), "but kernel") {
			t.Fatal(err)
		}
	}
	vm, err := c.create(protocol.Request{
		Name:       "arm",
		Template:   "arm",
		Kernel:     "arm-debug",
		Disposable: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = c.start("arm"); err != nil {
		t.Fatal(err)
	}
	response := c.Handle(t.Context(), protocol.Request{
		Version:   protocol.Version,
		Operation: protocol.VMStats,
		Name:      "arm",
	})
	if response.OK || !strings.Contains(response.Message, "emulated") {
		t.Fatal(response)
	}
	// A stored record can't give itself what creation refuses.
	for name, change := range map[string]func(*model.VM){
		"tpm":      func(vm *model.VM) { vm.TPM = model.TPMSwtpm },
		"bhyve":    func(vm *model.VM) { vm.HypervisorName = config.Bhyve },
		"arch":     func(vm *model.VM) { vm.ArchName = "i386" },
		"linux":    func(vm *model.VM) { vm.GuestOSName = model.Linux; vm.DumpMethod = model.DumpKdump },
		"hardware": func(vm *model.VM) { vm.Emulated = false },
	} {
		changed := vm
		change(&changed)
		if err = store.Write(c.path("vms", "arm"), changed); err != nil {
			t.Fatal(err)
		}
		if _, err = c.load("arm"); err == nil {
			t.Error("loaded a changed record:", name)
		}
	}
}

// An amd64 guest runs under emulation only when asked, with the x86
// emulator and firmware, and can have a 9P share served by QEMU.
func TestEmulatedAMD64(t *testing.T) {
	dir, r, c := emulatedController(t)
	seed(t, c, dir)
	request := protocol.Request{
		Name:       "emu",
		Template:   "base",
		Kernel:     "debug",
		Disposable: true,
		Hypervisor: config.QEMU,
		Share9P:    true,
	}
	c.Config.AllowEmulation = false
	if _, err := c.create(request); err == nil || !strings.Contains(err.Error(), "allow_emulation") {
		t.Fatal(err)
	}
	if got := c.capabilities().Hypervisors[model.AMD64]; !maps.Equal(got, map[string]string{config.Bhyve: "hardware"}) {
		t.Fatal(got)
	}
	c.Config.AllowEmulation = true
	want := map[string]map[string]string{
		model.AMD64: {config.Bhyve: "hardware", config.QEMU: "emulated"},
		model.ARM64: {config.QEMU: "emulated"},
		model.I386:  {config.Bhyve: "hardware"},
	}
	if got := c.capabilities(); !maps.EqualFunc(got.Hypervisors, want, maps.Equal) || got.Architectures[model.AMD64] != "hardware" {
		t.Fatal(got.Hypervisors, got.Architectures)
	}
	// bhyve doesn't emulate, and only bhyve and qemu are known.
	for _, tc := range []struct{ arch, hypervisor, err string }{
		{model.ARM64, config.Bhyve, "can't run under bhyve"},
		{model.AMD64, "xen", "unknown hypervisor"},
	} {
		if _, _, err := c.selectEngine(tc.arch, tc.hypervisor); err == nil || !strings.Contains(err.Error(), tc.err) {
			t.Error(tc, err)
		}
	}
	vm, err := c.create(request)
	if err != nil {
		t.Fatal(err)
	}
	if vm.Hypervisor() != config.QEMU || !vm.Emulated || vm.Arch() != model.AMD64 || vm.DumpMethodName() != model.DumpDisk {
		t.Fatalf("%+v", vm)
	}
	if _, err = c.start("emu"); err != nil {
		t.Fatal(err)
	}
	args := strings.Join(supervisorArgs(t, r, c), " ")
	for _, want := range []string{
		"-- " + config.EmulatorPrograms[model.AMD64][0] + " ",
		"-machine q35 -accel tcg,thread=multi -cpu max",
		"file=" + c.Config.AMD64Firmware,
		"security_model=mapped-xattr",
		"virtio-9p-pci,fsdev=labshare,mount_tag=labshare",
	} {
		if !strings.Contains(args, want) {
			t.Errorf("no %q in %s", want, args)
		}
	}
	// The network card keeps its x86 option ROM, which x86 firmware runs.
	if strings.Contains(args, "romfile=") || strings.Contains(args, "kvm") {
		t.Fatal(args)
	}
	if b, err := os.ReadFile(filepath.Join(c.Config.StateRoot, "nvram", "emu.fd")); err != nil || string(b) != "amd64 vars" {
		t.Fatal(string(b), err)
	}
	if _, err = c.stop("emu", true); err != nil {
		t.Fatal(err)
	}
	// emulated_9p = passthrough applies at the next start.
	c.Config.Emulated9P = config.Passthrough
	if _, err = c.start("emu"); err != nil {
		t.Fatal(err)
	}
	if args = strings.Join(supervisorArgs(t, r, c), " "); !strings.Contains(args, "security_model=passthrough") {
		t.Fatal(args)
	}
	c.Config.Emulated9P = config.MappedXattr
	// It stays emulated, so turning emulation off stops its next start.
	if _, err = c.stop("emu", true); err != nil {
		t.Fatal(err)
	}
	c.Config.AllowEmulation = false
	if _, err = c.start("emu"); err == nil || !strings.Contains(err.Error(), "allow_emulation") {
		t.Fatal(err)
	}
	c.Config.AllowEmulation = true
	if err = c.destroy("emu", false); err != nil {
		t.Fatal(err)
	}
	// i386 guests boot with bhyveload and can't be emulated.
	if _, _, err = c.selectEngine(model.I386, config.QEMU); err == nil || !strings.Contains(err.Error(), "can't be emulated") {
		t.Fatal(err)
	}
}

// With emulated_9p = passthrough, host doctor fails a QEMU that still sets
// 9P modes through /proc/self/fd, finding the string even across two of the
// pieces it reads.
func TestPassthroughCheck(t *testing.T) {
	_, _, c := emulatedController(t)
	h := &qemuEngine{c: c}
	c.Config.Emulated9P = config.Passthrough
	dir := t.TempDir()
	fixed, stock := filepath.Join(dir, "fixed"), filepath.Join(dir, "stock")
	// The first piece read ends 3 bytes into the string.
	padding := make([]byte, 1<<20+len(procFDChmod)-3)
	if err := os.WriteFile(fixed, padding, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stock, append(padding, procFDChmod...), 0755); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		binary string
		ok     bool
	}{
		{fixed, true},
		{stock, false},
		{filepath.Join(dir, "missing"), false},
	} {
		c.Config.AMD64QEMUBinary, c.Config.ARM64QEMUBinary = tc.binary, fixed
		if check := h.passthroughCheck(); check.OK != tc.ok || check.Name != "emulation:9p" {
			t.Errorf("%s: %+v", tc.binary, check)
		}
	}
	var names []string
	for _, check := range h.emulationDoctor() {
		names = append(names, check.Name)
	}
	if !slices.Contains(names, "emulation:9p") {
		t.Fatal(names)
	}
	c.Config.Emulated9P = config.MappedXattr
	for _, check := range h.emulationDoctor() {
		if check.Name == "emulation:9p" {
			t.Fatal("checked QEMU for mapped-xattr")
		}
	}
}

func TestRunnableExplainsForeignVMs(t *testing.T) {
	_, _, c := testController(t)
	for want, vm := range map[string]model.VM{
		"created for qemu; this host runs bhyve": {
			Name:           "x",
			HypervisorName: config.QEMU,
			ProvisionMode:  model.ProvisionSeed,
		},
		"allow_emulation": {
			Name:           "x",
			HypervisorName: config.QEMU,
			ArchName:       model.ARM64,
			Emulated:       true,
		},
	} {
		if err := c.runnable(vm); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatal(want, err)
		}
	}
	_, _, c2 := qemuController(t, "zfs")
	if err := c2.runnable(model.VM{Name: "x", HypervisorName: config.Bhyve}); err == nil || !strings.Contains(err.Error(), "created for bhyve; this host runs qemu") {
		t.Fatal(err)
	}
	c2.Config.AllowEmulation = true
	if err := c2.runnable(model.VM{
		Name:           "x",
		HypervisorName: config.QEMU,
		ArchName:       model.ARM64,
		Emulated:       true,
	}); err == nil || !strings.Contains(err.Error(), "needs a FreeBSD host") {
		t.Fatal(err)
	}
	c.hostArch = model.ARM64
	if err := c.runnable(model.VM{Name: "x", ArchName: model.I386}); err == nil || !strings.Contains(err.Error(), "or be emulated") {
		t.Fatal(err)
	}
	if err := c.runnable(model.VM{Name: "x"}); err == nil || !strings.Contains(err.Error(), "can't run under bhyve on this arm64 host; use qemu") {
		t.Fatal(err)
	}
	if err := c.runnable(model.VM{Name: "x", ArchName: model.ARM64}); err == nil || !strings.Contains(err.Error(), "not supported yet") {
		t.Fatal(err)
	}
}

func TestStopWaitsLongerForEmulatedVMs(t *testing.T) {
	if stopSeconds(model.VM{}) != 10 || stopSeconds(model.VM{Emulated: true}) != 30 {
		t.Fatal(stopSeconds(model.VM{}), stopSeconds(model.VM{Emulated: true}))
	}
}
