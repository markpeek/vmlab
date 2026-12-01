// Package supervisor forwards signals to a hypervisor child and durably
// records how it exited.
package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"vmlab/internal/config"
	"vmlab/internal/model"
	"vmlab/internal/qmp"
	"vmlab/internal/store"
)

// BhyveProgram is the bhyve binary on FreeBSD.
const BhyveProgram = "/usr/sbin/bhyve"

// BhyveloadProgram loads a guest kernel for bhyve without firmware.
const BhyveloadProgram = "/usr/sbin/bhyveload"

// Loader runs bhyveload before each bhyve run, for a guest bhyve's UEFI
// firmware can't boot. It loads the kernel the guest's own loader chooses
// from Disk, printing to Console, into a VM named like bhyve's last argument.
type Loader struct {
	Memory, Console, Disk string
}

var (
	loaderMemoryRE  = regexp.MustCompile(`^[1-9][0-9]{0,6}[KkMmGgTt]?$`)
	loaderConsoleRE = regexp.MustCompile(`^/dev/nmdm[0-9]+A$`)
)

func (l Loader) validate() error {
	if !loaderMemoryRE.MatchString(l.Memory) || !loaderConsoleRE.MatchString(l.Console) || !filepath.IsAbs(l.Disk) || filepath.Clean(l.Disk) != l.Disk {
		return fmt.Errorf("the loader needs a memory size, an nmdm A console and an absolute disk path")
	}
	return nil
}

// loaderProgram is BhyveloadProgram; tests replace it.
var loaderProgram = BhyveloadProgram

// errLoaderStopped reports a vm stop while bhyveload was still running: the
// guest never booted, and the run ends as a poweroff.
var errLoaderStopped = errors.New("stopped while bhyveload was loading the guest")

// loaderGrace is how long bhyveload has to exit after a stop before it is
// killed.
const loaderGrace = 5 * time.Second

// load runs bhyveload, which creates the VM and leaves it ready for bhyve.
// bhyveload can wait at its boot menu, or on a guest loader script, for as
// long as it likes, and vm stop --force has no vCPUs to power off yet, so a
// stop signal ends bhyveload instead of waiting to reach bhyve.
func (l Loader) load(ctx context.Context, name string, signals <-chan os.Signal) error {
	cmd := exec.CommandContext(ctx, loaderProgram, "-m", l.Memory, "-c", l.Console, "-d", l.Disk, name)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if e := cmd.Start(); e != nil {
		return fmt.Errorf("bhyveload: %w", e)
	}
	var waitErr error
	done := make(chan struct{})
	go func() { waitErr = cmd.Wait(); close(done) }()
	select {
	case <-done:
		if waitErr != nil {
			return fmt.Errorf("bhyveload: %w", waitErr)
		}
		return nil
	case s := <-signals:
		_ = cmd.Process.Signal(s)
		select {
		case <-done:
		case <-time.After(loaderGrace):
			_ = cmd.Process.Kill()
			<-done
		}
		return errLoaderStopped
	}
}

// Programs are the only commands the supervisor executes.
func Programs() []string {
	return slices.Concat([]string{BhyveProgram}, config.QEMUPrograms, config.EmulatorPrograms)
}

// Options configure one supervised hypervisor.
type Options struct {
	// Status is the durable exit record path.
	Status string
	// QMPEvents is an optional QEMU QMP socket used only to learn why the
	// guest stopped.
	QMPEvents string
	// Reboots is how many marked guest reboots continue the VM, so a guest
	// can reboot into a kernel it installed. A reboot continues only when
	// the guest wrote RebootMarker to the first sector of RebootDisk first;
	// every other reboot, such as one after a panic, ends the VM.
	Reboots    int
	RebootDisk string
	// TPM, when set, is a software TPM started before each hypervisor run
	// and stopped after it.
	TPM *TPM
	// Loader, when set, runs bhyveload before each bhyve run.
	Loader  *Loader
	Command []string
}

// RebootMarker begins the first sector of the dump disk when a guest asks
// for a provisioning reboot. Neither FreeBSD dumps, written at the end of the
// disk, nor ext4, whose superblock starts at byte 1024, use that sector.
const RebootMarker = "VMLAB-REBOOT"

// takeRebootMarker reports whether the disk holds a reboot marker and
// clears it, so each marker allows one reboot.
func takeRebootMarker(disk string) (bool, error) {
	f, err := os.OpenFile(disk, os.O_RDWR, 0)
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	sector := make([]byte, 512)
	if _, err = f.ReadAt(sector, 0); err != nil {
		return false, err
	}
	if !strings.HasPrefix(string(sector), RebootMarker) {
		return false, nil
	}
	if _, err = f.WriteAt(make([]byte, 512), 0); err != nil {
		return false, err
	}
	return true, f.Sync()
}

