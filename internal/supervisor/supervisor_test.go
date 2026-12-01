package supervisor

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"vmlab/internal/model"
	"vmlab/internal/store"
)

func TestRestrictedExecutable(t *testing.T) {
	if _, e := Run(Options{Status: filepath.Join(t.TempDir(), "exit.json"), Command: []string{"/bin/true"}}); e == nil {
		t.Fatal("accepted arbitrary command")
	}
	if _, e := Run(Options{
		Status:    filepath.Join(t.TempDir(), "exit.json"),
		QMPEvents: "/x",
		Command:   []string{BhyveProgram},
	}); e == nil {
		t.Fatal("accepted QMP events for bhyve")
	}
}
func TestExitAndSignals(t *testing.T) {
	for _, scenario := range []struct {
		name    string
		command []string
		sig     bool
		code    int
	}{{"exit", []string{"/bin/sh", "-c", "exit 7"}, false, 7}, {"signal", []string{"/bin/sleep", "10"}, true, 143}} {
		t.Run(scenario.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "exit.json")
			signals := make(chan os.Signal, 1)
			if scenario.sig {
				signals <- syscall.SIGTERM
			}
			code, e := runChild(context.Background(), Options{Status: path, Command: scenario.command}, signals)
			if e != nil || code != scenario.code {
				t.Fatal(code, e)
			}
			var record model.ExitRecord
			if e = store.Read(path, &record); e != nil {
				t.Fatal(e)
			}
			if record.StoppedAt == 0 {
				t.Fatal(record)
			}
			if scenario.sig {
				if record.Signal == nil || *record.Signal != int32(syscall.SIGTERM) {
					t.Fatal(record)
				}
			} else if record.ExitStatus == nil || *record.ExitStatus != 7 {
				t.Fatal(record)
			}
		})
	}
}

func TestQEMUReasons(t *testing.T) {
	for _, c := range []struct {
		shutdown string
		panicked bool
		code     int
		want     string
	}{
		{"guest-shutdown", false, 0, model.ExitPoweroff},
		{"guest-reset", false, 0, model.ExitReboot},
		{"host-qmp-system-reset", false, 0, model.ExitReboot},
		{"host-qmp-quit", true, 0, model.ExitPanic},
		{"host-qmp-quit", false, 0, model.ExitForced},
		{"", false, 1, model.ExitError},
		{"", true, 0, model.ExitPanic},
	} {
		if got := qemuReason(c.shutdown, c.panicked, c.code); got != c.want {
			t.Error(c, got)
		}
	}
}

func TestRebootNeedsMarker(t *testing.T) {
	disk := filepath.Join(t.TempDir(), "dump.raw")
	if e := os.WriteFile(disk, make([]byte, 4096), 0600); e != nil {
		t.Fatal(e)
	}
	if ok, e := takeRebootMarker(disk); ok || e != nil {
		t.Fatal("unmarked disk allowed a reboot", ok, e)
	}
	f, _ := os.OpenFile(disk, os.O_WRONLY, 0)
	_, _ = f.WriteAt([]byte(RebootMarker+" abc\n"), 0)
	_ = f.Close()
	if ok, e := takeRebootMarker(disk); !ok || e != nil {
		t.Fatal("marked reboot refused", ok, e)
	}
	if ok, _ := takeRebootMarker(disk); ok {
		t.Fatal("one marker allowed two reboots")
	}
	for _, c := range []struct {
		program, shutdown string
		code              int
		want              bool
	}{
		{BhyveProgram, "", 0, true},
		{BhyveProgram, "", 1, false},
		{"/usr/bin/qemu-system-x86_64", "guest-reset", 0, true},
		{"/usr/bin/qemu-system-x86_64", "guest-shutdown", 0, false},
		{"/usr/bin/qemu-system-x86_64", "host-qmp-system-reset", 0, false},
	} {
		if got := guestRebooted(c.program, c.code, c.shutdown); got != c.want {
			t.Error(c, got)
		}
	}
	if _, e := Run(Options{
		Status:  filepath.Join(t.TempDir(), "s"),
		Reboots: 1,
		Command: []string{BhyveProgram},
	}); e == nil {
		t.Fatal("accepted reboots without a marker disk")
	}
}

// A guest can answer vm stop's ACPI power button by rebooting, with the
// reboot marker set. A run that was told to stop is never started again,
// and the marker is left for a later start.
func TestStoppedRunIsNotRestarted(t *testing.T) {
	disk := filepath.Join(t.TempDir(), "dump.raw")
	mark := func() {
		t.Helper()
		b := make([]byte, 4096)
		copy(b, RebootMarker+" abc\n")
		if e := os.WriteFile(disk, b, 0600); e != nil {
			t.Fatal(e)
		}
	}
	rebooted := exec.Command("/usr/bin/true")
	if e := rebooted.Run(); e != nil {
		t.Fatal(e)
	}
	o := Options{
		Reboots:    1,
		RebootDisk: disk,
		Command:    []string{BhyveProgram},
	}
	mark()
	if ok, e := allowReboot(o, rebooted, &reasons{}, 0); !ok || e != nil {
		t.Fatal("a marked reboot was refused", ok, e)
	}
	mark()
	if ok, e := allowReboot(o, rebooted, &reasons{stopRequested: true}, 0); ok || e != nil {
		t.Fatal("a stopped run was restarted", ok, e)
	}
	if ok, _ := takeRebootMarker(disk); !ok {
		t.Fatal("a refused reboot used up the marker")
	}
}
