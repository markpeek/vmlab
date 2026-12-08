package supervisor

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// errTPM marks a TPM that could not be started.
var errTPM = errors.New("TPM did not start")

// TPM runs a software TPM beside the hypervisor. A new swtpm process serves
// each hypervisor run, so every guest boot, including a provisioning reboot,
// starts with reset PCRs, as a platform reset does, while the TPM's
// persistent state stays in State.
type TPM struct {
	// Program is swtpm, one of config.SwtpmPrograms.
	Program string
	// State is the VM's persistent TPM state directory.
	State string
	// Socket is the UNIX socket the hypervisor connects to.
	Socket string
	// Control makes Socket swtpm's control channel, which QEMU uses to
	// initialise the TPM and pass the command channel. Without it Socket is
	// the command channel, as bhyve expects, and the TPM is initialised at
	// start because bhyve sends no CMD_INIT.
	Control bool
	Log     string
	PIDFile string
	// ExitedMarker is created when swtpm ends while the hypervisor runs, so
	// the controller can report it before the hypervisor exits.
	ExitedMarker string
}

// Arguments returns swtpm's arguments.
func (t TPM) Arguments() []string {
	args := []string{"socket", "--tpm2", "--tpmstate", "dir=" + t.State, "--log", "file=" + t.Log, "--pid", "file=" + t.PIDFile}
	if t.Control {
		return append(args, "--ctrl", "type=unixio,path="+t.Socket)
	}
	return append(args, "--server", "type=unixio,path="+t.Socket, "--flags", "not-need-init")
}

func (t TPM) validate() error {
	for _, p := range []string{t.State, t.Socket, t.Log, t.PIDFile, t.ExitedMarker} {
		if !filepath.IsAbs(p) || strings.ContainsAny(p, ",\x00\r\n") {
			return fmt.Errorf("TPM paths must be absolute and contain no commas")
		}
	}
	return nil
}

// tpmProcess is a running swtpm.
type tpmProcess struct {
	t    TPM
	cmd  *exec.Cmd
	done chan struct{}
}

// startTPM starts swtpm and waits until its socket accepts connections, since
// bhyve and QEMU connect while parsing their options.
func startTPM(t TPM) (*tpmProcess, error) {
	for _, p := range []string{t.Socket, t.ExitedMarker} {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			return nil, fmt.Errorf("%w: %w", errTPM, err)
		}
	}
	cmd := exec.Command(t.Program, t.Arguments()...)
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("%w: %w", errTPM, err)
	}
	p := &tpmProcess{
		t:    t,
		cmd:  cmd,
		done: make(chan struct{}),
	}
	go func() { _ = cmd.Wait(); close(p.done) }()
	for i := 0; i < 100; i++ {
		select {
		case <-p.done:
			return nil, fmt.Errorf("%w: swtpm exited during startup; see %s", errTPM, t.Log)
		default:
		}
		if conn, err := net.DialTimeout("unix", t.Socket, time.Second); err == nil {
			_ = conn.Close()
			return p, nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	p.stop()
	return nil, fmt.Errorf("%w: swtpm did not open %s within 5 seconds; see %s", errTPM, t.Socket, t.Log)
}

// exited reports whether swtpm has ended.
func (p *tpmProcess) exited() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

// failed reports whether swtpm ended by itself. QEMU tells swtpm to shut down
// as it exits, through the control channel, so there a clean exit isn't a
// failure. bhyve has no such channel.
func (p *tpmProcess) failed() bool {
	return p.exited() && (!p.t.Control || !p.cmd.ProcessState.Success())
}

// shutdownGrace is how long QEMU may take to exit after it has shut swtpm down.
const shutdownGrace = 5 * time.Second

// watch creates the exited marker if swtpm ends before stopped is closed. A
// clean exit with a control channel is marked only if QEMU then keeps running.
func (p *tpmProcess) watch(stopped <-chan struct{}) {
	select {
	case <-p.done:
	case <-stopped:
		return
	}
	if !p.failed() {
		select {
		case <-stopped:
			return
		case <-time.After(shutdownGrace):
		}
	}
	_ = os.WriteFile(p.t.ExitedMarker, nil, 0600)
}

// stop ends swtpm and removes its socket. swtpm 0.10 ignores a SIGTERM that
// arrives while it handles the hypervisor's disconnection, which is when a VM
// that just ended is stopped, so the signal is repeated.
func (p *tpmProcess) stop() {
	for i := 0; i < 50 && !p.exited(); i++ {
		_ = p.cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-p.done:
		case <-time.After(100 * time.Millisecond):
		}
	}
	if !p.exited() {
		_ = p.cmd.Process.Kill()
		<-p.done
	}
	for _, f := range []string{p.t.Socket, p.t.PIDFile} {
		_ = os.Remove(f)
	}
}
