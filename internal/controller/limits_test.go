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
