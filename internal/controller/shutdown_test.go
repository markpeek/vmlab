package controller

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"vmlab/internal/model"
	"vmlab/internal/protocol"
	"vmlab/internal/runner"
	"vmlab/internal/store"
)

// Stopping the daemon mid-request must not kill its host commands, nor the
// cleanup after a failure: here vm create's disk clone fails after the
// daemon was told to stop, and the rollback still runs with a live context.
func TestShutdownDoesNotCancelARunningRequest(t *testing.T) {
	dir, r, c := testController(t)
	seed(t, c, dir)
	ctx, stop := context.WithCancel(context.Background())
	var mu sync.Mutex
	var cancelled []string
	c.Runner = functionRunner(func(cmdCtx context.Context, program string, args []string, in []byte) (runner.Output, error) {
		line := program + " " + strings.Join(args, " ")
		if strings.Contains(line, "clone") {
			stop()
			if cmdCtx.Err() != nil {
				mu.Lock()
				cancelled = append(cancelled, line)
				mu.Unlock()
			}
			return runner.Output{}, context.Canceled
		}
		if cmdCtx.Err() != nil {
			mu.Lock()
			cancelled = append(cancelled, line)
			mu.Unlock()
		}
		return r.Run(cmdCtx, program, args, in)
	})
	response := c.Handle(ctx, protocol.Request{
		Version:   protocol.Version,
		Operation: protocol.VMCreate,
		Name:      "busy",
		Template:  "base",
		Kernel:    "debug",
		NoSSHKey:  true,
	})
	if response.OK {
		t.Fatal("the failing clone succeeded")
	}
	destroyed := false
	for _, rec := range r.Records() {
		destroyed = destroyed || rec.Program == zfs && len(rec.Args) > 0 && rec.Args[0] == "destroy"
	}
	if len(cancelled) != 0 || !destroyed {
		t.Fatal("commands ran cancelled:", cancelled, "rollback ran:", destroyed)
	}
	// A request that gets the lock after the daemon began stopping is refused.
	if response := c.Handle(ctx, protocol.Request{Version: protocol.Version, Operation: protocol.VMList}); response.OK || !strings.Contains(response.Message, "stopping") {
		t.Fatal(response)
	}
}

// A destroy that failed after removing a ZFS VM's dataset can be retried.
func TestZFSDestroyCanBeRetried(t *testing.T) {
	dir, r, c := testController(t)
	seed(t, c, dir)
	vm := createTest(t, c, "gone", false, true)
	destroys := 0
	c.Runner = functionRunner(func(ctx context.Context, p string, args []string, in []byte) (runner.Output, error) {
		switch {
		case p == zfs && args[0] == "list" && args[len(args)-1] == vm.Dataset:
			return runner.Output{}, fmt.Errorf("%s: exit status 1: cannot open '%s': dataset does not exist", zfs, vm.Dataset)
		case p == zfs && args[0] == "destroy":
			destroys++
		}
		return r.Run(ctx, p, args, in)
	})
	if err := c.destroy(vm.Name, false); err != nil || destroys != 0 {
		t.Fatal(err, destroys)
	}
	if exists(c.path("vms", vm.Name)) {
		t.Fatal("the VM's record remains")
	}
}

// One VM whose record no longer loads doesn't break vm list for everyone.
func TestListReportsUnloadableVMs(t *testing.T) {
	dir, _, c := testController(t)
	seed(t, c, dir)
	createTest(t, c, "good", false, true)
	bad := createTest(t, c, "bad", false, true)
	bad.Passthrough = []string{"9/9/9"}
	if err := store.Write(c.path("vms", "bad"), bad); err != nil {
		t.Fatal(err)
	}
	writeTest(t, filepath.Join(c.stateDir("vms"), "Not-A-Name.json"), "{}")
	vms, err := c.list()
	if err != nil || len(vms) != 2 {
		t.Fatal(vms, err)
	}
	if vms[0].Name != "bad" || vms[0].Problem == "" || vms[0].Template != "" || vms[1].Name != "good" || vms[1].Problem != "" {
		t.Fatalf("%+v", vms)
	}
}

// GC keeps every stored file when a run can't be read, rather than dropping
// files that run might need; a run that recorded no kernel needs none.
func TestGarbageCollectionStopsAtUnreadableRuns(t *testing.T) {
	dir, _, c := testController(t)
	seed(t, c, dir)
	writeTest(t, filepath.Join(c.Config.ArtifactRoot, "early-failure", "collection.json"), "{}")
	if err := c.collectGarbage(); err != nil {
		t.Fatal(err)
	}
	writeTest(t, filepath.Join(c.Config.ArtifactRoot, "newer", "kernel.json"), `{"schema_version": 999}`)
	if err := c.collectGarbage(); err == nil || !strings.Contains(err.Error(), "run newer") {
		t.Fatal(err)
	}
}

// A kernel a VM booted stays until that VM's dump is collected, or it boots
// another kernel.
func TestKernelRemoveKeepsAnUncollectedBoot(t *testing.T) {
	dir, _, c := testController(t)
	seed(t, c, dir)
	if _, err := c.registerKernel(protocol.Request{
		Name:   "other",
		Source: filepath.Join(dir, "symbols"),
		Kind:   model.KernelKindBundle,
	}); err != nil {
		t.Fatal(err)
	}
	vm := createTest(t, c, "crashed", false, true)
	vm.Kernel, vm.Phase = "other", model.Stopped
	vm.Booted = &model.Boot{Kernel: "debug", Manifest: "x"}
	if err := c.save(vm); err != nil {
		t.Fatal(err)
	}
	if err := c.removeKernel("debug"); err == nil || !strings.Contains(err.Error(), "last booted by crashed") {
		t.Fatal(err)
	}
	vm.Phase = model.Collected
	if err := c.save(vm); err != nil {
		t.Fatal(err)
	}
	if err := c.removeKernel("debug"); err != nil {
		t.Fatal(err)
	}
}
