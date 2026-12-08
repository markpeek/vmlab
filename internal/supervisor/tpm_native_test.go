package supervisor

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"vmlab/internal/config"
	"vmlab/internal/model"
	"vmlab/internal/store"
)

// TPM 2.0 commands, as a hypervisor sends them on the command channel.
const (
	tpmStartup = "80010000000c000001440000"
	// TPM2_NV_DefineSpace of 0x01500001 with the empty owner password.
	tpmNVDefine = "80020000002d0000012a40000001" + "0000000940000009000000" + "0000" + "0000" + "000e01500001000b00060006" + "00000008"
	// TPM2_NV_ReadPublic of 0x01500001.
	tpmNVReadPublic = "80010000000e0000016901500001"
	// TPM2_PCR_Extend of SHA-256 PCR 23 with 32 bytes of 0x11.
	tpmExtend23 = "80020000004100000182" + "00000017" + "00000009400000090000000000" + "00000001000b" + "1111111111111111111111111111111111111111111111111111111111111111"
	// TPM2_PCR_Read of SHA-256 PCR 23.
	tpmRead23 = "8001000000140000017e00000001000b03000080"
)

// tpmCommand sends one command and returns the response and its code.
func tpmCommand(conn net.Conn, command string) ([]byte, uint32, error) {
	data, err := hex.DecodeString(command)
	if err != nil {
		return nil, 0, err
	}
	binary.BigEndian.PutUint32(data[2:], uint32(len(data)))
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err = conn.Write(data); err != nil {
		return nil, 0, err
	}
	header := make([]byte, 10)
	if _, err = io.ReadFull(conn, header); err != nil {
		return nil, 0, err
	}
	body := make([]byte, binary.BigEndian.Uint32(header[2:])-10)
	if _, err = io.ReadFull(conn, body); err != nil {
		return nil, 0, err
	}
	return append(header, body...), binary.BigEndian.Uint32(header[6:]), nil
}

// fakeHypervisor connects once, as bhyve does, and acts as a guest.
func fakeHypervisor(mode, socket string) error {
	conn, err := net.Dial("unix", socket)
	if err != nil {
		return err
	}
	run := func(command string, want bool) ([]byte, error) {
		response, code, err := tpmCommand(conn, command)
		if err != nil {
			return nil, err
		}
		if (code == 0) != want {
			return nil, fmt.Errorf("command %s: response code %#x", command, code)
		}
		return response, nil
	}
	if _, err = run(tpmStartup, true); err != nil {
		return err
	}
	zero := make([]byte, 32)
	response, err := run(tpmRead23, true)
	if err != nil {
		return err
	}
	if !bytes.HasSuffix(response, zero) {
		return fmt.Errorf("PCR 23 not reset: %x", response)
	}
	// The NV index exists only once an earlier run has defined it.
	if _, err = run(tpmNVReadPublic, mode == "second"); err != nil {
		return err
	}
	if mode == "second" {
		return nil
	}
	for _, command := range []string{tpmNVDefine, tpmExtend23} {
		if _, err = run(command, true); err != nil {
			return err
		}
	}
	if response, err = run(tpmRead23, true); err != nil || bytes.HasSuffix(response, zero) {
		return fmt.Errorf("PCR 23 not extended: %x %v", response, err)
	}
	return nil
}

func nativeTPM(t *testing.T) TPM {
	t.Helper()
	tpm := fakeTPM(t)
	t.Setenv("FAKE_SWTPM", "")
	for _, p := range config.SwtpmPrograms {
		if _, err := os.Stat(p); err == nil {
			tpm.Program = p
			return tpm
		}
	}
	t.Skip("swtpm is not installed")
	return tpm
}

func hypervisorCommand(t *testing.T, mode string, tpm TPM) []string {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return []string{"/usr/bin/env", "FAKE_HYPERVISOR=" + mode, self, tpm.Socket}
}

// With the real swtpm: the readiness probe doesn't consume the connection,
// PCRs reset and NV storage persists from one run to the next.
func TestNativeTPMStatePersistsAndPCRsReset(t *testing.T) {
	tpm := nativeTPM(t)
	for _, mode := range []string{"first", "second"} {
		status := filepath.Join(t.TempDir(), "exit.json")
		code, err := runChild(context.Background(), Options{
			Status:  status,
			TPM:     &tpm,
			Command: hypervisorCommand(t, mode, tpm),
		}, make(chan os.Signal))
		log, _ := os.ReadFile(tpm.Log)
		if err != nil || code != 0 {
			t.Fatal(mode, code, err, string(log))
		}
		for _, p := range []string{tpm.Socket, tpm.PIDFile, tpm.ExitedMarker} {
			if _, err = os.Stat(p); !os.IsNotExist(err) {
				t.Fatal(p, err)
			}
		}
	}
}

