package supervisor

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"vmlab/internal/model"
	"vmlab/internal/store"
)

func TestLoaderValidation(t *testing.T) {
	status := filepath.Join(t.TempDir(), "exit.json")
	good := Loader{
		Memory:  "2G",
		Console: "/dev/nmdm3A",
		Disk:    "/dev/zvol/tank/vmlab/vms/x/disk",
	}
	if err := good.validate(); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []Loader{
		{
			Memory:  "2G -h /",
			Console: good.Console,
			Disk:    good.Disk,
		},
		{
			Memory:  good.Memory,
			Console: "/dev/nmdm3B",
			Disk:    good.Disk,
		},
		{
			Memory:  good.Memory,
			Console: "/dev/tty",
			Disk:    good.Disk,
		},
		{
			Memory:  good.Memory,
			Console: good.Console,
			Disk:    "disk",
		},
		{
			Memory:  good.Memory,
			Console: good.Console,
			Disk:    "/a/../disk",
		},
	} {
		if err := bad.validate(); err == nil {
			t.Error("accepted", bad)
		}
	}
	if _, err := Run(Options{
		Status:  status,
		Loader:  &good,
		Command: []string{"/usr/bin/qemu-system-x86_64"},
	}); err == nil || !strings.Contains(err.Error(), "only to bhyve") {
		t.Fatal(err)
	}
}

// fakeLoader replaces bhyveload with a script that records its arguments
// and exits with code.
func fakeLoader(t *testing.T, code string) string {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "loads")
	script := filepath.Join(dir, "bhyveload")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho \"$@\" >> "+log+"\nexit "+code+"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	saved := loaderProgram
	loaderProgram = script
	t.Cleanup(func() { loaderProgram = saved })
	return log
}

func TestLoaderRunsBeforeEachRun(t *testing.T) {
	log := fakeLoader(t, "0")
	status := filepath.Join(t.TempDir(), "exit.json")
	l := &Loader{
		Memory:  "1G",
		Console: "/dev/nmdm0A",
		Disk:    "/d",
	}
	// The hypervisor sees the loader's work, and the VM name is its last argument.
	code, err := runChild(context.Background(), Options{
		Status:  status,
		Loader:  l,
		Command: []string{"/bin/sh", "-c", "test -s " + log, "case"},
	}, make(chan os.Signal))
	if err != nil || code != 0 {
		t.Fatal(code, err)
	}
	b, err := os.ReadFile(log)
	if err != nil || string(b) != "-m 1G -c /dev/nmdm0A -d /d case\n" {
		t.Fatalf("%q %v", b, err)
	}
}

func TestLoaderFailureEndsTheRun(t *testing.T) {
	fakeLoader(t, "2")
	status := filepath.Join(t.TempDir(), "exit.json")
	ran := filepath.Join(t.TempDir(), "ran")
	l := &Loader{
		Memory:  "1G",
		Console: "/dev/nmdm0A",
		Disk:    "/d",
	}
	code, err := runChild(context.Background(), Options{
		Status:  status,
		Loader:  l,
		Command: []string{"/usr/bin/touch", ran},
	}, make(chan os.Signal))
	if err == nil || code != 125 || !strings.Contains(err.Error(), "bhyveload") {
		t.Fatal(code, err)
	}
	if _, err = os.Stat(ran); err == nil {
		t.Fatal("the hypervisor ran after the loader failed")
	}
	var record model.ExitRecord
	if err = store.Read(status, &record); err != nil || record.Reason != model.ExitError {
		t.Fatal(record, err)
	}
}

// vm stop while bhyveload waits, at its boot menu say, ends the run as a
// poweroff without starting bhyve or passing it a stale stop signal.
func TestStopWhileLoading(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "bhyveload")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexec sleep 30\n"), 0700); err != nil {
		t.Fatal(err)
	}
	saved := loaderProgram
	loaderProgram = script
	t.Cleanup(func() { loaderProgram = saved })
	status := filepath.Join(dir, "exit.json")
	ran := filepath.Join(dir, "ran")
	signals := make(chan os.Signal, 1)
	go func() { time.Sleep(200 * time.Millisecond); signals <- syscall.SIGTERM }()
	start := time.Now()
	l := &Loader{
		Memory:  "1G",
		Console: "/dev/nmdm0A",
		Disk:    "/d",
	}
	code, err := runChild(context.Background(), Options{
		Status:  status,
		Loader:  l,
		Command: []string{"/usr/bin/touch", ran},
	}, signals)
	if err != nil || code != 0 || time.Since(start) > 4*time.Second {
		t.Fatal(code, err, time.Since(start))
	}
	if _, err = os.Stat(ran); err == nil {
		t.Fatal("the hypervisor ran after a stop")
	}
	var record model.ExitRecord
	if err = store.Read(status, &record); err != nil || record.Reason != model.ExitPoweroff || record.ExitStatus != nil {
		t.Fatal(record, err)
	}
}
