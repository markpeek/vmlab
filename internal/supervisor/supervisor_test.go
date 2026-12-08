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
	if _, err := Run(Options{Status: filepath.Join(t.TempDir(), "exit.json"), Command: []string{"/bin/true"}}); err == nil {
		t.Fatal("accepted arbitrary command")
	}
	if _, err := Run(Options{
		Status:    filepath.Join(t.TempDir(), "exit.json"),
		QMPEvents: "/x",
		Command:   []string{BhyveProgram},
	}); err == nil {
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
			code, err := runChild(context.Background(), Options{Status: path, Command: scenario.command}, signals)
			if err != nil || code != scenario.code {
				t.Fatal(code, err)
			}
			var record model.ExitRecord
			if err = store.Read(path, &record); err != nil {
				t.Fatal(err)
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
	for _, tc := range []struct {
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
		if got := qemuReason(tc.shutdown, tc.panicked, tc.code); got != tc.want {
			t.Error(tc, got)
		}
	}
}

func TestRebootNeedsMarker(t *testing.T) {
	disk := filepath.Join(t.TempDir(), "dump.raw")
	if err := os.WriteFile(disk, make([]byte, 4096), 0600); err != nil {
		t.Fatal(err)
	}
	if ok, err := takeRebootMarker(disk); ok || err != nil {
		t.Fatal("unmarked disk allowed a reboot", ok, err)
	}
	f, _ := os.OpenFile(disk, os.O_WRONLY, 0)
	_, _ = f.WriteAt([]byte(RebootMarker+" abc\n"), 0)
	_ = f.Close()
	if ok, err := takeRebootMarker(disk); !ok || err != nil {
		t.Fatal("marked reboot refused", ok, err)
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
	if _, err := Run(Options{
		Status:  filepath.Join(t.TempDir(), "s"),
		Reboots: 1,
		Command: []string{BhyveProgram},
	}); err == nil {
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
		if err := os.WriteFile(disk, b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	rebooted := exec.Command("/usr/bin/true")
	if err := rebooted.Run(); err != nil {
		t.Fatal(err)
	}
	opts := Options{
		Reboots:    1,
		RebootDisk: disk,
		Command:    []string{BhyveProgram},
	}
	mark()
	if ok, err := allowReboot(opts, rebooted, &reasons{}, 0); !ok || err != nil {
		t.Fatal("a marked reboot was refused", ok, err)
	}
	mark()
	if ok, err := allowReboot(opts, rebooted, &reasons{stopRequested: true}, 0); ok || err != nil {
		t.Fatal("a stopped run was restarted", ok, err)
	}
	if ok, _ := takeRebootMarker(disk); !ok {
		t.Fatal("a refused reboot used up the marker")
	}
}
