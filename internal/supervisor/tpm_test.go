package supervisor

import (
	"context"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"vmlab/internal/model"
	"vmlab/internal/store"
)

// TestMain lets the test binary stand in for swtpm: it listens on the
// --server or --ctrl socket, writes its PID file, and exits on SIGTERM, or
// after FAKE_SWTPM_EXIT_AFTER.
func TestMain(m *testing.M) {
	if mode := os.Getenv("FAKE_HYPERVISOR"); mode != "" {
		if err := fakeHypervisor(mode, os.Args[1]); err != nil {
			_, _ = os.Stderr.WriteString(err.Error() + "\n")
			os.Exit(1)
		}
		os.Exit(0)
	}
	if os.Getenv("FAKE_SWTPM") == "" {
		os.Exit(m.Run())
	}
	args := os.Args[1:]
	value := func(flag, prefix string) string {
		i := slices.Index(args, flag)
		if i < 0 || i+1 >= len(args) {
			return ""
		}
		for _, part := range strings.Split(args[i+1], ",") {
			if strings.HasPrefix(part, prefix) {
				return strings.TrimPrefix(part, prefix)
			}
		}
		return ""
	}
	socket := value("--server", "path=") + value("--ctrl", "path=")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		os.Exit(3)
	}
	_ = os.WriteFile(value("--pid", "file="), []byte("1\n"), 0600)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	term := make(chan os.Signal, 1)
	signal.Notify(term, syscall.SIGTERM)
	after, _ := time.ParseDuration(os.Getenv("FAKE_SWTPM_EXIT_AFTER"))
	if after == 0 {
		after = time.Hour
	}
	select {
	case <-term:
		_ = os.WriteFile(filepath.Join(value("--tpmstate", "dir="), "saved"), nil, 0600)
		os.Exit(0)
	case <-time.After(after):
		code, _ := strconv.Atoi(os.Getenv("FAKE_SWTPM_EXIT_CODE"))
		os.Exit(code)
	}
}

