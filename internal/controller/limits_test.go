package controller

import (
	"testing"
	"time"

	"vmlab/internal/runner"
)

func TestCommandLimits(t *testing.T) {
	_, r, c := testController(t)
	if r.Limits == nil {
		t.Fatal("New didn't bound the runner's commands")
	}
	c.Config.KGDB = "/opt/gdb/bin/kgdb151"
	for program, want := range map[string]time.Duration{
		savecore:             parseTimeout,
		"/sbin/e2fsck":       parseTimeout,
		c.Config.KGDB:        analyzeTimeout,
		zfs:                  storageTimeout,
		"/usr/sbin/debugfs":  storageTimeout,
		"/sbin/mount":        attachTimeout,
		"/sbin/ifconfig":     defaultTimeout,
		"/usr/local/bin/new": defaultTimeout,
	} {
		if got := c.commandLimits(program); got != (runner.Limits{Timeout: want, MaxOutput: maxCommandOutput}) {
			t.Error(program, got)
		}
	}
}

// host doctor says the host is ready "with warnings" while emulation is on,
// as SECURITY.md promises.
func TestEmulationDoctorWarns(t *testing.T) {
	_, _, c := testController(t)
	c.Config.AllowEmulation = true
	c.Config.Normalize()
	for _, check := range (&qemuEngine{c}).emulationDoctor() {
		if check.Name == "emulation:isolation" {
			if !check.OK || !check.Warn {
				t.Fatal(check)
			}
			return
		}
	}
	t.Fatal("no emulation:isolation check")
}
