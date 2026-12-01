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
	b, e := hex.DecodeString(command)
	if e != nil {
		return nil, 0, e
	}
	binary.BigEndian.PutUint32(b[2:], uint32(len(b)))
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	if _, e = conn.Write(b); e != nil {
		return nil, 0, e
	}
	header := make([]byte, 10)
	if _, e = io.ReadFull(conn, header); e != nil {
		return nil, 0, e
	}
	body := make([]byte, binary.BigEndian.Uint32(header[2:])-10)
	if _, e = io.ReadFull(conn, body); e != nil {
		return nil, 0, e
	}
	return append(header, body...), binary.BigEndian.Uint32(header[6:]), nil
}

// fakeHypervisor connects once, as bhyve does, and acts as a guest.
func fakeHypervisor(mode, socket string) error {
	conn, e := net.Dial("unix", socket)
	if e != nil {
		return e
	}
	run := func(command string, want bool) ([]byte, error) {
		response, code, e := tpmCommand(conn, command)
		if e != nil {
			return nil, e
		}
		if (code == 0) != want {
			return nil, fmt.Errorf("command %s: response code %#x", command, code)
		}
		return response, nil
	}
	if _, e = run(tpmStartup, true); e != nil {
		return e
	}
	zero := make([]byte, 32)
	response, e := run(tpmRead23, true)
	if e != nil {
		return e
	}
	if !bytes.HasSuffix(response, zero) {
		return fmt.Errorf("PCR 23 not reset: %x", response)
	}
	// The NV index exists only once an earlier run has defined it.
	if _, e = run(tpmNVReadPublic, mode == "second"); e != nil {
		return e
	}
	if mode == "second" {
		return nil
	}
	for _, command := range []string{tpmNVDefine, tpmExtend23} {
		if _, e = run(command, true); e != nil {
			return e
		}
	}
	if response, e = run(tpmRead23, true); e != nil || bytes.HasSuffix(response, zero) {
		return fmt.Errorf("PCR 23 not extended: %x %v", response, e)
	}
	return nil
}

func nativeTPM(t *testing.T) TPM {
	t.Helper()
	tpm := fakeTPM(t)
	t.Setenv("FAKE_SWTPM", "")
	for _, p := range config.SwtpmPrograms {
		if _, e := os.Stat(p); e == nil {
			tpm.Program = p
			return tpm
		}
	}
	t.Skip("swtpm is not installed")
	return tpm
}

func hypervisorCommand(t *testing.T, mode string, tpm TPM) []string {
	t.Helper()
	self, e := os.Executable()
	if e != nil {
		t.Fatal(e)
	}
	return []string{"/usr/bin/env", "FAKE_HYPERVISOR=" + mode, self, tpm.Socket}
}

// With the real swtpm: the readiness probe doesn't consume the connection,
// PCRs reset and NV storage persists from one run to the next.
func TestNativeTPMStatePersistsAndPCRsReset(t *testing.T) {
	tpm := nativeTPM(t)
	for _, mode := range []string{"first", "second"} {
		status := filepath.Join(t.TempDir(), "exit.json")
		code, e := runChild(context.Background(), Options{
			Status:  status,
			TPM:     &tpm,
			Command: hypervisorCommand(t, mode, tpm),
		}, make(chan os.Signal))
		log, _ := os.ReadFile(tpm.Log)
		if e != nil || code != 0 {
			t.Fatal(mode, code, e, string(log))
		}
		for _, p := range []string{tpm.Socket, tpm.PIDFile, tpm.ExitedMarker} {
			if _, e = os.Stat(p); !os.IsNotExist(e) {
				t.Fatal(p, e)
			}
		}
	}
}

// With the real swtpm: killing it under a running hypervisor is reported.
func TestNativeTPMKilled(t *testing.T) {
	tpm := nativeTPM(t)
	status := filepath.Join(t.TempDir(), "exit.json")
	code, e := runChild(context.Background(), Options{
		Status:  status,
		TPM:     &tpm,
		Command: []string{"/bin/sh", "-c", `kill -9 $(cat "$0"); for i in $(seq 50); do [ -e "$1" ] && exit 1; sleep 0.1; done; exit 9`, tpm.PIDFile, tpm.ExitedMarker},
	}, make(chan os.Signal))
	if e != nil || code != 1 {
		t.Fatal(code, e)
	}
	var record model.ExitRecord
	if e = store.Read(status, &record); e != nil || record.Reason != model.ExitTPM {
		t.Fatal(record, e)
	}
}

