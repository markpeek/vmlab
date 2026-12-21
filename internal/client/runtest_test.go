package client

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"vmlab/internal/model"
)

func TestTestScript(t *testing.T) {
	script, err := testScript("20261206-000001.840", "run-kyua -j 8 sys/netpfil > /root/out 2>&1; exit 3", false)
	if err != nil {
		t.Fatal(err)
	}
	dir := "/var/tmp/vmlab-test/20261206-000001.840"
	for _, want := range []string{
		"mkdir " + dir + "\n",
		"> " + dir + "/boot\n",
		"echo 'vmlab: test 20261206-000001.840 started' > /dev/console",
		"<<'VMLAB_TEST_END_20261206_000001.840'\nrun-kyua -j 8 sys/netpfil > /root/out 2>&1; exit 3\nVMLAB_TEST_END_20261206_000001.840\n",
		"unset http_proxy https_proxy HTTP_PROXY HTTPS_PROXY",
		"sh " + dir + "/command.sh > " + dir + "/output.log 2>&1 < /dev/null\n",
		"mv " + dir + "/status.new " + dir + "/status\n",
		"nohup sh " + dir + "/run.sh > /dev/null 2>&1 < /dev/null &\n",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("missing %q in\n%s", want, script)
		}
	}
	if kept, _ := testScript("1", "true", true); strings.Contains(kept, "unset") {
		t.Fatal("--keep-proxy still unsets the proxy")
	}
	if _, err = testScript("1", "echo\nVMLAB_TEST_END_1\nrm -rf /", false); err == nil {
		t.Fatal("a command containing the here-document's end was accepted")
	}
}

func TestParseStatus(t *testing.T) {
	for text, want := range map[string]int{"0\n": 0, "7": 7, " 255 ": 255} {
		if got, ok := parseStatus(text); !ok || got != want {
			t.Errorf("%q: %d %v", text, got, ok)
		}
	}
	for _, text := range []string{"", "256", "-1", "x", "1 2", rebootedMark} {
		if _, ok := parseStatus(text); ok {
			t.Errorf("%q parsed", text)
		}
	}
}

func TestSerialPanicAfterTheTestStarted(t *testing.T) {
	start := testStartLine("1")
	for _, tc := range []struct {
		lines []string
		want  bool
	}{
		{[]string{"panic: earlier", "login: " + start, "ok"}, false},
		{[]string{start, "login: panic: kdb_sysctl_panic"}, true},
		{[]string{start, "[  221.8] Kernel panic - not syncing: sysrq triggered crash"}, true},
		// Without the start line, an old panic can't be told apart.
		{[]string{"panic: who knows"}, false},
	} {
		c := tester{serial: func(context.Context) ([]string, error) { return tc.lines, nil }}
		if got := c.serialPanic(context.Background(), start); got != tc.want {
			t.Errorf("%q: %v", tc.lines, got)
		}
	}
}

func TestTestExit(t *testing.T) {
	for outcome, want := range map[string]int{testPassed: 0, testFailed: 1, testPanicked: 3, testRebooted: 3, testTimeout: 4, "": 2} {
		if got := testExit(outcome); got != want {
			t.Errorf("%s: %d", outcome, got)
		}
	}
}

// fakeTest is a tester whose VM and guest follow a script: phases are the
// VM's phase at each status call (the last repeats), and statuses what the
// status poll prints at each call, "" for no status yet and "fail" for a
// lost connection.
type fakeTest struct {
	phases   []model.Phase
	guest    string
	reason   string
	statuses []string
	serial   []string
	clock    time.Time
	emulated bool
	// readyLimit is how long run test waited for SSH.
	readyLimit time.Duration
	pulled     []string
	launched   string
	starts     int
	collects   int
}

// pop takes the next of a script's values; the last one repeats.
func pop[T any](list *[]T) T {
	next := (*list)[0]
	if len(*list) > 1 {
		*list = (*list)[1:]
	}
	return next
}

func (f *fakeTest) tester() tester {
	return tester{
		status: func(context.Context) (model.VM, error) {
			return model.VM{
				Name:       "t-1",
				Emulated:   f.emulated,
				Kernel:     "k",
				DumpMethod: model.DumpDisk,
				Phase:      pop(&f.phases),
				GuestState: f.guest,
				ExitReason: f.reason,
			}, nil
		},
		start: func(context.Context) error {
			f.starts++
			return nil
		},
		ready: func(_ context.Context, limit time.Duration) error {
			f.readyLimit = limit
			return nil
		},
		ssh: func(_ context.Context, _ model.VM, stdin string, command ...string) (string, error) {
			// Both the launch and the status poll are sh -s scripts, as
			// root's login shell may be csh.
			if !slices.Equal(command, []string{"sh", "-s"}) {
				return "", fmt.Errorf("ssh command %q, not sh -s", command)
			}
			if strings.Contains(stdin, "nohup") {
				f.launched = stdin
				return "", nil
			}
			out := pop(&f.statuses)
			if out == "fail" {
				return "", errors.New("connection timed out")
			}
			return out, nil
		},
		pull: func(_ context.Context, _ model.VM, guest, local string) error {
			f.pulled = append(f.pulled, guest)
			return os.WriteFile(filepath.Join(local, filepath.Base(guest)), []byte("x"), 0600)
		},
		serial: func(context.Context) ([]string, error) { return f.serial, nil },
		collect: func(context.Context) (string, error) {
			f.collects++
			return "/artifacts/t-1-5", nil
		},
		analyze: func(context.Context) (string, error) { return "/artifacts/t-1-5/kgdb.txt", nil },
		now:     func() time.Time { return f.clock },
		sleep:   func(_ context.Context, d time.Duration) { f.clock = f.clock.Add(d) },
	}
}