// With the real swtpm: killing it under a running hypervisor is reported.
func TestNativeTPMKilled(t *testing.T) {
	tpm := nativeTPM(t)
	status := filepath.Join(t.TempDir(), "exit.json")
	code, err := runChild(context.Background(), Options{
		Status:  status,
		TPM:     &tpm,
		Command: []string{"/bin/sh", "-c", `kill -9 $(cat "$0"); for i in $(seq 50); do [ -e "$1" ] && exit 1; sleep 0.1; done; exit 9`, tpm.PIDFile, tpm.ExitedMarker},
	}, make(chan os.Signal))
	if err != nil || code != 1 {
		t.Fatal(code, err)
	}
	var record model.ExitRecord
	if err = store.Read(status, &record); err != nil || record.Reason != model.ExitTPM {
		t.Fatal(record, err)
	}
}

// With the real swtpm: an unusable state directory is a recorded failure.
func TestNativeTPMStartupFailure(t *testing.T) {
	tpm := nativeTPM(t)
	tpm.State = filepath.Join(tpm.State, "missing")
	status := filepath.Join(t.TempDir(), "exit.json")
	if _, err := runChild(context.Background(), Options{
		Status:  status,
		TPM:     &tpm,
		Command: []string{"/usr/bin/true"},
	}, make(chan os.Signal)); err == nil {
		t.Fatal("ran without a TPM")
	}
	var record model.ExitRecord
	if err := store.Read(status, &record); err != nil || record.Reason != model.ExitTPM {
		t.Fatal(record, err)
	}
}

// Two swtpm processes must not serve one state directory.
func TestNativeTPMStateIsExclusive(t *testing.T) {
	first := nativeTPM(t)
	p, err := startTPM(first)
	if err != nil {
		t.Fatal(err)
	}
	defer p.stop()
	conn, err := net.Dial("unix", first.Socket)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if _, code, err := tpmCommand(conn, tpmStartup); err != nil || code != 0 {
		t.Fatal(code, err)
	}
	second := first
	second.Socket += "2"
	second.PIDFile += "2"
	if q, err := startTPM(second); err == nil {
		defer q.stop()
		c2, err := net.Dial("unix", second.Socket)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c2.Close() }()
		if _, code, err := tpmCommand(c2, tpmStartup); err == nil && code == 0 {
			t.Fatal("two swtpm processes share one state")
		}
	}
}

// swtpm exits on SIGTERM even just after its client disconnected.
func TestNativeTPMStopsAfterDisconnect(t *testing.T) {
	tpm := nativeTPM(t)
	for i := 0; i < 5; i++ {
		p, err := startTPM(tpm)
		if err != nil {
			t.Fatal(err)
		}
		conn, err := net.Dial("unix", tpm.Socket)
		if err != nil {
			t.Fatal(err)
		}
		if _, code, err := tpmCommand(conn, tpmStartup); err != nil || code != 0 {
			t.Fatal(code, err)
		}
		_ = conn.Close()
		p.stop()
		if !p.cmd.ProcessState.Success() {
			t.Fatal("swtpm had to be killed:", p.cmd.ProcessState)
		}
	}
}

// The PID file names the process the supervisor started.
func TestNativeTPMPIDFile(t *testing.T) {
	tpm := nativeTPM(t)
	p, err := startTPM(tpm)
	if err != nil {
		t.Fatal(err)
	}
	defer p.stop()
	b, err := os.ReadFile(tpm.PIDFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid != p.cmd.Process.Pid || syscall.Kill(pid, 0) != nil {
		t.Fatal(string(b), p.cmd.Process.Pid, err)
	}
	if out, err := exec.Command("/bin/ps", "-o", "args=", "-p", strconv.Itoa(pid)).Output(); err != nil || !strings.Contains(string(out), "dir="+tpm.State) {
		t.Fatal(string(out), err)
	}
}

// With the real swtpm and QEMU: QEMU shuts swtpm down as it exits, which is
// not a TPM failure. Emulation is enough; no guest runs.
func TestNativeTPMNormalQEMUExit(t *testing.T) {
	tpm := nativeTPM(t)
	tpm.Control = true
	program := ""
	for _, p := range config.QEMUPrograms {
		if _, err := os.Stat(p); err == nil {
			program = p
			break
		}
	}
	if program == "" {
		t.Skip("QEMU is not installed")
	}
	status := filepath.Join(t.TempDir(), "exit.json")
	events := filepath.Join(filepath.Dir(tpm.Socket), "qmp")
	signals := make(chan os.Signal, 1)
	go func() { time.Sleep(4 * time.Second); signals <- syscall.SIGTERM }()
	code, err := runChild(context.Background(), Options{
		Status:    status,
		QMPEvents: events,
		TPM:       &tpm,
		Command: []string{program,
			"-machine", "q35,accel=tcg", "-display", "none", "-nodefaults", "-no-user-config", "-S",
			"-qmp", "unix:" + events + ",server=on,wait=off",
			"-chardev", "socket,id=chrtpm,path=" + tpm.Socket, "-tpmdev", "emulator,id=tpm0,chardev=chrtpm", "-device", "tpm-crb,tpmdev=tpm0"},
	}, signals)
	if err != nil || code != 0 {
		t.Fatal(code, err)
	}
	var record model.ExitRecord
	if err = store.Read(status, &record); err != nil || record.Reason != model.ExitSignal {
		t.Fatalf("%+v %v", record, err)
	}
	if _, err = os.Stat(tpm.ExitedMarker); !os.IsNotExist(err) {
		t.Fatal("marked a normal exit as a TPM failure", err)
	}
}
