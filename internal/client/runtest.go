package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"vmlab/internal/model"
	"vmlab/internal/protocol"
)

// Test outcomes, in summary.json and the exit status of run test.
const (
	testFailed   = "failed"
	testPanicked = "panicked"
	testPassed   = "passed"
	testRebooted = "rebooted"
	testStopped  = "stopped"
	testTimeout  = "timeout"
)

// crashMarks start the console lines of a guest kernel crash: FreeBSD's
// panic, and Linux's panic and oopses. An oops on a kdump guest goes
// straight to the crash kernel without printing "Kernel panic".
var crashMarks = []string{"panic: ", "Kernel panic", "Oops:", "BUG: ", "general protection fault"}

// rebootedMark is what the status poll prints when the guest booted again
// since the test started, so its command can't finish.
const rebootedMark = "vmlab-test-rebooted"

// bootID prints an identifier that changes with every guest boot: Linux's
// boot_id, or FreeBSD's kern.boot_id in hex. FreeBSD releases without
// kern.boot_id fall back to the boot time, which a clock step also changes.
const bootID = "{ cat /proc/sys/kernel/random/boot_id 2>/dev/null || sysctl -nx kern.boot_id 2>/dev/null || sysctl -n kern.boottime; }"

const (
	// testRoot holds each test's wrapper, output and status in the guest.
	testRoot = "/var/tmp/vmlab-test"
	// testPoll is how often run test looks for the status and the VM.
	testPoll = 5 * time.Second
	// testReady bounds starting the VM and waiting for its SSH server.
	testReady = 5 * time.Minute
	// serialTail is how much of the serial log a test keeps and searches
	// for a panic.
	serialTail = 20000
	// panicGrace is how long a VM whose serial log shows a panic may take
	// to write its dump and stop before run test reports it hung.
	panicGrace = 2 * time.Minute
	// kdumpWait bounds waiting for a kdump guest's crash kernel.
	kdumpWait = time.Minute
	// emulationFactor stretches testReady and panicGrace for an emulated
	// VM, which boots and writes its dump several times slower.
	emulationFactor = 4
)

// patience is limit, or emulationFactor times it when QEMU emulates vm's
// guest.
func patience(vm model.VM, limit time.Duration) time.Duration {
	if vm.Emulated {
		return emulationFactor * limit
	}
	return limit
}

// proxyVariables are cleared for a test unless --keep-proxy: tests' own
// connections, such as fetch in a jail, must not go through the proxy.
var proxyVariables = []string{"http_proxy", "https_proxy", "HTTP_PROXY", "HTTPS_PROXY", "no_proxy", "NO_PROXY", "ftp_proxy", "FTP_PROXY"}

