package supervisor

import (
	"bhyve-automation-go/internal/model"
	"bhyve-automation-go/internal/store"
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestRestrictedExecutable(t *testing.T) {
	if _, e := Run(filepath.Join(t.TempDir(), "exit.json"), []string{"/bin/true"}); e == nil {
		t.Fatal("accepted arbitrary command")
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
			code, e := runChild(context.Background(), path, scenario.command, signals)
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