func fakeTPM(t *testing.T) TPM {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// UNIX socket paths are short; t.TempDir can exceed the limit.
	dir, err := os.MkdirTemp("/tmp", "vmlab-tpm-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	t.Setenv("FAKE_SWTPM", "1")
	state := filepath.Join(dir, "state")
	if err = os.Mkdir(state, 0700); err != nil {
		t.Fatal(err)
	}
	return TPM{
		Program:      self,
		State:        state,
		Socket:       filepath.Join(dir, "s"),
		Log:          filepath.Join(dir, "log"),
		PIDFile:      filepath.Join(dir, "pid"),
		ExitedMarker: filepath.Join(dir, "exited"),
	}
}

func TestTPMArguments(t *testing.T) {
	tpm := TPM{
		Program: "/usr/local/bin/swtpm",
		State:   "/s",
		Socket:  "/r/sock",
		Log:     "/r/log",
		PIDFile: "/r/pid",
	}
	if got := strings.Join(tpm.Arguments(), " "); got != "socket --tpm2 --tpmstate dir=/s --log file=/r/log --pid file=/r/pid --server type=unixio,path=/r/sock --flags not-need-init" {
		t.Fatal(got)
	}
	tpm.Control = true
	if got := strings.Join(tpm.Arguments(), " "); got != "socket --tpm2 --tpmstate dir=/s --log file=/r/log --pid file=/r/pid --ctrl type=unixio,path=/r/sock" {
		t.Fatal(got)
	}
	tpm.ExitedMarker = "/r/exited"
	tpm.Program = "/bin/sh"
	if _, err := Run(Options{
		Status:  "/x/exit.json",
		TPM:     &tpm,
		Command: []string{BhyveProgram},
	}); err == nil || !strings.Contains(err.Error(), "only runs swtpm") {
		t.Fatal(err)
	}
	tpm.Program, tpm.Socket = "/usr/local/bin/swtpm", "/r/a,b"
	if _, err := Run(Options{
		Status:  "/x/exit.json",
		TPM:     &tpm,
		Command: []string{BhyveProgram},
	}); err == nil || !strings.Contains(err.Error(), "commas") {
		t.Fatal(err)
	}
}

// The TPM listens before the hypervisor starts and is stopped, saving its
// state, when the hypervisor exits.
func TestTPMRunsAroundHypervisor(t *testing.T) {
	tpm := fakeTPM(t)
	status := filepath.Join(t.TempDir(), "exit.json")
	code, err := runChild(context.Background(), Options{
		Status:  status,
		TPM:     &tpm,
		Command: []string{"/bin/sh", "-c", `test -S "$0"`, tpm.Socket},
	}, make(chan os.Signal))
	if err != nil || code != 0 {
		t.Fatal("hypervisor started before the TPM socket", code, err)
	}
	for _, p := range []string{tpm.Socket, tpm.PIDFile, tpm.ExitedMarker} {
		if _, err = os.Stat(p); !os.IsNotExist(err) {
			t.Fatal(p, err)
		}
	}
	if _, err = os.Stat(filepath.Join(tpm.State, "saved")); err != nil {
		t.Fatal("swtpm was not stopped with SIGTERM", err)
	}
}

// A TPM that ends while the guest runs explains the hypervisor's exit.
func TestTPMExitIsTheExitReason(t *testing.T) {
	tpm := fakeTPM(t)
	t.Setenv("FAKE_SWTPM_EXIT_AFTER", "200ms")
	t.Setenv("FAKE_SWTPM_EXIT_CODE", "1")
	status := filepath.Join(t.TempDir(), "exit.json")
	marker := tpm.ExitedMarker
	// The hypervisor sees the marker the supervisor writes, then exits as
	// bhyve does when its TPM goes away.
	script := `for i in $(seq 50); do [ -e "$0" ] && exit 1; sleep 0.1; done; exit 9`
	code, err := runChild(context.Background(), Options{
		Status:  status,
		TPM:     &tpm,
		Command: []string{"/bin/sh", "-c", script, marker},
	}, make(chan os.Signal))
	if err != nil || code != 1 {
		t.Fatal(code, err)
	}
	var record model.ExitRecord
	if err = store.Read(status, &record); err != nil || record.Reason != model.ExitTPM {
		t.Fatal(record, err)
	}
}

// QEMU shuts swtpm down through the control channel as it exits; a crash
// there is still a failure.
func TestTPMControlChannelShutdown(t *testing.T) {
	for code, want := range map[string]bool{"0": false, "3": true} {
		tpm := fakeTPM(t)
		tpm.Control = true
		t.Setenv("FAKE_SWTPM_EXIT_AFTER", "200ms")
		t.Setenv("FAKE_SWTPM_EXIT_CODE", code)
		status := filepath.Join(t.TempDir(), "exit.json")
		if _, err := runChild(context.Background(), Options{
			Status:  status,
			TPM:     &tpm,
			Command: []string{"/bin/sleep", "1"},
		}, make(chan os.Signal)); err != nil {
			t.Fatal(err)
		}
		var record model.ExitRecord
		if err := store.Read(status, &record); err != nil || (record.Reason == model.ExitTPM) != want {
			t.Fatal(code, record, err)
		}
		if _, err := os.Stat(tpm.ExitedMarker); (err == nil) != want {
			t.Fatal(code, "marker", err)
		}
	}
}

func TestTPMStartupFailure(t *testing.T) {
	tpm := fakeTPM(t)
	tpm.Socket = filepath.Join(t.TempDir(), "missing", "s")
	if _, _, _, err := runOnce(context.Background(), Options{TPM: &tpm, Command: []string{"/bin/true"}}, make(chan os.Signal)); err == nil || !strings.Contains(err.Error(), "swtpm exited during startup") {
		t.Fatal(err)
	}
	status := filepath.Join(t.TempDir(), "exit.json")
	if _, err := runChild(context.Background(), Options{
		Status:  status,
		TPM:     &tpm,
		Command: []string{"/bin/true"},
	}, make(chan os.Signal)); err == nil {
		t.Fatal("ran without a TPM")
	}
	var record model.ExitRecord
	if err := store.Read(status, &record); err != nil || record.Reason != model.ExitTPM || record.ExitStatus == nil || *record.ExitStatus != 125 {
		t.Fatal(record, err)
	}
}
