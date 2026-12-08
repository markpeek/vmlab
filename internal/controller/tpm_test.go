package controller

import (
	"context"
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

func supervisorArgs(t *testing.T, r *runner.Real, c *Controller) []string {
	t.Helper()
	for _, record := range slices.Backward(r.Records()) {
		if record.Program == c.helper(supervisorProgram) {
			return record.Args
		}
	}
	t.Fatal("supervisor not started")
	return nil
}

func TestTPMIsChosenAtCreateWithTemplateDefault(t *testing.T) {
	dir, _, c := testController(t)
	seed(t, c, dir)
	writeTest(t, filepath.Join(dir, "tpm.raw"), "disk")
	if _, err := c.importTemplate(protocol.Request{
		Name:   "tpm-base",
		Source: filepath.Join(dir, "tpm.raw"),
		TPM:    model.TPMSwtpm,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.importTemplate(protocol.Request{
		Name:   "bad",
		Source: filepath.Join(dir, "tpm.raw"),
		TPM:    "passthru",
	}); err == nil {
		t.Fatal("accepted a passthrough TPM")
	}
	for _, tc := range []struct {
		name, template, tpm, want string
	}{
		{"plain", "base", "", ""},
		{"asked", "base", "swtpm", "swtpm"},
		{"inherited", "tpm-base", "", "swtpm"},
		{"declined", "tpm-base", "none", ""},
	} {
		vm, err := c.create(protocol.Request{
			Name:       tc.name,
			Template:   tc.template,
			Kernel:     "debug",
			Disposable: true,
			TPM:        tc.tpm,
		})
		if err != nil || vm.TPM != tc.want {
			t.Fatal(tc, vm.TPM, err)
		}
	}
	if _, err := c.create(protocol.Request{
		Name:     "bad",
		Template: "base",
		Kernel:   "debug",
		TPM:      "passthru",
	}); err == nil || !strings.Contains(err.Error(), "swtpm or none") {
		t.Fatal(err)
	}
	// A stored record can't name another TPM type.
	var vm model.VM
	if err := store.Read(c.path("vms", "asked"), &vm); err != nil {
		t.Fatal(err)
	}
	vm.TPM = "passthru"
	if err := store.Write(c.path("vms", "asked"), vm); err != nil {
		t.Fatal(err)
	}
	if _, err := c.load("asked"); err == nil {
		t.Fatal("loaded an unknown TPM type")
	}
}

func TestBhyveTPMStartsSwtpmThroughSupervisor(t *testing.T) {
	dir, r, c := testController(t)
	seed(t, c, dir)
	c.Config.Swtpm = config.SwtpmPrograms[0]
	plain := createTest(t, c, "plain", false, true)
	if args := bhyveArgs(c, plain); slices.ContainsFunc(args, func(a string) bool { return strings.HasPrefix(a, "tpm,") }) {
		t.Fatal(args)
	}
	vm, err := c.create(protocol.Request{
		Name:       "tpm",
		Template:   "base",
		Kernel:     "debug",
		Disposable: true,
		TPM:        model.TPMSwtpm,
	})
	if err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(c.runtime("tpm"), "tpm", "swtpm.sock")
	if args := bhyveArgs(c, vm); !slices.Contains(args, "tpm,swtpm,"+socket) || args[len(args)-1] != "tpm" {
		t.Fatal(args)
	}
	if vm, err = c.start("tpm"); err != nil {
		t.Fatal(err)
	}
	args := supervisorArgs(t, r, c)
	state := filepath.Join(c.Config.StateRoot, "tpm", "tpm")
	want := []string{"--tpm-program", config.SwtpmPrograms[0], "--tpm-state", state, "--tpm-socket", socket}
	at := slices.Index(args, "--tpm-program")
	if at < 0 || !slices.Equal(args[at:at+len(want)], want) || slices.Contains(args, "--tpm-control") || slices.Index(args, "--") < at {
		t.Fatal(args)
	}
	for _, d := range []string{state, filepath.Dir(state), filepath.Dir(socket)} {
		if info, err := os.Stat(d); err != nil || info.Mode().Perm() != 0700 {
			t.Fatal(d, info, err)
		}
	}
	if vm.TPMDevice == nil || vm.TPMDevice.StateDir != state || vm.TPMDevice.Socket != socket {
		t.Fatalf("%+v", vm.TPMDevice)
	}
	// The reported device is not stored.
	b, err := os.ReadFile(c.path("vms", "tpm"))
	if err != nil || strings.Contains(string(b), "tpm_device") {
		t.Fatal(string(b), err)
	}
}

func TestQEMUTPMUsesControlChannel(t *testing.T) {
	dir, _, c := qemuController(t, "zfs")
	seedLinux(t, c, dir)
	vm, err := c.create(protocol.Request{
		Name:       "tpm",
		Template:   "debian",
		Kernel:     "linux-debug",
		Disposable: true,
		TPM:        model.TPMSwtpm,
	})
	if err != nil {
		t.Fatal(err)
	}
	args, err := (&qemuEngine{c}).args(vm)
	if err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(c.runtime("tpm"), "tpm", "swtpm.sock")
	joined := strings.Join(args, " ")
	for _, want := range []string{"-chardev socket,id=chrtpm,path=" + socket, "-tpmdev emulator,id=tpm0,chardev=chrtpm", "-device tpm-crb,tpmdev=tpm0"} {
		if !strings.Contains(joined, want) {
			t.Fatal(want, args)
		}
	}
	if flags := c.tpmFlags(vm); !slices.Contains(flags, "--tpm-control") || !slices.Contains(flags, config.SwtpmPrograms[1]) {
		t.Fatal(flags)
	}
}

func TestTPMResetDestroyAndLogs(t *testing.T) {
	dir, _, c := testController(t)
	seed(t, c, dir)
	if _, err := c.create(protocol.Request{
		Name:     "kept",
		Template: "base",
		Kernel:   "debug",
		TPM:      model.TPMSwtpm,
	}); err != nil {
		t.Fatal(err)
	}
	createTest(t, c, "plain", false, true)
	state := c.tpmState("kept")
	writeTest(t, filepath.Join(state, "tpm2-00.permall"), "identity")
	writeTest(t, c.tpmLog("kept"), "swtpm started\n")
	if _, err := c.resetTPM("plain", true); err == nil || !strings.Contains(err.Error(), "no TPM") {
		t.Fatal(err)
	}
	if _, err := c.resetTPM("kept", false); err == nil || !strings.Contains(err.Error(), "--confirm") {
		t.Fatal(err)
	}
	if !exists(filepath.Join(state, "tpm2-00.permall")) {
		t.Fatal("reset without confirmation")
	}
	logs, err := c.logs("kept", 10)
	if err != nil || !slices.Equal(logs["tpm"], []string{"swtpm started"}) {
		t.Fatal(logs, err)
	}
	if _, err = c.resetTPM("kept", true); err != nil || exists(filepath.Join(state, "tpm2-00.permall")) || !exists(state) {
		t.Fatal(err)
	}
	response := c.Handle(context.Background(), protocol.Request{
		Version:   protocol.Version,
		Operation: protocol.VMTPMReset,
		Name:      "kept",
		Confirm:   true,
	})
	if !response.OK {
		t.Fatal(response)
	}
	writeTest(t, filepath.Join(state, "tpm2-00.permall"), "identity")
	if err = c.destroy("kept", true); err != nil || exists(state) {
		t.Fatal(err)
	}
}

func TestHostDoctorRequiresSwtpmOnlyWhenUsed(t *testing.T) {
	dir, _, c := testController(t)
	seed(t, c, dir)
	c.Config.Swtpm = filepath.Join(dir, "missing-swtpm")
	find := func() protocol.DoctorCheck {
		for _, check := range c.doctor() {
			if check.Name == "tpm:swtpm" {
				return check
			}
		}
		t.Fatal("no swtpm check")
		return protocol.DoctorCheck{}
	}
	if check := find(); !check.OK || !strings.Contains(check.Detail, "unavailable") {
		t.Fatal(check)
	}
	if _, err := c.create(protocol.Request{
		Name:       "tpm",
		Template:   "base",
		Kernel:     "debug",
		Disposable: true,
		TPM:        model.TPMSwtpm,
	}); err != nil {
		t.Fatal(err)
	}
	if check := find(); check.OK || !strings.Contains(check.Detail, "needed by VM tpm") {
		t.Fatal(check)
	}
	c.Config.DryRun = false
	if err := c.prepareTPM(model.VM{Name: "tpm", TPM: model.TPMSwtpm}); err == nil || !strings.Contains(err.Error(), "not installed") {
		t.Fatal(err)
	}
}

// tpmProcesses owns the supervisor and swtpm PIDs it is told are running.
type tpmProcesses struct{ running map[uint32]string }

func (p *tpmProcesses) Owned(_ context.Context, pid uint32, program, _ string) bool {
	return p.running[pid] == program
}
func (p *tpmProcesses) Live(pid uint32) bool { return p.running[pid] != "" }
func (p *tpmProcesses) Signal(pid uint32) error {
	delete(p.running, pid)
	return nil
}

func TestStartWaitsForTPM(t *testing.T) {
	dir, _, c := testController(t)
	seed(t, c, dir)
	vm, err := c.create(protocol.Request{
		Name:       "tpm",
		Template:   "base",
		Kernel:     "debug",
		Disposable: true,
		TPM:        model.TPMSwtpm,
	})
	if err != nil {
		t.Fatal(err)
	}
	c.Config.DryRun = false
	c.Clock = fakeClock{}
	p := &tpmProcesses{running: map[uint32]string{42: c.helper(supervisorProgram)}}
	c.Processes = p
	// Supervisor running, swtpm not ready: not failed, so nothing is undone.
	if failed, err := c.waitTPM(vm, 42); failed || err == nil || !strings.Contains(err.Error(), "did not become ready") {
		t.Fatal(failed, err)
	}
	writeTest(t, c.tpmOptions(vm).PIDFile, "43\n")
	writeTest(t, c.tpmSocket("tpm"), "")
	p.running[43] = c.Config.Swtpm
	if failed, err := c.waitTPM(vm, 42); failed || err != nil {
		t.Fatal(failed, err)
	}
	if d := c.tpmDevice(vm); d.PID == nil || *d.PID != 43 {
		t.Fatalf("%+v", d)
	}
	// The supervisor gave up: the error carries swtpm's log.
	p.running = map[uint32]string{}
	writeTest(t, c.tpmLog("tpm"), "cannot open state\n")
	if failed, err := c.waitTPM(vm, 42); !failed || err == nil || !strings.Contains(err.Error(), "cannot open state") {
		t.Fatal(failed, err)
	}
	if failed, err := c.waitTPM(model.VM{Name: "plain"}, 42); failed || err != nil {
		t.Fatal(failed, err)
	}
}

func TestDoctorCapabilitiesListTPMAsArray(t *testing.T) {
	dir, _, c := testController(t)
	for swtpm, want := range map[string]string{filepath.Join(dir, "missing"): `"tpm":[]`, c.Config.Firmware: `"tpm":["swtpm"]`} {
		c.Config.Swtpm = swtpm
		response := c.Handle(context.Background(), protocol.Request{Version: protocol.Version, Operation: protocol.HostDoctor})
		if !strings.Contains(string(response.Data), want) {
			t.Fatal(want, string(response.Data))
		}
	}
}