func TestRunTestOutcomes(t *testing.T) {
	panicked := []string{"login: " + testStartLine("20260101-000000.000"), "panic: page fault"}
	for _, tc := range []struct {
		name     string
		test     fakeTest
		outcome  string
		status   int
		detail   string
		collects int
	}{
		{"passed", fakeTest{phases: []model.Phase{model.Running}, statuses: []string{"", "", "0\n"}}, testPassed, 0, "", 0},
		{"failed", fakeTest{phases: []model.Phase{model.Running}, statuses: []string{"7"}}, testFailed, 7, "", 0},
		{"dump-disk panic", fakeTest{phases: []model.Phase{model.Running, model.Running, model.Running, model.Stopped}, statuses: []string{"", "fail"}}, testPanicked, -1, "is stopped", 1},
		{"guest-memory panic", fakeTest{
			phases:   []model.Phase{model.Running},
			guest:    "guest-panicked",
			statuses: []string{""},
		}, testPanicked, -1, "paused for inspection", 0},
		{"rebooted", fakeTest{phases: []model.Phase{model.Running}, statuses: []string{"", rebootedMark}}, testRebooted, -1, "booted again", 0},
		// A reboot stops the VM: the test's own when no panic follows
		// its start line, which says the test began.
		{"rebooted and stopped", fakeTest{
			phases:   []model.Phase{model.Running, model.Stopped},
			reason:   model.ExitReboot,
			statuses: []string{""},
			serial:   []string{"login: " + testStartLine("20260101-000000.000"), "Rebooting..."},
		}, testRebooted, -1, "rebooted during the test, which stopped the VM", 0},
		{"panicked and rebooted", fakeTest{
			phases:   []model.Phase{model.Running, model.Stopped},
			reason:   model.ExitReboot,
			statuses: []string{""},
			serial:   panicked,
		}, testPanicked, -1, "is stopped: reboot", 1},
		// A Linux oops on a kdump guest goes to the crash kernel, which
		// reboots, without printing "Kernel panic".
		{"oopsed and rebooted", fakeTest{
			phases:   []model.Phase{model.Running, model.Stopped},
			reason:   model.ExitReboot,
			statuses: []string{""},
			serial:   []string{"login: " + testStartLine("20260101-000000.000"), "BUG: kernel NULL pointer dereference, address: 0000000000000000", "Oops: 0002 [#1] PREEMPT SMP NOPTI"},
		}, testPanicked, -1, "is stopped: reboot", 1},
		// A power-off or a vm stop isn't a crash, and leaves nothing to
		// collect.
		{"powered off", fakeTest{
			phases:   []model.Phase{model.Running, model.Stopped},
			reason:   model.ExitPoweroff,
			statuses: []string{""},
			serial:   []string{"login: " + testStartLine("20260101-000000.000"), "The operating system has halted."},
		}, testStopped, -1, "stopped during the test (poweroff)", 0},
		{"stopped by vm stop --force", fakeTest{
			phases:   []model.Phase{model.Running, model.Stopped},
			reason:   model.ExitForced,
			statuses: []string{""},
		}, testStopped, -1, "stopped during the test (forced)", 0},
		{"panicked and powered off", fakeTest{
			phases:   []model.Phase{model.Running, model.Stopped},
			reason:   model.ExitPoweroff,
			statuses: []string{""},
			serial:   panicked,
		}, testPanicked, -1, "is stopped: poweroff", 1},
		{"rebooted before the start line", fakeTest{
			phases:   []model.Phase{model.Running, model.Stopped},
			reason:   model.ExitReboot,
			statuses: []string{""},
		}, testPanicked, -1, "is stopped: reboot", 1},
		{"timeout", fakeTest{phases: []model.Phase{model.Running}, statuses: []string{""}}, testTimeout, -1, "still running", 0},
		{"hung", fakeTest{phases: []model.Phase{model.Running}, statuses: []string{"fail"}}, testTimeout, -1, "hasn't answered SSH", 0},
		// The console shows a panic and the VM never stops: reported after
		// panicGrace, without a collection the running VM can't give.
		{"panicked and hung", fakeTest{
			phases:   []model.Phase{model.Running},
			statuses: []string{"fail"},
			serial:   panicked,
		}, testPanicked, -1, "still running", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "out")
			tc.test.clock = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			options := testOptions{
				results: []string{"/root/kyua.db"},
				timeout: 10 * time.Minute,
				analyze: true,
			}
			summary, err := tc.test.tester().run(context.Background(), "t-1", "true", options, dir)
			if err != nil {
				t.Fatal(err)
			}
			if summary.Outcome != tc.outcome || !strings.Contains(summary.Detail, tc.detail) || tc.test.collects != tc.collects {
				t.Fatalf("%+v, %d collections", summary, tc.test.collects)
			}
			if (summary.ExitStatus == nil) != (tc.status < 0) || summary.ExitStatus != nil && *summary.ExitStatus != tc.status {
				t.Fatal("exit status", summary.ExitStatus)
			}
			if !strings.Contains(tc.test.launched, "nohup sh /var/tmp/vmlab-test/20260101-000000.000/run.sh") {
				t.Fatal(tc.test.launched)
			}
			pulledResults := strings.Contains(strings.Join(tc.test.pulled, " "), "/root/kyua.db")
			if pulledResults != (tc.outcome == testPassed || tc.outcome == testFailed || tc.outcome == testTimeout) {
				t.Fatal("pulled", tc.test.pulled)
			}
			if tc.collects > 0 && (summary.Run != "/artifacts/t-1-5" || summary.Analysis == "") {
				t.Fatal(summary.Run, summary.Analysis)
			}
			if !exists(filepath.Join(dir, "serial.log")) {
				t.Fatal("no serial.log")
			}
		})
	}
}

