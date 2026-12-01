package controller

import (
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
	c.Config.ARM64QEMUBinary = config.EmulatorPrograms[0]
	c.Config.ARM64Firmware = filepath.Join(dir, "arm64-code.fd")
	c.Config.ARM64FirmwareVars = filepath.Join(dir, "arm64-vars.fd")
	writeTest(t, c.Config.ARM64Firmware, "arm64 code")
	writeTest(t, c.Config.ARM64FirmwareVars, "arm64 vars")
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
	if _, e := c.importTemplate(protocol.Request{
		Name:   "arm",
		Source: filepath.Join(dir, "base.raw"),
		Arch:   model.ARM64,
	}); e != nil {
		t.Fatal(e)
	}
	if s, e := registerKernel(c, t, dir, "arm-debug", machineARM64, machineARM64, machineARM64); e != nil || s.Arch() != model.ARM64 {
		t.Fatal(s.Arch(), e)
	}
}

func TestSymbolArchitectureComesFromKernel(t *testing.T) {
	dir, _, c := testController(t)
	if s, e := registerKernel(c, t, dir, "amd", machineAMD64, machineAMD64); e != nil || s.Arch() != model.AMD64 || s.ArchName != "" {
		t.Fatal(s, e)
	}
	if s, e := registerKernel(c, t, dir, "arm", machineARM64, machineARM64); e != nil || s.ArchName != model.ARM64 {
		t.Fatal(s, e)
	}
	if s, e := registerKernel(c, t, dir, "i386", machineI386, machineI386); e != nil || s.ArchName != model.I386 {
		t.Fatal(s, e)
	}
	if _, e := registerKernel(c, t, dir, "mixed", machineARM64, machineARM64, machineAMD64); e == nil || !strings.Contains(e.Error(), "other files are for") {
		t.Fatal(e)
	}
	if exists(c.kernelPath("mixed")) {
		t.Fatal("kept a refused kernel")
	}
}

func TestTemplateArchitecture(t *testing.T) {
	dir, _, c := testController(t)
	writeTest(t, filepath.Join(dir, "x.raw"), "disk")
	for arch, want := range map[string]string{"sparc": "unsupported architecture"} {
		if _, e := c.importTemplate(protocol.Request{
			Name:   "x",
			Source: filepath.Join(dir, "x.raw"),
			Arch:   arch,
		}); e == nil || !strings.Contains(e.Error(), want) {
			t.Fatal(arch, e)
		}
	}
	if _, e := c.importTemplate(protocol.Request{
		Name:       "x",
		Source:     filepath.Join(dir, "x.raw"),
		GuestOS:    model.Linux,
		Arch:       model.ARM64,
		RootDevice: "/dev/vda1",
	}); e == nil || !strings.Contains(e.Error(), "must be FreeBSD") {
		t.Fatal(e)
	}
	if _, e := c.importTemplate(protocol.Request{
		Name:       "x",
		Source:     filepath.Join(dir, "x.raw"),
		GuestOS:    model.Linux,
		Arch:       model.I386,
		RootDevice: "/dev/vda1",
	}); e == nil || !strings.Contains(e.Error(), "must be FreeBSD") {
		t.Fatal(e)
	}
	if v, e := c.importTemplate(protocol.Request{
		Name:   "x86",
		Source: filepath.Join(dir, "x.raw"),
		Arch:   model.I386,
	}); e != nil || v.ArchName != model.I386 {
		t.Fatal(v, e)
	}
	if v, e := c.importTemplate(protocol.Request{
		Name:   "x",
		Source: filepath.Join(dir, "x.raw"),
		Arch:   model.AMD64,
	}); e != nil || v.ArchName != "" {
		t.Fatal(v, e)
	}
}

