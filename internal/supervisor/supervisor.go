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
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("bhyveload: %w", err)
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
	return slices.Concat([]string{BhyveProgram}, config.QEMUPrograms, config.EmulatorPrograms[model.AMD64], config.EmulatorPrograms[model.ARM64])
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
	// FirmwareResets is how many unmarked guest reboots continue the VM:
	// 1 for the start that creates the VM's UEFI variable store, whose first
	// boot writes boot entries and may reset to use them (shim's fallback
	// loader does when a TPM is present). Later starts have the entries.
	FirmwareResets int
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

func Run(opts Options) (int, error) {
	if len(opts.Command) == 0 || !slices.Contains(Programs(), opts.Command[0]) {
		return 125, fmt.Errorf("supervisor only executes %s", strings.Join(Programs(), ", "))
	}
	if opts.QMPEvents != "" && opts.Command[0] == BhyveProgram {
		return 125, fmt.Errorf("QMP events apply only to QEMU")
	}
	if opts.Reboots < 0 || opts.Reboots > 3 || (opts.Reboots > 0) != (opts.RebootDisk != "") || (opts.RebootDisk != "" && !filepath.IsAbs(opts.RebootDisk)) {
		return 125, fmt.Errorf("reboots must be 0 to 3 and need an absolute --reboot-disk")
	}
	if opts.FirmwareResets < 0 || opts.FirmwareResets > 1 {
		return 125, fmt.Errorf("firmware resets must be 0 or 1")
	}
	if (opts.Reboots > 0 || opts.FirmwareResets > 0) && opts.Command[0] != BhyveProgram && opts.QMPEvents == "" {
		return 125, fmt.Errorf("QEMU reboots need QMP events to recognize a guest reboot")
	}
	if opts.Loader != nil {
		if opts.Command[0] != BhyveProgram {
			return 125, fmt.Errorf("the loader applies only to bhyve")
		}
		if err := opts.Loader.validate(); err != nil {
			return 125, err
		}
	}
	if opts.TPM != nil {
		if !slices.Contains(config.SwtpmPrograms, opts.TPM.Program) {
			return 125, fmt.Errorf("supervisor only runs swtpm from %s", strings.Join(config.SwtpmPrograms, ", "))
		}
		if err := opts.TPM.validate(); err != nil {
			return 125, err
		}
	}
	// A marker left by an earlier run never allows a reboot in this one.
	if opts.RebootDisk != "" {
		if _, err := takeRebootMarker(opts.RebootDisk); err != nil {
			return 125, err
		}
	}
	signals := make(chan os.Signal, 8)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	defer signal.Stop(signals)
	return runChild(context.Background(), opts, signals)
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

// restarts counts the reboots that continued a VM.
type restarts struct{ marked, firmware int }

func runChild(ctx context.Context, opts Options, signals <-chan os.Signal) (int, error) {
	var count restarts
	for {
		code, cmd, r, err := runOnce(ctx, opts, signals)
		if errors.Is(err, errLoaderStopped) {
			return 0, recordFailure(opts, code, count, err)
		}
		if err != nil {
			return code, errors.Join(err, recordFailure(opts, code, count, err))
		}
		rerun, marked, err := allowReboot(opts, cmd, r, count)
		if err != nil {
			// The hypervisor did exit: record how, so the VM's status says
			// why it stopped, as well as why it wasn't restarted.
			code, recordErr := finish(opts, cmd, r, count)
			return code, errors.Join(fmt.Errorf("reading the reboot marker: %w", err), recordErr)
		}
		switch {
		case rerun && marked:
			count.marked++
			continue
		case rerun:
			count.firmware++
			continue
		}
		return finish(opts, cmd, r, count)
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

// allowReboot decides whether to start the hypervisor again after the guest
// rebooted: for a reboot the guest marked, while an allowed one remains, or
// for an unmarked one while a firmware reset remains. marked says which.
// A rebooted guest that isn't continued is explained on stderr, which is
// hypervisor.log.
func allowReboot(opts Options, cmd *exec.Cmd, r *reasons, used restarts) (rerun, marked bool, err error) {
	shutdown, _ := r.get()
	r.mu.Lock()
	stopped := r.stopRequested
	r.mu.Unlock()
	if r.tpmExited || stopped || cmd.ProcessState.ExitCode() < 0 || !guestRebooted(opts.Command[0], cmd.ProcessState.ExitCode(), shutdown) {
		return false, false, nil
	}
	if used.marked < opts.Reboots {
		if marked, err = takeRebootMarker(opts.RebootDisk); err != nil || marked {
			return marked, marked, err
		}
	}
	if used.firmware < opts.FirmwareResets {
		_, _ = fmt.Fprintln(os.Stderr, "vmlab-supervise: continuing after an unmarked reset while the new UEFI variable store gets its boot entries")
		return true, false, nil
	}
	_, _ = fmt.Fprintf(os.Stderr, "vmlab-supervise: the guest rebooted without a reboot marker (%d of %d marked reboots used), so the VM ends\n", used.marked, opts.Reboots)
	return false, false, nil
}

func runOnce(ctx context.Context, opts Options, signals <-chan os.Signal) (int, *exec.Cmd, *reasons, error) {
	command := opts.Command
	r := &reasons{}
	if opts.Loader != nil {
		if err := opts.Loader.load(ctx, command[len(command)-1], signals); err != nil {
			return 125, nil, nil, err
		}
	}
	var tpm *tpmProcess
	if opts.TPM != nil {
		var err error
		if tpm, err = startTPM(*opts.TPM); err != nil {
			return 125, nil, nil, err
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
	if err := cmd.Start(); err != nil {
		return 125, nil, nil, err
	}
	watchCtx, stopWatch := context.WithCancel(ctx)
	defer stopWatch()
	watched := make(chan struct{})
	if opts.QMPEvents != "" {
		go func() { defer close(watched); r.watch(watchCtx, opts.QMPEvents) }()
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
	err := cmd.Wait()
	close(done)
	<-forwarded
	if tpm != nil && tpm.failed() {
		r.mu.Lock()
		r.tpmExited = true
		r.mu.Unlock()
	}
	if err != nil {
		if _, ok := err.(*exec.ExitError); !ok {
			return 125, nil, nil, err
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
func recordFailure(opts Options, code int, count restarts, cause error) error {
	status := int32(code)
	record := model.ExitRecord{
		Record:         model.NewRecord(),
		ExitStatus:     &status,
		StoppedAt:      uint64(time.Now().Unix()),
		Reason:         model.ExitError,
		Reboots:        count.marked,
		FirmwareResets: count.firmware,
	}
	switch {
	case errors.Is(cause, errTPM):
		record.Reason = model.ExitTPM
	case errors.Is(cause, errLoaderStopped):
		record.ExitStatus, record.Reason = nil, model.ExitPoweroff
	}
	return store.Write(opts.Status, record)
}

func finish(opts Options, cmd *exec.Cmd, r *reasons, count restarts) (int, error) {
	command := opts.Command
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
	case opts.QMPEvents != "":
		shutdown, panicked := r.get()
		record.Reason = qemuReason(shutdown, panicked, code)
	}
	record.Reboots, record.FirmwareResets = count.marked, count.firmware
	if err := store.Write(opts.Status, record); err != nil {
		return 125, err
	}
	return code, nil
}
