// Package supervisor forwards signals to a hypervisor child and durably
// records how it exited.
package supervisor

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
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

// Programs are the only commands the supervisor executes.
func Programs() []string { return append([]string{BhyveProgram}, config.QEMUPrograms...) }

// Options configure one supervised hypervisor.
type Options struct {
	// Status is the durable exit record path.
	Status string
	// QMPEvents is an optional QEMU QMP socket used only to learn why the
	// guest stopped.
	QMPEvents string
	// Reboots is how many guest reboots continue the VM, so a guest can
	// reboot into a kernel it installed; later reboots end it.
	Reboots int
	Command []string
}

func Run(o Options) (int, error) {
	if len(o.Command) == 0 || !slices.Contains(Programs(), o.Command[0]) {
		return 125, fmt.Errorf("supervisor only executes %s", strings.Join(Programs(), ", "))
	}
	if o.QMPEvents != "" && o.Command[0] == BhyveProgram {
		return 125, fmt.Errorf("QMP events apply only to QEMU")
	}
	if o.Reboots < 0 || o.Reboots > 3 || (o.Reboots > 0 && o.Command[0] != BhyveProgram && o.QMPEvents == "") {
		return 125, fmt.Errorf("reboots must be 0 to 3, and QEMU reboots need QMP events")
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
	reboots  int
	allowed  int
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
		case "SHUTDOWN":
			var d qmp.Shutdown
			if json.Unmarshal(e.Data, &d) == nil {
				r.shutdown = d.Reason
			}
		case "GUEST_PANICKED":
			r.panicked = true
		case "RESET":
			var d struct {
				Guest bool `json:"guest"`
			}
			// QEMU starts with reboot=reset while reboots are allowed; once
			// they are used, a guest reboot ends the VM again.
			if json.Unmarshal(e.Data, &d) == nil && d.Guest && r.reboots < r.allowed {
				r.reboots++
				if r.reboots == r.allowed {
					_, _ = c.Execute(ctx, "set-action", map[string]any{"reboot": "shutdown"})
				}
			}
		}
		r.mu.Unlock()
	}
}

// qemuReason maps a QMP SHUTDOWN reason to a portable exit reason.
func qemuReason(shutdown string, panicked bool, code int) string {
	switch shutdown {
	case "guest-shutdown":
		return model.ExitPoweroff
	case "guest-reset":
		return model.ExitReboot
	case "guest-panic":
		return model.ExitPanic
	case "host-qmp-quit":
		if panicked {
			return model.ExitPanic
		}
		return model.ExitForced
	case "host-signal":
		return model.ExitSignal
	case "host-qmp-system-reset":
		// With reboot=shutdown QEMU ends on a reset, as bhyve does.
		return model.ExitReboot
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
	command := o.Command
	bhyveReboots := 0
	for {
		code, cmd, r, e := runOnce(ctx, o, signals)
		if e != nil {
			return code, e
		}
		// bhyve exits with status 0 when its guest reboots; rerun it while
		// reboots are allowed.
		if command[0] == BhyveProgram && cmd.ProcessState.ExitCode() == 0 && bhyveReboots < o.Reboots {
			bhyveReboots++
			continue
		}
		return finish(o, cmd, r, bhyveReboots)
	}
}

func runOnce(ctx context.Context, o Options, signals <-chan os.Signal) (int, *exec.Cmd, *reasons, error) {
	command := o.Command
	cmd := exec.CommandContext(ctx, command[0], command[1:]...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if e := cmd.Start(); e != nil {
		return 125, nil, nil, e
	}
	watchCtx, stopWatch := context.WithCancel(ctx)
	defer stopWatch()
	r := &reasons{allowed: o.Reboots}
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
				_ = cmd.Process.Signal(s)
			}
		}
	}()
	e := cmd.Wait()
	close(done)
	<-forwarded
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

func finish(o Options, cmd *exec.Cmd, r *reasons, bhyveReboots int) (int, error) {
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
	case record.Signal != nil:
		record.Reason = model.ExitSignal
	case command[0] == BhyveProgram:
		record.Reason = model.BhyveExitReason(*record.ExitStatus)
	case o.QMPEvents != "":
		shutdown, panicked := r.get()
		record.Reason = qemuReason(shutdown, panicked, code)
	}
	r.mu.Lock()
	record.Reboots = bhyveReboots + r.reboots
	r.mu.Unlock()
	if e := store.Write(o.Status, record); e != nil {
		return 125, e
	}
	return code, nil
}