func TestEmulationNeedsAdministrator(t *testing.T) {
	dir, _, c := testController(t)
	seedARM64(t, c, dir)
	_, e := c.create(protocol.Request{
		Name:     "arm",
		Template: "arm",
		Kernel:   "arm-debug",
	})
	if e == nil || !strings.Contains(e.Error(), "allow_emulation") {
		t.Fatal(e)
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
	arm, e := c.create(protocol.Request{
		Name:       "arm",
		Template:   "arm",
		Kernel:     "arm-debug",
		Disposable: true,
	})
	if e != nil {
		t.Fatal(e)
	}
	if native.Hypervisor() != config.Bhyve || native.Emulated || native.Arch() != model.AMD64 {
		t.Fatalf("%+v", native)
	}
	if arm.Hypervisor() != config.QEMU || !arm.Emulated || arm.Arch() != model.ARM64 || arm.Provisioning() != model.ProvisionMount || arm.DumpMethodName() != model.DumpDisk {
		t.Fatalf("%+v", arm)
	}
	programs := []string{}
	for _, name := range []string{"native", "arm"} {
		if _, e = c.start(name); e != nil {
			t.Fatal(name, e)
		}
		args := supervisorArgs(t, r, c)
		programs = append(programs, args[slices.Index(args, "--")+1])
	}
	if !slices.Equal(programs, []string{bhyve, config.EmulatorPrograms[0]}) {
		t.Fatal(programs)
	}
	args := strings.Join(supervisorArgs(t, r, c), " ")
	if strings.Contains(args, "-sandbox") || strings.Contains(args, "kvm") || !strings.Contains(args, "-machine virt,gic-version=3 -accel tcg,thread=multi -cpu cortex-a72") || !strings.Contains(args, "file="+c.Config.ARM64Firmware) {
		t.Fatal(args)
	}
	if b, e := os.ReadFile(filepath.Join(c.Config.StateRoot, "nvram", "arm.fd")); e != nil || string(b) != "arm64 vars" {
		t.Fatal(string(b), e)
	}
	// Both are listed, and turning emulation off stops a later start only.
	if vms, e := c.list(); e != nil || len(vms) != 2 {
		t.Fatal(vms, e)
	}
	if _, e = c.stop("arm", true); e != nil {
		t.Fatal(e)
	}
	c.Config.AllowEmulation = false
	if _, e = c.start("arm"); e == nil || !strings.Contains(e.Error(), "allow_emulation") {
		t.Fatal(e)
	}
	if e = c.destroy("arm", false); e != nil {
		t.Fatal(e)
	}
}

func TestEmulatedVMsRefuseFeatures(t *testing.T) {
	dir, _, c := emulatedController(t)
	seedARM64(t, c, dir)
	c.Config.AllowedPassthrough = []string{"1/0/0"}
	for want, r := range map[string]protocol.Request{
		"--share-9p":    {Share9P: true},
		"--passthrough": {Passthrough: []string{"1/0/0"}},
		"TPM":           {TPM: model.TPMSwtpm},
		"dump method":   {DumpMethod: model.DumpGuestMemory},
	} {
		r.Name, r.Template, r.Kernel = "arm", "arm", "arm-debug"
		if _, e := c.create(r); e == nil || !strings.Contains(e.Error(), want) {
			t.Fatal(want, e)
		}
	}
	for _, r := range []protocol.Request{{Template: "arm", Kernel: "debug"}, {Template: "base", Kernel: "arm-debug"}} {
		r.Name = "mixed"
		if _, e := c.create(r); e == nil || !strings.Contains(e.Error(), "but kernel") {
			t.Fatal(e)
		}
	}
	v, e := c.create(protocol.Request{
		Name:       "arm",
		Template:   "arm",
		Kernel:     "arm-debug",
		Disposable: true,
	})
	if e != nil {
		t.Fatal(e)
	}
	if _, e = c.start("arm"); e != nil {
		t.Fatal(e)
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
		"share":    func(v *model.VM) { v.Share9P = true },
		"tpm":      func(v *model.VM) { v.TPM = model.TPMSwtpm },
		"bhyve":    func(v *model.VM) { v.HypervisorName = config.Bhyve },
		"arch":     func(v *model.VM) { v.ArchName = "i386" },
		"linux":    func(v *model.VM) { v.GuestOSName = model.Linux; v.DumpMethod = model.DumpKdump },
		"hardware": func(v *model.VM) { v.Emulated = false },
	} {
		changed := v
		change(&changed)
		if e = store.Write(c.path("vms", "arm"), changed); e != nil {
			t.Fatal(e)
		}
		if _, e = c.load("arm"); e == nil {
			t.Error("loaded a changed record:", name)
		}
	}
}

func TestRunnableExplainsForeignVMs(t *testing.T) {
	_, _, c := testController(t)
	for want, v := range map[string]model.VM{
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
		if e := c.runnable(v); e == nil || !strings.Contains(e.Error(), want) {
			t.Fatal(want, e)
		}
	}
	_, _, q := qemuController(t, "zfs")
	if e := q.runnable(model.VM{Name: "x", HypervisorName: config.Bhyve}); e == nil || !strings.Contains(e.Error(), "created for bhyve; this host runs qemu") {
		t.Fatal(e)
	}
	q.Config.AllowEmulation = true
	if e := q.runnable(model.VM{
		Name:           "x",
		HypervisorName: config.QEMU,
		ArchName:       model.ARM64,
		Emulated:       true,
	}); e == nil || !strings.Contains(e.Error(), "needs a FreeBSD host") {
		t.Fatal(e)
	}
	c.hostArch = model.ARM64
	if e := c.runnable(model.VM{Name: "x"}); e == nil || !strings.Contains(e.Error(), "can't be emulated") {
		t.Fatal(e)
	}
	if e := c.runnable(model.VM{Name: "x", ArchName: model.ARM64}); e == nil || !strings.Contains(e.Error(), "not supported yet") {
		t.Fatal(e)
	}
}

func TestStopWaitsLongerForEmulatedVMs(t *testing.T) {
	if stopSeconds(model.VM{}) != 10 || stopSeconds(model.VM{Emulated: true}) != 30 {
		t.Fatal(stopSeconds(model.VM{}), stopSeconds(model.VM{Emulated: true}))
	}
}
