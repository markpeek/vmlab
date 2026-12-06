package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"time"

	"vmlab/internal/model"
	"vmlab/internal/protocol"
)

const (
	waitInterval = 2 * time.Second
	// sshAttempt bounds one ssh run, whose banner or login can hang while a
	// guest boots.
	sshAttempt = 30 * time.Second
	// denialLimit is how long a guest may refuse the key before wait gives
	// up. A booting Linux guest can refuse it until cloud-init has run.
	denialLimit = time.Minute
)

// waiter waits for a VM. Its functions are replaced in tests.
type waiter struct {
	status  func(context.Context) (model.VM, protocol.Response, error)
	release func(context.Context, model.VM) (string, error)
	ssh     func(context.Context, model.VM) (stdout, stderr string, err error)
	// serial returns the end of the VM's serial log, for a timeout's hint.
	serial func(context.Context) ([]string, error)
	now    func() time.Time
	sleep  func(context.Context, time.Duration)
}

// wait returns once the VM runs and, with ssh, its guest accepts a command.
// When the VM's booted kernel records a release, the guest must also run
// that release, so a Linux guest that still has to reboot isn't ready.
func (w waiter) wait(ctx context.Context, ssh bool, timeout time.Duration) (protocol.Response, error) {
	start := w.now()
	var last error
	var deniedSince time.Time
	var want string
	known := false
	for {
		vm, response, err := w.status(ctx)
		switch {
		case err != nil:
			return response, err
		case vm.Phase == model.Stopped || vm.Phase == model.Collected:
			reason := ""
			if vm.ExitReason != "" {
				reason = ": " + vm.ExitReason
			}
			return response, fmt.Errorf("VM %s is %s%s", vm.Name, vm.Phase, reason)
		case vm.GuestState == model.GuestPanicked:
			return response, fmt.Errorf("VM %s has panicked", vm.Name)
		case vm.Phase != model.Running:
			last = fmt.Errorf("VM %s is %s", vm.Name, vm.Phase)
		case !ssh:
			return response, nil
		default:
			if !known {
				if want, err = w.release(ctx, vm); err != nil {
					return response, err
				}
				known = true
			}
			got, text, err := w.ssh(ctx, vm)
			switch {
			case err == nil && (want == "" || got == want):
				return response, nil
			case err == nil:
				last = fmt.Errorf("guest runs kernel %s, not %s", got, want)
				deniedSince = time.Time{}
			default:
				last = err
				if text != "" {
					last = fmt.Errorf("%s (%w)", text, err)
				}
				if !strings.Contains(text, "Permission denied") && (deniedSince.IsZero() || !penaltyDrop(text)) {
					deniedSince = time.Time{}
				} else if deniedSince.IsZero() {
					deniedSince = w.now()
				} else if w.now().Sub(deniedSince) >= denialLimit {
					return response, fmt.Errorf("the guest keeps refusing the SSH key: %w; check -i, %s or client.toml, and that the VM was created with the matching public key (vm status shows it)", last, IdentityVariable)
				}
			}
		}
		if ctx.Err() != nil {
			return response, ctx.Err()
		}
		if w.now().Sub(start)+waitInterval > timeout {
			return response, fmt.Errorf("VM %s was not ready after %s: %w%s", vm.Name, timeout, last, w.hookHint(ctx, vm, ssh))
		}
		w.sleep(ctx, waitInterval)
	}
}

// seedMarker is the line the FreeBSD guest hook prints on every boot once it
// has applied the seed.
const seedMarker = "vmlab: seed applied"

// hookHint explains a seed-provisioned FreeBSD guest that never became
// reachable and whose serial log lacks the hook's marker: the usual cause is
// a template without the vmlab rc.d hook.
func (w waiter) hookHint(ctx context.Context, vm model.VM, ssh bool) string {
	if !ssh || w.serial == nil || vm.GuestOS() != model.FreeBSD || vm.Provisioning() != model.ProvisionSeed {
		return ""
	}
	lines, err := w.serial(ctx)
	if err != nil {
		return ""
	}
	for _, line := range lines {
		if strings.Contains(line, seedMarker) {
			return ""
		}
	}
	return fmt.Sprintf("; the serial log has no %q line: does template %s have the vmlab rc.d hook (guest/freebsd/README.md)? Hooks installed before vmlab printed that line don't either", seedMarker, vm.Template)
}

// penaltyDrop reports an ssh failure that OpenSSH 9.8 and later produce once
// sshd's PerSourcePenalties, on by default, penalize the host for failed
// logins: sshd drops the connection during the key exchange. After a refused
// key it means the guest still refuses it.
func penaltyDrop(text string) bool {
	return strings.Contains(text, "Connection reset by peer") || strings.Contains(text, "Connection closed by")
}

// newWaiter waits for the named VM through the controller socket.
func newWaiter(socket, name string, remote Remote) waiter {
	call := func(ctx context.Context, operation protocol.Operation, name string, out any) (protocol.Response, error) {
		response, err := RPC(ctx, socket, protocol.Request{
			Version:   protocol.Version,
			Operation: operation,
			Name:      name,
		})
		if err == nil && !response.OK {
			err = errors.New(response.Message)
		}
		if err == nil {
			err = json.Unmarshal(response.Data, out)
		}
		return response, err
	}
	return waiter{
		status: func(ctx context.Context) (vm model.VM, r protocol.Response, err error) {
			r, err = call(ctx, protocol.VMStatus, name, &vm)
			return vm, r, err
		},
		release: func(_ context.Context, vm model.VM) (string, error) {
			if vm.Booted == nil {
				return "", nil
			}
			return vm.Booted.Release, nil
		},
		ssh: func(ctx context.Context, vm model.VM) (string, string, error) {
			program, args, err := RemoteArgs("ssh", vm, remote, []string{"uname", "-r"})
			if err != nil {
				return "", "", err
			}
			attempt, cancel := context.WithTimeout(ctx, sshAttempt)
			defer cancel()
			var stdout, stderr bytes.Buffer
			cmd := exec.CommandContext(attempt, program, args...)
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			err = cmd.Run()
			return strings.TrimSpace(stdout.String()), strings.TrimSpace(stderr.String()), err
		},
		serial: func(ctx context.Context) ([]string, error) {
			r, err := RPC(ctx, socket, protocol.Request{
				Version:   protocol.Version,
				Operation: protocol.VMLogs,
				Name:      name,
				Lines:     2000,
			})
			if err == nil && !r.OK {
				err = errors.New(r.Message)
			}
			var logs map[string][]string
			if err == nil {
				err = json.Unmarshal(r.Data, &logs)
			}
			return logs["serial"], err
		},
		now: time.Now,
		sleep: func(ctx context.Context, d time.Duration) {
			select {
			case <-ctx.Done():
			case <-time.After(d):
			}
		},
	}
}

// runWait reports the outcome: the VM's status with --json, else one line.
func runWait(ctx context.Context, w waiter, out io.Writer, jsonOutput bool, name string, ssh bool, timeout time.Duration) error {
	response, err := w.wait(ctx, ssh, timeout)
	if jsonOutput {
		if err != nil {
			response.OK, response.Message = false, err.Error()
		}
		if response.Version == 0 {
			response.Version = protocol.Version
		}
		if renderErr := render(out, true, protocol.VMStatus, response); renderErr != nil {
			return renderErr
		}
		if err != nil {
			return &ExitError{2, err}
		}
		return nil
	}
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, "VM", name, "is ready")
	return err
}