func Run(o Options) (int, error) {
	if len(o.Command) == 0 || !slices.Contains(Programs(), o.Command[0]) {
		return 125, fmt.Errorf("supervisor only executes %s", strings.Join(Programs(), ", "))
	}
	if o.QMPEvents != "" && o.Command[0] == BhyveProgram {
		return 125, fmt.Errorf("QMP events apply only to QEMU")
	}
	if o.Reboots < 0 || o.Reboots > 3 || (o.Reboots > 0) != (o.RebootDisk != "") || (o.RebootDisk != "" && !filepath.IsAbs(o.RebootDisk)) {
		return 125, fmt.Errorf("reboots must be 0 to 3 and need an absolute --reboot-disk")
	}
	if o.Reboots > 0 && o.Command[0] != BhyveProgram && o.QMPEvents == "" {
		return 125, fmt.Errorf("QEMU reboots need QMP events to recognize a guest reboot")
	}
	if o.Loader != nil {
		if o.Command[0] != BhyveProgram {
			return 125, fmt.Errorf("the loader applies only to bhyve")
		}
		if e := o.Loader.validate(); e != nil {
			return 125, e
		}
	}
	if o.TPM != nil {
		if !slices.Contains(config.SwtpmPrograms, o.TPM.Program) {
			return 125, fmt.Errorf("supervisor only runs swtpm from %s", strings.Join(config.SwtpmPrograms, ", "))
		}
		if e := o.TPM.validate(); e != nil {
			return 125, e
		}
	}
	// A marker left by an earlier run never allows a reboot in this one.
	if o.RebootDisk != "" {
		if _, e := takeRebootMarker(o.RebootDisk); e != nil {
			return 125, e
		}
	}
	signals := make(chan os.Signal, 8)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	defer signal.Stop(signals)
	return runChild(context.Background(), o, signals)
}

// reasons records the last QEMU shutdown cause seen on the event socket.
type reasons struct {
	mu       sync.Mutex
	shutdown string
	panicked bool
	// tpmExited is set when the TPM process ended before the hypervisor.
	tpmExited bool
	// stopRequested is set once vm stop has signalled the run. bhyve turns
	// the signal into an ACPI power button press, which a guest may answer
	// by rebooting, so a stopped run is never restarted.
	stopRequested bool
}

func (r *reasons) get() (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.shutdown, r.panicked
}

