package controller

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"vmlab/internal/model"
	"vmlab/internal/protocol"
	"vmlab/internal/store"
)

func TestParseRunName(t *testing.T) {
	for in, want := range map[string]struct {
		vm        string
		collected uint64
		ok        bool
	}{
		"t-z-1796151556":        {"t-z", 1796151556, true},
		"bric-1-1796059004":     {"bric-1", 1796059004, true},
		"case-12345-000002":     {"case", 12345, true},
		"x86-1795904163":        {"x86", 1795904163, true},
		"acceptance-20261102":   {"acceptance", 20261102, true},
		"case-0123":             {},
		"-12345":                {},
		"Case-12345":            {},
		"no-stamp":              {},
		"acceptance-20261102.x": {},
	} {
		vm, collected, ok := parseRunName(in)
		if vm != want.vm || collected != want.collected || ok != want.ok {
			t.Errorf("%s: %q %d %v, want %+v", in, vm, collected, ok, want)
		}
	}
}

// fakeRun writes a run directory as collection does, with a kernel whose
// one file has the given hash.
func fakeRun(t *testing.T, c *Controller, dir, vm string, collected uint64, hash string) {
	t.Helper()
	path := filepath.Join(c.Config.ArtifactRoot, dir)
	if err := store.Write(filepath.Join(path, "vm.json"), model.VM{
		Record: model.NewRecord(),
		Name:   vm,
		Kernel: "k",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(filepath.Join(path, "collection.json"), collectionRecord{
		Record:      model.NewRecord(),
		Method:      model.DumpDisk,
		SavecoreOK:  true,
		Verified:    true,
		CollectedAt: collected,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(filepath.Join(path, "kernel.json"), model.Kernel{
		Record: model.NewRecord(),
		Name:   "k",
		Files: []model.KernelFile{{
			Path:   "kernel",
			SHA256: hash,
			Bytes:  1 << 20,
		}},
	}); err != nil {
		t.Fatal(err)
	}
	writeTest(t, filepath.Join(path, "vmcore.0"), strings.Repeat("x", 1000))
	writeTest(t, c.blob(hash), "kernel")
}

func runNames(runs protocol.Runs) []string {
	names := []string{}
	for _, found := range runs.Runs {
		names = append(names, found.Name+":"+found.State)
	}
	return names
}

func TestRunListAndRemove(t *testing.T) {
	dir, _, c := testController(t)
	seed(t, c, dir)
	createTest(t, c, "live", false, true) // created at 12345
	hashA := strings.Repeat("a", 64)
	hashB := strings.Repeat("b", 64)
	fakeRun(t, c, "live-12000", "live", 12000, hashA)
	fakeRun(t, c, "live-12400", "live", 12400, hashA)
	fakeRun(t, c, "gone-100", "gone", 100, hashB)
	// Not runs: an archive, a directory without records, a bad name.
	writeTest(t, filepath.Join(c.Config.ArtifactRoot, "acceptance-20261102.tgz"), "x")
	if err := os.MkdirAll(filepath.Join(c.Config.ArtifactRoot, "empty-500"), 0700); err != nil {
		t.Fatal(err)
	}
	handle := func(r protocol.Request) (protocol.Runs, protocol.Response) {
		r.Version = protocol.Version
		response := c.Handle(context.Background(), r)
		var runs protocol.Runs
		if response.OK {
			if err := json.Unmarshal(response.Data, &runs); err != nil {
				t.Fatal(err)
			}
		}
		return runs, response
	}

	all, response := handle(protocol.Request{Operation: protocol.RunList})
	if !response.OK || !slices.Equal(runNames(all), []string{"live-12400:current", "live-12000:replaced", "gone-100:orphaned"}) {
		t.Fatal(runNames(all), response.Message)
	}
	if all.Runs[0].Bytes == 0 || !all.Runs[0].Dump || all.Runs[0].Kernel != "k" {
		t.Fatalf("%+v", all.Runs[0])
	}
	// Only gone-100 keeps hashB; live-12400, not selected, still keeps
	// hashA.
	orphaned, _ := handle(protocol.Request{Operation: protocol.RunList, Orphaned: true})
	if !slices.Equal(runNames(orphaned), []string{"live-12000:replaced", "gone-100:orphaned"}) || orphaned.StoreBytes != 1<<20 {
		t.Fatal(runNames(orphaned), orphaned.StoreBytes)
	}
	// 12345 is now; older than an hour leaves only gone-100.
	old, _ := handle(protocol.Request{Operation: protocol.RunList, OlderThan: "1h"})
	if !slices.Equal(runNames(old), []string{"gone-100:orphaned"}) {
		t.Fatal(runNames(old))
	}

	for _, bad := range []struct {
		request protocol.Request
		want    string
	}{
		{protocol.Request{Operation: protocol.RunRemove, Orphaned: true}, "requires --confirm"},
		{protocol.Request{Operation: protocol.RunRemove, Confirm: true}, "name the runs to remove"},
		{protocol.Request{
			Operation: protocol.RunRemove,
			Confirm:   true,
			Runs:      []string{"../etc"},
		}, "no run named ../etc"},
		{protocol.Request{
			Operation: protocol.RunRemove,
			Confirm:   true,
			Runs:      []string{"acceptance-20261102.tgz"},
		}, "no run named"},
		{protocol.Request{
			Operation: protocol.RunRemove,
			Confirm:   true,
			Runs:      []string{"gone-100"},
			Orphaned:  true,
		}, "not both"},
		{protocol.Request{
			Operation: protocol.RunRemove,
			Name:      "live",
			Confirm:   true,
			All:       true,
		}, "--all can't be combined"},
		{protocol.Request{Operation: protocol.RunList, OlderThan: "soon"}, "invalid age"},
	} {
		if _, got := handle(bad.request); got.OK || !strings.Contains(got.Message, bad.want) {
			t.Errorf("%+v: %q", bad.request, got.Message)
		}
	}

	removed, response := handle(protocol.Request{
		Operation: protocol.RunRemove,
		Confirm:   true,
		Orphaned:  true,
	})
	if !response.OK || len(removed.Runs) != 2 {
		t.Fatal(response.Message)
	}
	if exists(filepath.Join(c.Config.ArtifactRoot, "gone-100")) || !exists(filepath.Join(c.Config.ArtifactRoot, "live-12400")) {
		t.Fatal("removed the wrong runs")
	}
	if exists(c.blob(hashB)) || !exists(c.blob(hashA)) {
		t.Fatal("kernel store not collected")
	}
	if !exists(filepath.Join(c.Config.ArtifactRoot, "acceptance-20261102.tgz")) || !exists(filepath.Join(c.Config.ArtifactRoot, "empty-500")) {
		t.Fatal("removed something that isn't a run")
	}
	if _, response = handle(protocol.Request{
		Operation: protocol.RunRemove,
		Confirm:   true,
		Runs:      []string{"live-12400"},
	}); !response.OK || exists(filepath.Join(c.Config.ArtifactRoot, "live-12400")) {
		t.Fatal(response.Message)
	}
	if exists(c.blob(hashA)) {
		t.Fatal("the last run's kernel files were kept")
	}
}

func TestRemoveRunDestroysItsDumpSnapshot(t *testing.T) {
	dir, r, c := testController(t)
	seed(t, c, dir)
	createTest(t, c, "live", false, true)
	fakeRun(t, c, "live-12400", "live", 12400, strings.Repeat("a", 64))
	path := filepath.Join(c.Config.ArtifactRoot, "live-12400", "collection.json")
	var record collectionRecord
	if err := store.Read(path, &record); err != nil {
		t.Fatal(err)
	}
	record.DumpSnapshot = "tank/vmlab/vms/live/dump@collect-12400"
	if err := store.Write(path, record); err != nil {
		t.Fatal(err)
	}
	response := c.Handle(context.Background(), protocol.Request{
		Version:   protocol.Version,
		Operation: protocol.RunRemove,
		Confirm:   true,
		Runs:      []string{"live-12400"},
	})
	if !response.OK || !strings.Contains(commandLines(r.Records()), "zfs destroy tank/vmlab/vms/live/dump@collect-12400\n") {
		t.Fatal(response.Message, commandLines(r.Records()))
	}
}

// A VM record that can't be read neither fails run list nor makes its
// VM's runs orphaned, which run remove --orphaned would delete.
func TestUnreadableVMRecordKeepsItsRunsCurrent(t *testing.T) {
	dir, _, c := testController(t)
	seed(t, c, dir)
	createTest(t, c, "live", false, true)
	fakeRun(t, c, "live-12400", "live", 12400, strings.Repeat("a", 64))
	writeTest(t, c.path("vms", "live"), "{not json")
	runs, err := c.scanRuns()
	if err != nil || len(runs) != 1 || runs[0].info.State != protocol.RunCurrent {
		t.Fatal(runs, err)
	}
}
