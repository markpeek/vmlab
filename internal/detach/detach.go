// Package detach starts a helper as a session leader with its output in a log
// file, replacing daemon(8) so helpers start the same way on FreeBSD and Linux.
package detach

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
)

// Flag is the argument that asks a helper to detach itself.
const Flag = "--detach"

// Start re-executes program with args, which must not contain Flag, in a new
// session whose standard input is /dev/null and whose output is appended to
// output. It records the child's PID in pidfile, replacing any stale file,
// and returns once the child has started. The child is not waited for; it is
// reparented to init when the caller exits.
func Start(program string, args []string, pidfile, output string) (err error) {
	if !filepath.IsAbs(program) || !filepath.IsAbs(pidfile) || !filepath.IsAbs(output) {
		return fmt.Errorf("detach paths must be absolute")
	}
	for _, a := range args {
		if a == Flag {
			return fmt.Errorf("detached child must not detach again")
		}
	}
	null, err := os.Open(os.DevNull)
	if err != nil {
		return err
	}
	defer func() { _ = null.Close() }()
	out, err := os.OpenFile(output, os.O_CREATE|os.O_WRONLY|os.O_APPEND|syscall.O_NOFOLLOW, 0640)
	if err != nil {
		return err
	}
	defer func() { _ = out.Close() }()
	cmd := exec.Command(program, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = null, out, out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err = cmd.Start(); err != nil {
		return err
	}
	pid := cmd.Process.Pid
	defer func() {
		if err != nil {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		}
	}()
	if err = writePID(pidfile, pid); err != nil {
		return err
	}
	return cmd.Process.Release()
}

// writePID atomically replaces pidfile so a reader never sees a partial PID.
func writePID(pidfile string, pid int) error {
	f, err := os.CreateTemp(filepath.Dir(pidfile), ".pid-*")
	if err != nil {
		return err
	}
	defer func() { _ = f.Close(); _ = os.Remove(f.Name()) }()
	if err = f.Chmod(0640); err != nil {
		return err
	}
	if _, err = f.WriteString(strconv.Itoa(pid) + "\n"); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), pidfile)
}

// Split removes Flag and its --pidfile and --output operands from a helper's
// arguments. It reports whether Flag was present; when it was, both operands
// are required.
func Split(args []string) (rest []string, detach bool, pidfile, output string, err error) {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			rest = append(rest, args[i:]...)
			break
		}
		switch arg {
		case "--output", "--pidfile":
			if i+1 >= len(args) {
				return nil, false, "", "", fmt.Errorf("%s requires a value", arg)
			}
			if arg == "--pidfile" {
				pidfile = args[i+1]
			} else {
				output = args[i+1]
			}
			i++
			continue
		case Flag:
			detach = true
			continue
		}
		rest = append(rest, arg)
	}
	if detach && (pidfile == "" || output == "") {
		return nil, false, "", "", errors.New("--detach requires --pidfile and --output")
	}
	if !detach && (pidfile != "" || output != "") {
		return nil, false, "", "", errors.New("--pidfile and --output require --detach")
	}
	return rest, detach, pidfile, output, nil
}

// Self returns the absolute path to re-execute the running helper. The
// controller always starts helpers by absolute path, so argv[0] names the
// installed file that its process identity checks expect.
func Self() (string, error) {
	if filepath.IsAbs(os.Args[0]) {
		return os.Args[0], nil
	}
	return os.Executable()
}

// Main handles detaching for a helper's main function. When the arguments ask
// for detaching it starts the detached copy and returns true; the caller then
// exits successfully. Otherwise it returns the arguments to run in-process.
func Main(args []string) (rest []string, detached bool, err error) {
	rest, detach, pidfile, output, err := Split(args)
	if err != nil || !detach {
		return rest, false, err
	}
	self, err := Self()
	if err != nil {
		return nil, false, err
	}
	return nil, true, Start(self, rest, pidfile, output)
}
