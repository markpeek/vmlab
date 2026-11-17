package supervisor

import (
	"context"
	"os"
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
	if _, e := Run(Options{Status: filepath.Join(t.TempDir(), "exit.json"), QMPEvents: "/x", Command: []string{BhyveProgram}}); e == nil {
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