// testSummary is summary.json, and the output of run test --json.
type testSummary struct {
	// The test.
	VM      string   `json:"vm"`
	ID      string   `json:"id"`
	Command string   `json:"command"`
	Kernel  string   `json:"kernel,omitempty"`
	Network string   `json:"network,omitempty"`
	Results []string `json:"results,omitempty"`

	// Its outcome.
	Outcome    string `json:"outcome"`
	ExitStatus *int   `json:"exit_status,omitempty"`
	Detail     string `json:"detail,omitempty"`
	Run        string `json:"run,omitempty"`
	Analysis   string `json:"analysis,omitempty"`
	Output     string `json:"output"`
	Started    string `json:"started"`
	Seconds    int64  `json:"seconds"`
	// Problems are steps that failed after the outcome was known, such as
	// a result that couldn't be pulled; warnings are about the guest, such
	// as a crash kernel that isn't loaded.
	Problems []string `json:"problems,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
}

// testOptions are run test's flags.
type testOptions struct {
	results   []string
	output    string
	timeout   time.Duration
	keepProxy bool
	noCollect bool
	analyze   bool
}

// tester runs one test. Its functions are replaced in tests.
type tester struct {
	status  func(context.Context) (model.VM, error)
	start   func(context.Context) error
	ready   func(ctx context.Context, limit time.Duration) error
	ssh     func(ctx context.Context, vm model.VM, stdin string, command ...string) (stdout string, err error)
	pull    func(ctx context.Context, vm model.VM, guest, local string) error
	serial  func(context.Context) ([]string, error)
	collect func(context.Context) (string, error)
	analyze func(context.Context) (string, error)
	now     func() time.Time
	sleep   func(context.Context, time.Duration)
	// progress gets one line per step, for people.
	progress io.Writer
}

// testID names a test's directory in the guest, from its start time.
func testID(at time.Time) string {
	return at.UTC().Format("20060102-150405.000")
}

// statusCommand is the shell text, read by sh -s in the guest, that prints
// the test's exit status once it has one, or rebootedMark once the guest
// has booted again since the test started. It goes to sh, not as ssh's
// command, because root's login shell may be csh.
func statusCommand(dir string) string {
	return fmt.Sprintf(`cat %s/status 2>/dev/null || { [ "$(%s)" = "$(cat %s/boot)" ] || echo %s; }`, dir, bootID, dir, rebootedMark)
}

// testScript is the shell text, read by sh -s in the guest, that writes the
// test's wrapper and starts it detached. command is shell text, as vm ssh
// passes it. The wrapper runs in root's home directory and writes status
// only after the command ends, by rename, so a status file is complete.
func testScript(id, command string, keepProxy bool) (string, error) {
	dir := path.Join(testRoot, id)
	end := "VMLAB_TEST_END_" + strings.ReplaceAll(id, "-", "_")
	if strings.Contains(command, end) {
		return "", fmt.Errorf("the command contains %s", end)
	}
	unset := ""
	if !keepProxy {
		unset = "unset " + strings.Join(proxyVariables, " ") + "\n"
	}
	var b strings.Builder
	// mkdir without -p fails rather than reuse another test's directory.
	fmt.Fprintf(&b, "set -e\numask 022\nmkdir -p %s\nmkdir %s\n%s > %s/boot\n", testRoot, dir, bootID, dir)
	// The console lines mark the test in the serial log, for people and
	// for finding a panic during it.
	fmt.Fprintf(&b, "echo '%s' > /dev/console 2>/dev/null || true\n", testStartLine(id))
	fmt.Fprintf(&b, "cat > %s/command.sh <<'%s'\n%s\n%s\n", dir, end, command, end)
	fmt.Fprintf(&b, "cat > %s/run.sh <<'%s'\ncd || cd /\n%ssh %s/command.sh > %s/output.log 2>&1 < /dev/null\nstatus=$?\necho $status > %s/status.new\nmv %s/status.new %s/status\necho \"vmlab: test %s ended with status $status\" > /dev/console 2>/dev/null || true\n%s\n",
		dir, end, unset, dir, dir, dir, dir, dir, id, end)
	fmt.Fprintf(&b, "nohup sh %s/run.sh > /dev/null 2>&1 < /dev/null &\necho %s\n", dir, dir)
	return b.String(), nil
}

// parseStatus reads a status file's text: an exit status from 0 to 255.
func parseStatus(text string) (int, bool) {
	n, err := strconv.Atoi(strings.TrimSpace(text))
	if err != nil || n < 0 || n > 255 {
		return 0, false
	}
	return n, true
}

// testExit is run test's exit status for an outcome.
func testExit(outcome string) int {
	switch outcome {
	case testFailed:
		return 1
	case testPanicked:
		return 3
	case testPassed:
		return 0
	case testRebooted:
		return 3
	case testStopped:
		return 3
	case testTimeout:
		return 4
	}
	return 2
}

func (t tester) say(format string, args ...any) {
	if t.progress != nil {
		_, _ = fmt.Fprintf(t.progress, format+"\n", args...)
	}
}

// run starts the test, watches it to an outcome, and gathers what it left
// in dir, which it creates. An error means no outcome was reached.
func (t tester) run(ctx context.Context, name, command string, options testOptions, dir string) (testSummary, error) {
	summary := testSummary{
		VM:      name,
		Command: command,
		Results: options.results,
		Output:  dir,
	}
	// Create dir first, so a bad --output fails before the VM is started.
	if err := os.Mkdir(dir, 0750); err != nil {
		return summary, err
	}
	launched := false
	defer func() {
		if !launched {
			// Empty unless the test started; Remove leaves it otherwise.
			_ = os.Remove(dir)
		}
	}()
	vm, err := t.status(ctx)
	if err != nil {
		return summary, err
	}
	if vm.Phase != model.Running {
		t.say("starting VM %s", name)
		if err = t.start(ctx); err != nil {
			return summary, err
		}
	}
	if err = t.ready(ctx, patience(vm, testReady)); err != nil {
		return summary, err
	}
	if vm, err = t.status(ctx); err != nil {
		return summary, err
	}
	summary.Kernel, summary.Network = kernelLabel(vm), vm.Network
	if vm.DumpMethodName() == model.DumpKdump {
		if warning := t.kdumpReady(ctx, vm); warning != "" {
			t.say("warning: %s", warning)
			summary.Warnings = append(summary.Warnings, warning)
		}
	}
	started := t.now()
	summary.ID, summary.Started = testID(started), started.UTC().Format(time.RFC3339)
	script, err := testScript(summary.ID, command, options.keepProxy)
	if err != nil {
		return summary, err
	}
	if _, err = t.ssh(ctx, vm, script, "sh", "-s"); err != nil {
		return summary, fmt.Errorf("starting the test in VM %s: %w", name, err)
	}
	launched = true
	guestDir := path.Join(testRoot, summary.ID)
	t.say("test %s started in VM %s (%s)", summary.ID, name, guestDir)
	if err = t.watch(ctx, name, guestDir, started, patience(vm, panicGrace), options, &summary); err != nil {
		return summary, err
	}
	summary.Seconds = int64(t.now().Sub(started).Seconds())
	t.gather(ctx, vm, &summary, options)
	return summary, nil
}

// watch polls the VM and the test's status until the test has an
// outcome, which it records in summary. grace is how long a VM whose serial
// log shows a panic may run before it is reported hung.
func (t tester) watch(ctx context.Context, name, guestDir string, started time.Time, grace time.Duration, options testOptions, summary *testSummary) error {
	var unreachableSince, panicSeen time.Time
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		current, err := t.status(ctx)
		if err != nil {
			return err
		}
		// A reboot ends the VM on both hypervisors. Without a crash in
		// the serial log since the test started, it was the test's own;
		// so is a power-off, or a stop from outside the test.
		if current.Phase != model.Running && current.GuestState != model.GuestPanicked {
			started, panicked := t.serialScan(ctx, testStartLine(summary.ID))
			switch {
			case panicked:
			case current.ExitReason == model.ExitReboot && started:
				summary.Outcome = testRebooted
				summary.Detail = fmt.Sprintf("VM %s's guest rebooted during the test, which stopped the VM; its output so far stays in %s until the VM is started again", name, guestDir)
				return nil
			case current.ExitReason != "" && current.ExitReason != model.ExitReboot && current.ExitReason != model.ExitCrash && current.ExitReason != model.ExitPanic:
				summary.Outcome = testStopped
				summary.Detail = fmt.Sprintf("VM %s stopped during the test (%s) with no crash on its console; its output so far stays in %s until the VM is started again", name, current.ExitReason, guestDir)
				return nil
			}
		}
		if current.Phase != model.Running || current.GuestState == model.GuestPanicked {
			summary.Outcome = testPanicked
			summary.Detail = fmt.Sprintf("VM %s is %s", name, current.Phase)
			if current.GuestState == model.GuestPanicked {
				summary.Detail = fmt.Sprintf("VM %s has panicked and is paused for inspection; run collect saves its memory and stops it", name)
			} else if current.ExitReason != "" {
				summary.Detail += ": " + current.ExitReason
			}
			return nil
		}
		out, sshErr := t.ssh(ctx, current, statusCommand(guestDir), "sh", "-s")
		code, done := parseStatus(out)
		switch {
		case sshErr == nil && strings.TrimSpace(out) == rebootedMark:
			summary.Outcome = testRebooted
			summary.Detail = fmt.Sprintf("VM %s's guest booted again during the test; if it panicked, stop the VM and run collect", name)
			return nil
		case sshErr == nil && done:
			summary.ExitStatus = &code
			summary.Outcome = testFailed
			if code == 0 {
				summary.Outcome = testPassed
			}
			return nil
		case sshErr == nil:
			unreachableSince = time.Time{}
		case unreachableSince.IsZero():
			unreachableSince = t.now()
		}
		// A guest that stops answering may have panicked without stopping:
		// with DDB, or with no dump to write and nothing to reboot it. A dump
		// in progress stops the VM within panicGrace.
		if sshErr != nil && panicSeen.IsZero() && t.serialPanic(ctx, testStartLine(summary.ID)) {
			panicSeen = t.now()
		}
		if !panicSeen.IsZero() && t.now().Sub(panicSeen) >= grace {
			summary.Outcome = testPanicked
			summary.Detail = fmt.Sprintf("VM %s's guest panicked (see serial.log) and is still running; inspect it with vm console, or run vm stop --force %s, then run collect if it wrote a dump", name, name)
			return nil
		}
		if options.timeout > 0 && t.now().Sub(started) >= options.timeout {
			summary.Outcome = testTimeout
			summary.Detail = "the command is still running"
			if !unreachableSince.IsZero() {
				summary.Detail = fmt.Sprintf("the guest hasn't answered SSH for %s", t.now().Sub(unreachableSince).Round(time.Second))
			}
			return nil
		}
		t.sleep(ctx, testPoll)
	}
}

// testStartLine is what a test writes to the guest's console as it
// starts, so the serial log shows where it began.
func testStartLine(id string) string {
	return "vmlab: test " + id + " started"
}

// serialPanic reports whether the serial log shows a guest panic after the
// line start: FreeBSD's "panic: " or Linux's "Kernel panic". Without start
// in the log, it can't tell a panic during the test from an earlier one.
func (t tester) serialPanic(ctx context.Context, start string) bool {
	_, panicked := t.serialScan(ctx, start)
	return panicked
}

// serialScan reports whether the serial log has the line start, and
// whether a guest panic follows it.
func (t tester) serialScan(ctx context.Context, start string) (started, panicked bool) {
	lines, err := t.serial(ctx)
	if err != nil {
		return false, false
	}
	begin := -1
	for i, line := range lines {
		if strings.Contains(line, start) {
			begin = i
		}
	}
	if begin < 0 {
		return false, false
	}
	for _, line := range lines[begin+1:] {
		for _, mark := range crashMarks {
			if strings.Contains(line, mark) {
				return true, true
			}
		}
	}
	return true, false
}

// kdumpReady waits for a kdump guest's crash kernel, which its boot loads
// after SSH starts; a panic before then leaves no dump. It reports a
// warning when the crash kernel never loads.
func (t tester) kdumpReady(ctx context.Context, vm model.VM) string {
	deadline := t.now().Add(kdumpWait)
	for {
		out, err := t.ssh(ctx, vm, "", "cat /sys/kernel/kexec_crash_loaded 2>/dev/null || echo 0")
		if err == nil && strings.TrimSpace(out) == "1" {
			return ""
		}
		if ctx.Err() != nil || !t.now().Before(deadline) {
			return fmt.Sprintf("VM %s's crash kernel isn't loaded (/sys/kernel/kexec_crash_loaded), so a panic won't leave a dump; install and enable kdump-tools in the template", vm.Name)
		}
		t.sleep(ctx, testPoll)
	}
}

// gather saves what the test left: the guest's files while it runs, the
// serial log, and on a panic the collected run.
func (t tester) gather(ctx context.Context, vm model.VM, summary *testSummary, options testOptions) {
	problem := func(format string, args ...any) {
		summary.Problems = append(summary.Problems, fmt.Sprintf(format, args...))
	}
	guestDir := path.Join(testRoot, summary.ID)
	if summary.Outcome == testRebooted || summary.Outcome == testStopped {
		// The output so far survives a reboot, but not a status. A VM
		// the reboot or a power-off stopped keeps it until it starts
		// again.
		if current, err := t.status(ctx); err == nil && current.Phase == model.Running {
			if err = t.pull(ctx, vm, guestDir+"/output.log", filepath.Join(summary.Output, "output.log")); err != nil {
				problem("pulling output.log: %v", err)
			}
		}
	} else if summary.Outcome != testPanicked {
		for _, file := range []string{"output.log", "status"} {
			if err := t.pull(ctx, vm, guestDir+"/"+file, filepath.Join(summary.Output, file)); err != nil && (file != "status" || summary.Outcome != testTimeout) {
				problem("pulling %s: %v", file, err)
			}
		}
		if len(options.results) > 0 {
			results := filepath.Join(summary.Output, "results")
			if err := os.Mkdir(results, 0750); err != nil {
				problem("%v", err)
			}
			for _, result := range options.results {
				if err := t.pull(ctx, vm, result, results); err != nil {
					problem("pulling %s: %v", result, err)
				}
			}
		}
	}
	if lines, err := t.serial(ctx); err != nil {
		problem("reading the serial log: %v", err)
	} else if err = os.WriteFile(filepath.Join(summary.Output, "serial.log"), []byte(strings.Join(lines, "\n")+"\n"), 0640); err != nil {
		problem("%v", err)
	}
	if summary.Outcome != testPanicked || options.noCollect {
		return
	}
	// Collect only a VM that has stopped, its dump written. A panicked
	// guest that still runs may be wanted live, for DDB or GDB, and
	// collecting a paused one (guest-memory) would stop it.
	if current, err := t.status(ctx); err != nil || current.Phase == model.Running {
		return
	}
	t.say("collecting the run of VM %s", vm.Name)
	run, err := t.collect(ctx)
	if err != nil {
		problem("run collect: %v", err)
		return
	}
	summary.Run = run
	if !options.analyze {
		return
	}
	t.say("analyzing the run of VM %s", vm.Name)
	if summary.Analysis, err = t.analyze(ctx); err != nil {
		problem("run analyze: %v", err)
	}
}

// writeSummary saves summary.json in the test's output directory.
func writeSummary(summary testSummary) error {
	f, err := os.OpenFile(filepath.Join(summary.Output, "summary.json"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0640)
	if err != nil {
		return err
	}
	if err = encodeSummary(f, summary); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// encodeSummary writes summary as indented JSON, leaving the command's
// shell text readable.
func encodeSummary(w io.Writer, summary testSummary) error {
	encoder := json.NewEncoder(w)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	return encoder.Encode(summary)
}

// renderTest prints the outcome for people: a line with the outcome, the
// detail indented below it, then where things are.
func renderTest(w io.Writer, summary testSummary) error {
	line := fmt.Sprintf("test %s: %s", summary.VM, summary.Outcome)
	if summary.ExitStatus != nil {
		line += fmt.Sprintf(" (exit status %d)", *summary.ExitStatus)
	}
	lines := []string{line + fmt.Sprintf(" after %s", time.Duration(summary.Seconds)*time.Second)}
	if summary.Detail != "" {
		lines = append(lines, "  "+printable(summary.Detail))
	}
	lines = append(lines, "output: "+summary.Output)
	if summary.Run != "" {
		lines = append(lines, "run collected: "+summary.Run)
	}
	if summary.Analysis != "" {
		lines = append(lines, "analysis: "+summary.Analysis)
	}
	for _, warning := range summary.Warnings {
		lines = append(lines, "warning: "+printable(warning))
	}
	for _, problem := range summary.Problems {
		lines = append(lines, "problem: "+printable(problem))
	}
	_, err := fmt.Fprintln(w, strings.Join(lines, "\n"))
	return err
}

// newTester runs a test through the controller socket and ssh.
func newTester(socket, name string, remote Remote, progress io.Writer) tester {
	call := func(ctx context.Context, operation protocol.Operation, out any) error {
		response, err := RPC(ctx, socket, protocol.Request{
			Version:   protocol.Version,
			Operation: operation,
			Name:      name,
			Lines:     serialTail,
		})
		if err == nil && !response.OK {
			err = errors.New(response.Message)
		}
		if err == nil && out != nil {
			err = json.Unmarshal(response.Data, out)
		}
		return err
	}
	waiting := newWaiter(socket, name, remote)
	return tester{
		status: func(ctx context.Context) (vm model.VM, err error) {
			err = call(ctx, protocol.VMStatus, &vm)
			return vm, err
		},
		start: func(ctx context.Context) error { return call(ctx, protocol.VMStart, nil) },
		ready: func(ctx context.Context, limit time.Duration) error {
			_, err := waiting.wait(ctx, true, limit)
			return err
		},
		ssh: func(ctx context.Context, vm model.VM, stdin string, command ...string) (string, error) {
			program, args, err := RemoteArgs("ssh", vm, remote, command)
			if err != nil {
				return "", err
			}
			attempt, cancel := context.WithTimeout(ctx, sshAttempt)
			defer cancel()
			var stdout, stderr bytes.Buffer
			child := exec.CommandContext(attempt, program, args...)
			child.Stdin = strings.NewReader(stdin)
			child.Stdout, child.Stderr = &stdout, &stderr
			if err = child.Run(); err != nil {
				if text := strings.TrimSpace(stderr.String()); text != "" {
					err = fmt.Errorf("%w: %s", err, text)
				}
			}
			return stdout.String(), err
		},
		pull: func(ctx context.Context, vm model.VM, guest, local string) error {
			copying := remote
			copying.Recursive = true
			program, args, err := RemoteArgs("pull", vm, copying, []string{guest, local})
			if err != nil {
				return err
			}
			out, err := exec.CommandContext(ctx, program, args...).CombinedOutput()
			if err != nil {
				if text := strings.TrimSpace(string(out)); text != "" {
					err = fmt.Errorf("%w: %s", err, text)
				}
			}
			return err
		},
		serial: func(ctx context.Context) ([]string, error) {
			var logs map[string][]string
			err := call(ctx, protocol.VMLogs, &logs)
			return logs["serial"], err
		},
		collect: func(ctx context.Context) (run string, err error) {
			err = call(ctx, protocol.RunCollect, &run)
			return run, err
		},
		analyze: func(ctx context.Context) (analysis string, err error) {
			err = call(ctx, protocol.RunAnalyze, &analysis)
			return analysis, err
		},
		now:      waiting.now,
		sleep:    waiting.sleep,
		progress: progress,
	}
}

func runTestCommand(socket *string, jsonOutput *bool) *cobra.Command {
	var remote Remote
	var connectTimeout uint16
	var options testOptions
	cmd := &cobra.Command{
		Use:   "test NAME -- COMMAND...",
		Short: "Run a command in a VM to completion, pull its results, and collect the run if the guest panics",
		Long: `Run a command in a VM to completion, pull its results, and collect the run if the guest panics.

COMMAND is shell text run in the guest as root, as vm ssh runs it, detached
from the SSH session. Exit status: 0 passed, 1 failed (the command's status
was not zero), 2 a vmlab error or a result that couldn't be saved, 3
panicked, rebooted or stopped, 4 timed out.`,
		// The arguments are checked in run, so that a mistake in them
		// exits 2 like every other vmlab error, not 1 as a failed test.
		Args: cobra.ArbitraryArgs,
	}
	remoteFlags(cmd, &remote, &connectTimeout)
	f := cmd.Flags()
	f.StringArrayVar(&options.results, "result", nil, "Guest file or directory to pull into the output directory's results/ (repeatable)")
	f.StringVar(&options.output, "output", "", "Directory for the results, which must not exist (default ./NAME-test-YYYYmmdd-HHMMSS)")
	f.DurationVar(&options.timeout, "timeout", time.Hour, "Stop waiting after this long and leave the VM running; 0 waits forever")
	f.BoolVar(&options.keepProxy, "keep-proxy", false, "Keep the proxy variables, which tests otherwise run without")
	f.BoolVar(&options.noCollect, "no-collect", false, "When a panicked VM has stopped, don't collect the run")
	f.BoolVar(&options.analyze, "analyze", false, "After collecting a panicked run, analyze it")
	// run returns an ExitError for the test's outcome; any other error is
	// vmlab's, which exits 2.
	run := func(cmd *cobra.Command, args []string) error {
		if len(args) < 2 || cmd.ArgsLenAtDash() != 1 {
			return fmt.Errorf("give the VM name, then -- and the command")
		}
		if options.timeout < 0 {
			return fmt.Errorf("--timeout must not be negative")
		}
		if err := remote.resolve(cmd, connectTimeout); err != nil {
			return err
		}
		name, command := args[0], strings.Join(args[1:], " ")
		dir := options.output
		if dir == "" {
			dir = fmt.Sprintf("%s-test-%s", name, time.Now().Format("20060102-150405"))
		}
		absolute, err := filepath.Abs(dir)
		if err != nil {
			return err
		}
		progress := cmd.ErrOrStderr()
		if *jsonOutput {
			progress = nil
		}
		summary, err := newTester(*socket, name, remote, progress).run(cmd.Context(), name, command, options, absolute)
		if err != nil {
			if summary.ID != "" && cmd.Context().Err() != nil {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "vmlab: interrupted; test %s keeps running in VM %s under %s\n", summary.ID, name, testRoot)
				return &ExitError{130, err}
			}
			_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "vmlab:", err)
			return &ExitError{2, err}
		}
		if err = writeSummary(summary); err != nil {
			summary.Problems = append(summary.Problems, "writing summary.json: "+err.Error())
		}
		if *jsonOutput {
			err = encodeSummary(cmd.OutOrStdout(), summary)
		} else {
			err = renderTest(cmd.OutOrStdout(), summary)
		}
		if err != nil {
			return err
		}
		// A pass whose results couldn't all be saved isn't a clean pass.
		code := testExit(summary.Outcome)
		if code == 0 && len(summary.Problems) > 0 {
			code = 2
		}
		if code != 0 {
			return &ExitError{code, fmt.Errorf("test %s", summary.Outcome)}
		}
		return nil
	}
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		err := run(cmd, args)
		var exit *ExitError
		if err != nil && !errors.As(err, &exit) {
			_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "vmlab:", err)
			return &ExitError{2, err}
		}
		return err
	}
	return cmd
}