func (r *reasons) watch(ctx context.Context, path string) {
	var c *qmp.Client
	var err error
	// QEMU creates the socket during startup.
	for i := 0; i < 300 && ctx.Err() == nil; i++ {
		if c, err = qmp.Dial(ctx, path); err == nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if c == nil {
		return
	}
	defer func() { _ = c.Close() }()
	for {
		e, err := c.NextEvent(ctx)
		if err != nil {
			return
		}
		r.mu.Lock()
		switch e.Event {
		case "GUEST_PANICKED":
			r.panicked = true
		case "SHUTDOWN":
			var d qmp.Shutdown
			if json.Unmarshal(e.Data, &d) == nil {
				r.shutdown = d.Reason
			}
		}
		r.mu.Unlock()
	}
}

// qemuReason maps a QMP SHUTDOWN reason to a portable exit reason.
func qemuReason(shutdown string, panicked bool, code int) string {
	switch shutdown {
	case "guest-panic":
		return model.ExitPanic
	case "guest-reset":
		return model.ExitReboot
	case "guest-shutdown":
		return model.ExitPoweroff
	case "host-qmp-quit":
		if panicked {
			return model.ExitPanic
		}
		return model.ExitForced
	case "host-qmp-system-reset":
		// With reboot=shutdown QEMU ends on a reset, as bhyve does.
		return model.ExitReboot
	case "host-signal":
		return model.ExitSignal
	case "host-ui":
		return model.ExitForced
	}
	if panicked {
		return model.ExitPanic
	}
	if code == 0 {
		return model.ExitPoweroff
	}
	return model.ExitError
}

func runChild(ctx context.Context, o Options, signals <-chan os.Signal) (int, error) {
	reboots := 0
	for {
		code, cmd, r, e := runOnce(ctx, o, signals)
		if errors.Is(e, errLoaderStopped) {
			return 0, recordFailure(o, code, reboots, e)
		}
		if e != nil {
			return code, errors.Join(e, recordFailure(o, code, reboots, e))
		}
		rerun, e := allowReboot(o, cmd, r, reboots)
		if e != nil {
			// The hypervisor did exit: record how, so the VM's status says
			// why it stopped, as well as why it wasn't restarted.
			code, recordErr := finish(o, cmd, r, reboots)
			return code, errors.Join(fmt.Errorf("reading the reboot marker: %w", e), recordErr)
		}
		if rerun {
			reboots++
			continue
		}
		return finish(o, cmd, r, reboots)
	}
}

// guestRebooted reports whether the hypervisor exited because its guest
// rebooted: bhyve exits with status 0, and QEMU, run with reboot=shutdown,
// reports a guest-reset shutdown.
func guestRebooted(program string, code int, shutdown string) bool {
	if program == BhyveProgram {
		return code == 0
	}
	return code == 0 && shutdown == "guest-reset"
}

// allowReboot decides whether to start the hypervisor again: the guest
// rebooted, an allowed reboot remains, and the guest marked the reboot.
func allowReboot(o Options, cmd *exec.Cmd, r *reasons, used int) (bool, error) {
	shutdown, _ := r.get()
	r.mu.Lock()
	stopped := r.stopRequested
	r.mu.Unlock()
	if used >= o.Reboots || r.tpmExited || stopped || cmd.ProcessState.ExitCode() < 0 || !guestRebooted(o.Command[0], cmd.ProcessState.ExitCode(), shutdown) {
		return false, nil
	}
	return takeRebootMarker(o.RebootDisk)
}

func runOnce(ctx context.Context, o Options, signals <-chan os.Signal) (int, *exec.Cmd, *reasons, error) {
	command := o.Command
	r := &reasons{}
	if o.Loader != nil {
		if e := o.Loader.load(ctx, command[len(command)-1], signals); e != nil {
			return 125, nil, nil, e
		}
	}
	var tpm *tpmProcess
	if o.TPM != nil {
		var e error
		if tpm, e = startTPM(*o.TPM); e != nil {
			return 125, nil, nil, e
		}
		stopped := make(chan struct{})
		watching := make(chan struct{})
		go func() { defer close(watching); tpm.watch(stopped) }()
		defer func() { close(stopped); <-watching; tpm.stop() }()
	}
	cmd := exec.CommandContext(ctx, command[0], command[1:]...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if e := cmd.Start(); e != nil {
		return 125, nil, nil, e
	}
	watchCtx, stopWatch := context.WithCancel(ctx)
	defer stopWatch()
	watched := make(chan struct{})
	if o.QMPEvents != "" {
		go func() { defer close(watched); r.watch(watchCtx, o.QMPEvents) }()
	} else {
		close(watched)
	}
	done := make(chan struct{})
	forwarded := make(chan struct{})
	go func() {
		defer close(forwarded)
		for {
			select {
			case <-done:
				return
			case s, ok := <-signals:
				if !ok {
					return
				}
				r.mu.Lock()
				r.stopRequested = true
				r.mu.Unlock()
				_ = cmd.Process.Signal(s)
			}
		}
	}()
	e := cmd.Wait()
	close(done)
	<-forwarded
	if tpm != nil && tpm.failed() {
		r.mu.Lock()
		r.tpmExited = true
		r.mu.Unlock()
	}
	if e != nil {
		if _, ok := e.(*exec.ExitError); !ok {
			return 125, nil, nil, e
		}
	}
	// Let the event reader drain what QEMU sent before closing its socket.
	select {
	case <-watched:
	case <-time.After(time.Second):
	}
	stopWatch()
	<-watched
	return 0, cmd, r, nil
}

// recordFailure records a run whose hypervisor was never started, so the VM's
// status explains it.
func recordFailure(o Options, code, reboots int, cause error) error {
	n := int32(code)
	record := model.ExitRecord{
		Record:     model.NewRecord(),
		ExitStatus: &n,
		StoppedAt:  uint64(time.Now().Unix()),
		Reason:     model.ExitError,
		Reboots:    reboots,
	}
	switch {
	case errors.Is(cause, errTPM):
		record.Reason = model.ExitTPM
	case errors.Is(cause, errLoaderStopped):
		record.ExitStatus, record.Reason = nil, model.ExitPoweroff
	}
	return store.Write(o.Status, record)
}

func finish(o Options, cmd *exec.Cmd, r *reasons, reboots int) (int, error) {
	command := o.Command
	record := model.ExitRecord{Record: model.NewRecord(), StoppedAt: uint64(time.Now().Unix())}
	code := cmd.ProcessState.ExitCode()
	if code >= 0 {
		n := int32(code)
		record.ExitStatus = &n
	} else if w, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok {
		n := int32(w.Signal())
		record.Signal = &n
		code = 128 + int(n)
	}
	switch {
	case r.tpmExited:
		record.Reason = model.ExitTPM
	case record.Signal != nil:
		record.Reason = model.ExitSignal
	case command[0] == BhyveProgram:
		record.Reason = model.BhyveExitReason(*record.ExitStatus)
	case o.QMPEvents != "":
		shutdown, panicked := r.get()
		record.Reason = qemuReason(shutdown, panicked, code)
	}
	record.Reboots = reboots
	if e := store.Write(o.Status, record); e != nil {
		return 125, e
	}
	return code, nil
}
