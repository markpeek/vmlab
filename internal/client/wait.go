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
	release func(context.Context, string) (string, error)
	ssh     func(context.Context, model.VM) (stdout, stderr string, err error)
	now     func() time.Time
	sleep   func(context.Context, time.Duration)
}

// wait returns once the VM runs and, with ssh, its guest accepts a command.
// With a symbol set that records a kernel release, the guest must also run
// that release, so a Linux guest that still has to reboot isn't ready.
func (w waiter) wait(ctx context.Context, ssh bool, timeout time.Duration) (protocol.Response, error) {
	start := w.now()
	var last error
	var deniedSince time.Time
	var want string
	known := false
	for {
		vm, response, e := w.status(ctx)
		switch {
		case e != nil:
			return response, e
		case vm.Phase == model.Stopped || vm.Phase == model.Collected:
			reason := ""
			if vm.ExitReason != "" {
				reason = ": " + vm.ExitReason
			}
			return response, fmt.Errorf("VM %s is %s%s", vm.Name, vm.Phase, reason)
		case vm.GuestState == "guest-panicked":
			return response, fmt.Errorf("VM %s has panicked", vm.Name)
		case vm.Phase != model.Running:
			last = fmt.Errorf("VM %s is %s", vm.Name, vm.Phase)
		case !ssh:
			return response, nil
		default:
			if !known {
				if want, e = w.release(ctx, vm.Symbols); e != nil {
					return response, e
				}
				known = true
			}
			got, text, e := w.ssh(ctx, vm)
			switch {
			case e == nil && (want == "" || got == want):
				return response, nil
			case e == nil:
				last = fmt.Errorf("guest runs kernel %s, not %s", got, want)
				deniedSince = time.Time{}
			default:
				last = e
				if text != "" {
					last = fmt.Errorf("%s (%w)", text, e)
				}
				if !strings.Contains(text, "Permission denied") && (deniedSince.IsZero() || !penaltyDrop(text)) {
					deniedSince = time.Time{}
				} else if deniedSince.IsZero() {
					deniedSince = w.now()
				} else if w.now().Sub(deniedSince) >= denialLimit {
					return response, fmt.Errorf("the guest keeps refusing the SSH key: %w; check -i, %s or client.toml", last, IdentityVariable)
				}
			}
		}
		if ctx.Err() != nil {
			return response, ctx.Err()
		}
		if w.now().Sub(start)+waitInterval > timeout {
			return response, fmt.Errorf("VM %s was not ready after %s: %w", vm.Name, timeout, last)
		}
		w.sleep(ctx, waitInterval)
	}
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
	call := func(ctx context.Context, operation, name string, out any) (protocol.Response, error) {
		response, e := RPC(ctx, socket, protocol.Request{Version: protocol.Version, Operation: operation, Name: name})
		if e == nil && !response.OK {
			e = errors.New(response.Message)
		}
		if e == nil {
			e = json.Unmarshal(response.Data, out)
		}
		return response, e
	}
	return waiter{
		status: func(ctx context.Context) (vm model.VM, r protocol.Response, e error) {
			r, e = call(ctx, "vm_status", name, &vm)
			return vm, r, e
		},
		release: func(ctx context.Context, symbols string) (string, error) {
			var sets []model.SymbolSet
			if _, e := call(ctx, "symbols_list", "", &sets); e != nil {
				return "", e
			}
			for _, s := range sets {
				if s.Name == symbols {
					return s.Release, nil
				}
			}
			return "", nil
		},
		ssh: func(ctx context.Context, vm model.VM) (string, string, error) {
			program, args, e := RemoteArgs("ssh", vm, remote, []string{"uname", "-r"})
			if e != nil {
				return "", "", e
			}
			attempt, cancel := context.WithTimeout(ctx, sshAttempt)
			defer cancel()
			var stdout, stderr bytes.Buffer
			cmd := exec.CommandContext(attempt, program, args...)
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			e = cmd.Run()
			return strings.TrimSpace(stdout.String()), strings.TrimSpace(stderr.String()), e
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
	response, e := w.wait(ctx, ssh, timeout)
	if jsonOutput {
		if e != nil {
			response.OK, response.Message = false, e.Error()
		}
		if response.Version == 0 {
			response.Version = protocol.Version
		}
		if renderErr := render(out, true, "vm_status", response); renderErr != nil {
			return renderErr
		}
		if e != nil {
			return &ExitError{2, e}
		}
		return nil
	}
	if e != nil {
		return e
	}
	_, e = fmt.Fprintln(out, "VM", name, "is ready")
	return e
}
