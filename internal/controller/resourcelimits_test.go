package controller

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"vmlab/internal/config"
	"vmlab/internal/model"
	"vmlab/internal/protocol"
)

func request(op protocol.Operation, name string) protocol.Request {
	return protocol.Request{
		Version:   protocol.Version,
		Operation: op,
		Name:      name,
	}
}

func TestCreateEnforcesLimits(t *testing.T) {
	dir, _, c := testController(t)
	seed(t, c, dir)
	c.Config.MaxCPUs, c.Config.MaxMemory = 4, "8G"
	c.VMMMaxCPUs = func() (uint16, bool) { return 3, true }
	create := func(name string, cpus uint16, memory string) protocol.Response {
		r := request(protocol.VMCreate, name)
		r.Template, r.Kernel, r.Disposable, r.CPUs, r.Memory = "base", "debug", true, &cpus, &memory
		return c.Handle(context.Background(), r)
	}
	for _, bad := range []struct {
		cpus   uint16
		memory string
		want   string
	}{
		{5, "2G", "max_cpus 4"},
		{4, "2G", "hw.vmm.maxcpu 3"},
		{2, "9G", "max_memory 8G"},
		{2, "8193M", "max_memory 8G"},
		// 64K by vmlab's count would be 64G to bhyve and QEMU.
		{2, "65536", "needs a unit"},
	} {
		if r := create("too-big", bad.cpus, bad.memory); r.OK || !strings.Contains(r.Message, bad.want) {
			t.Errorf("%d CPUs, %s: got %q, want %q", bad.cpus, bad.memory, r.Message, bad.want)
		}
	}
	if r := create("fits", 3, "8G"); !r.OK {
		t.Fatal(r.Message)
	}
	// hw.vmm.maxcpu applies only to bhyve.
	c.Config.MaxCPUs = 0
	if e := c.checkLimits(model.VM{
		HypervisorName: config.QEMU,
		CPUs:           8,
		Memory:         "2G",
	}, ""); e != nil {
		t.Fatal(e)
	}
}

func TestRunStartTakesCPUsAndMemory(t *testing.T) {
	dir, _, c := testController(t)
	seed(t, c, dir)
	cpus, memory := uint16(3), "3G"
	r := request(protocol.RunStart, "sized")
	r.Template, r.Kernel, r.CPUs, r.Memory = "base", "debug", &cpus, &memory
	if response := c.Handle(context.Background(), r); !response.OK {
		t.Fatal(response.Message)
	}
	v, e := c.load("sized")
	if e != nil || v.CPUs != 3 || v.Memory != "3G" {
		t.Fatal(v.CPUs, v.Memory, e)
	}
}

func TestLoweredLimitBlocksStartUntilVMSet(t *testing.T) {
	dir, _, c := testController(t)
	seed(t, c, dir)
	createTest(t, c, "big", false, true)
	c.Config.MaxMemory = "1G"
	response := c.Handle(context.Background(), request(protocol.VMStart, "big"))
	if response.OK || !strings.Contains(response.Message, "max_memory 1G") || !strings.Contains(response.Message, "vm set big") {
		t.Fatalf("got %q", response.Message)
	}
	set := request(protocol.VMSet, "big")
	memory := "2G"
	set.Memory = &memory
	if response = c.Handle(context.Background(), set); response.OK {
		t.Fatal("vm set accepted memory over max_memory")
	}
	memory = "65536"
	if response = c.Handle(context.Background(), set); response.OK || !strings.Contains(response.Message, "needs a unit") {
		t.Fatalf("vm set accepted memory without a unit: %q", response.Message)
	}
	memory = "1G"
	if response = c.Handle(context.Background(), set); !response.OK {
		t.Fatal(response.Message)
	}
	if v, _ := c.load("big"); v.Memory != "1G" || v.CPUs != 2 {
		t.Fatalf("memory %s, %d CPUs", v.Memory, v.CPUs)
	}
	if response = c.Handle(context.Background(), request(protocol.VMStart, "big")); !response.OK {
		t.Fatal(response.Message)
	}
}

func TestVMSetRefusesRunningVMsAndEmptyRequests(t *testing.T) {
	dir, _, c := testController(t)
	seed(t, c, dir)
	v := createTest(t, c, "vm", false, true)
	if response := c.Handle(context.Background(), request(protocol.VMSet, "vm")); response.OK {
		t.Fatal("vm set accepted a request with nothing to change")
	}
	c.Config.DryRun = false
	c.Processes = &fakeProcesses{owned: true, live: true}
	writeTest(t, filepath.Join(c.runtime(v.Name), "hypervisor.pid"), "42\n")
	cpus := uint16(4)
	set := request(protocol.VMSet, "vm")
	set.CPUs = &cpus
	if response := c.Handle(context.Background(), set); response.OK || !strings.Contains(response.Message, "stop VM vm") {
		t.Fatalf("got %q", response.Message)
	}
}

func TestRunningMemoryLimit(t *testing.T) {
	dir, _, c := testController(t)
	seed(t, c, dir)
	running := createTest(t, c, "running", false, true)
	next := createTest(t, c, "next", false, true)
	createTest(t, c, "stopped", false, true)
	c.Config.DryRun = false
	c.Processes = &fakeProcesses{owned: true, live: true}
	writeTest(t, filepath.Join(c.runtime(running.Name), "hypervisor.pid"), "42\n")

	// Each VM has the default 2G; stopped VMs don't count.
	c.Config.MaxRunningMemory = "4G"
	if e := c.checkRunningMemory(next); e != nil {
		t.Fatal(e)
	}
	c.Config.MaxRunningMemory = "3G"
	e := c.checkRunningMemory(next)
	if e == nil || !strings.Contains(e.Error(), "4G of memory in running VMs") {
		t.Fatalf("got %v", e)
	}
	// A running VM isn't counted twice against itself.
	c.Config.MaxRunningMemory = "2G"
	if e = c.checkRunningMemory(running); e != nil {
		t.Fatal(e)
	}
}

func TestDoctorReportsLimits(t *testing.T) {
	_, _, c := testController(t)
	c.Config.MaxCPUs, c.Config.MaxMemory = 8, "16G"
	c.VMMMaxCPUs = func() (uint16, bool) { return 16, true }
	l := c.capabilities().Limits
	if l.DefaultCPUs != 2 || l.DefaultMemory != "2G" || l.MaxCPUs != 8 || l.MaxMemory != "16G" || l.MaxRunningMemory != "" || l.VMMMaxCPUs != 16 {
		t.Fatalf("%+v", l)
	}
}

func TestSizeString(t *testing.T) {
	for n, want := range map[uint64]string{4 << 30: "4G", 1536 << 20: "1536M", 3 << 40: "3T", 1000: "1000"} {
		if got := sizeString(n); got != want {
			t.Errorf("%d: got %s, want %s", n, got, want)
		}
	}
}