// With the real swtpm: an unusable state directory is a recorded failure.
func TestNativeTPMStartupFailure(t *testing.T) {
	tpm := nativeTPM(t)
	tpm.State = filepath.Join(tpm.State, "missing")
	status := filepath.Join(t.TempDir(), "exit.json")
	if _, e := runChild(context.Background(), Options{
		Status:  status,
		TPM:     &tpm,
		Command: []string{"/usr/bin/true"},
	}, make(chan os.Signal)); e == nil {
		t.Fatal("ran without a TPM")
	}
	var record model.ExitRecord
	if e := store.Read(status, &record); e != nil || record.Reason != model.ExitTPM {
		t.Fatal(record, e)
	}
}

// Two swtpm processes must not serve one state directory.
func TestNativeTPMStateIsExclusive(t *testing.T) {
	first := nativeTPM(t)
	p, e := startTPM(first)
	if e != nil {
		t.Fatal(e)
	}
	defer p.stop()
	conn, e := net.Dial("unix", first.Socket)
	if e != nil {
		t.Fatal(e)
	}
	defer func() { _ = conn.Close() }()
	if _, code, e := tpmCommand(conn, tpmStartup); e != nil || code != 0 {
		t.Fatal(code, e)
	}
	second := first
	second.Socket += "2"
	second.PIDFile += "2"
	if q, e := startTPM(second); e == nil {
		defer q.stop()
		c2, e := net.Dial("unix", second.Socket)
		if e != nil {
			t.Fatal(e)
		}
		defer func() { _ = c2.Close() }()
		if _, code, e := tpmCommand(c2, tpmStartup); e == nil && code == 0 {
			t.Fatal("two swtpm processes share one state")
		}
	}
}

// swtpm exits on SIGTERM even just after its client disconnected.
func TestNativeTPMStopsAfterDisconnect(t *testing.T) {
	tpm := nativeTPM(t)
	for i := 0; i < 5; i++ {
		p, e := startTPM(tpm)
		if e != nil {
			t.Fatal(e)
		}
		conn, e := net.Dial("unix", tpm.Socket)
		if e != nil {
			t.Fatal(e)
		}
		if _, code, e := tpmCommand(conn, tpmStartup); e != nil || code != 0 {
			t.Fatal(code, e)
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
	p, e := startTPM(tpm)
	if e != nil {
		t.Fatal(e)
	}
	defer p.stop()
	b, e := os.ReadFile(tpm.PIDFile)
	if e != nil {
		t.Fatal(e)
	}
	pid, e := strconv.Atoi(strings.TrimSpace(string(b)))
	if e != nil || pid != p.cmd.Process.Pid || syscall.Kill(pid, 0) != nil {
		t.Fatal(string(b), p.cmd.Process.Pid, e)
	}
	if out, e := exec.Command("/bin/ps", "-o", "args=", "-p", strconv.Itoa(pid)).Output(); e != nil || !strings.Contains(string(out), "dir="+tpm.State) {
		t.Fatal(string(out), e)
	}
}

// With the real swtpm and QEMU: QEMU shuts swtpm down as it exits, which is
// not a TPM failure. Emulation is enough; no guest runs.
func TestNativeTPMNormalQEMUExit(t *testing.T) {
	tpm := nativeTPM(t)
	tpm.Control = true
	program := ""
	for _, p := range config.QEMUPrograms {
		if _, e := os.Stat(p); e == nil {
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
	code, e := runChild(context.Background(), Options{
		Status:    status,
		QMPEvents: events,
		TPM:       &tpm,
		Command: []string{program,
			"-machine", "q35,accel=tcg", "-display", "none", "-nodefaults", "-no-user-config", "-S",
			"-qmp", "unix:" + events + ",server=on,wait=off",
			"-chardev", "socket,id=chrtpm,path=" + tpm.Socket, "-tpmdev", "emulator,id=tpm0,chardev=chrtpm", "-device", "tpm-crb,tpmdev=tpm0"},
	}, signals)
	if e != nil || code != 0 {
		t.Fatal(code, e)
	}
	var record model.ExitRecord
	if e = store.Read(status, &record); e != nil || record.Reason != model.ExitSignal {
		t.Fatalf("%+v %v", record, e)
	}
	if _, e = os.Stat(tpm.ExitedMarker); !os.IsNotExist(e) {
		t.Fatal("marked a normal exit as a TPM failure", e)
	}
}