// An emulated VM gets longer to answer SSH and, after a panic, to write its
// dump: at 5 minutes a hung bhyve VM is reported panicked, an emulated one
// is still within its grace.
func TestRunTestWaitsLongerForEmulatedVMs(t *testing.T) {
	panicked := []string{"login: " + testStartLine("20260101-000000.000"), "panic: page fault"}
	for _, emulated := range []bool{false, true} {
		test := fakeTest{
			phases:   []model.Phase{model.Running},
			statuses: []string{"fail"},
			serial:   panicked,
			clock:    time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
			emulated: emulated,
		}
		dir := filepath.Join(t.TempDir(), "out")
		summary, err := test.tester().run(context.Background(), "t-1", "true", testOptions{timeout: 5 * time.Minute}, dir)
		want, ready := testPanicked, testReady
		if emulated {
			want, ready = testTimeout, emulationFactor*testReady
		}
		if err != nil || summary.Outcome != want || test.readyLimit != ready {
			t.Fatal(emulated, summary.Outcome, test.readyLimit, err)
		}
	}
}

func TestRunTestRefusesAnExistingOutput(t *testing.T) {
	// A stopped VM isn't started for an output directory that can't be
	// made.
	test := fakeTest{phases: []model.Phase{model.Stopped}, statuses: []string{"0"}}
	dir := t.TempDir()
	if _, err := test.tester().run(context.Background(), "t-1", "true", testOptions{}, dir); err == nil || test.launched != "" || test.starts != 0 {
		t.Fatal("ran into an existing directory", err, test.starts)
	}
}

// A run that ends before the test starts leaves no empty output directory.
func TestRunTestRemovesAnUnusedOutput(t *testing.T) {
	test := fakeTest{phases: []model.Phase{model.Running}, statuses: []string{"0"}}
	tester := test.tester()
	tester.ready = func(context.Context, time.Duration) error { return errors.New("no SSH") }
	dir := filepath.Join(t.TempDir(), "out")
	if _, err := tester.run(context.Background(), "t-1", "true", testOptions{}, dir); err == nil || exists(dir) {
		t.Fatal("kept", dir, err)
	}
}

// Mistakes in run test's arguments exit 2, which is vmlab's, not 1, which
// says the test failed.
func TestRunTestUsageErrorsExit2(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "none.sock")
	for _, args := range [][]string{
		{"t-1"},
		{"t-1", "make"},
		{"t-1", "--timeout", "-1s", "--", "make"},
		{"t-1", "-i", filepath.Join(t.TempDir(), "missing"), "--", "make"},
	} {
		var stdout, stderr bytes.Buffer
		cmd := Command()
		cmd.SetArgs(append([]string{"--socket", socket, "run", "test"}, args...))
		cmd.SetOut(&stdout)
		cmd.SetErr(&stderr)
		var exit *ExitError
		if err := cmd.Execute(); !errors.As(err, &exit) || exit.Code != 2 || !strings.HasPrefix(stderr.String(), "vmlab: ") {
			t.Errorf("%q: %v, stderr %q", args, err, stderr.String())
		}
	}
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
