package controller

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"vmlab/internal/protocol"
	"vmlab/internal/runner"
)

// fsckRunner answers gpart and fails the fsck_ffs runs in fail; mounting
// always fails, so a test sees whether a mount was tried.
type fsckRunner struct {
	fail map[string]bool
	runs []string
}

func (r *fsckRunner) Run(_ context.Context, p string, args []string, _ []byte) (runner.Output, error) {
	line := filepath.Base(p) + " " + strings.Join(args, " ")
	r.runs = append(r.runs, line)
	switch {
	case p == gpart:
		return runner.Output{Stdout: []byte("=>  34 100 zvol/d GPT (1G)\n  34 64 zvol/dp2 freebsd-ufs (1G)\n")}, nil
	case p == bsdMount:
		return runner.Output{}, errors.New("mount tried")
	case p == fsckFFS && r.fail[args[0]]:
		return runner.Output{Stdout: []byte("BAD TYPE VALUE\nUNEXPECTED INCONSISTENCY; RUN fsck MANUALLY.\n")}, errors.New("exit status 8")
	}
	return runner.Output{Stdout: []byte("FILE SYSTEM CLEAN; SKIPPING CHECKS\n")}, nil
}

func TestGuestRootIsCheckedBeforeMount(t *testing.T) {
	for _, tc := range []struct {
		name   string
		repair bool
		fail   map[string]bool
		runs   []string
		want   string
	}{
		{"clean", false, nil, []string{"fsck_ffs -p /dev/zvol/dp2", "mount"}, "mount tried"},
		{"damaged", false, map[string]bool{"-p": true}, []string{"fsck_ffs -p /dev/zvol/dp2"}, "vm start case --repair"},
		{"repaired", true, nil, []string{"fsck_ffs -y /dev/zvol/dp2", "fsck_ffs -p /dev/zvol/dp2", "mount"}, "mount tried"},
		{"repair fails", true, map[string]bool{"-y": true}, []string{"fsck_ffs -y /dev/zvol/dp2"}, "was not mounted"},
		{"still damaged", true, map[string]bool{"-p": true}, []string{"fsck_ffs -y /dev/zvol/dp2", "fsck_ffs -p /dev/zvol/dp2"}, "was not mounted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, _, c := testController(t)
			seed(t, c, dir)
			vm := createTest(t, c, "case", false, true)
			vm.Disk = "/dev/zvol/d"
			r := &fsckRunner{fail: tc.fail}
			c.Runner = r
			err := c.prepareGuestDevice(vm, tc.repair)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatal(err)
			}
			got := []string{}
			for _, line := range r.runs {
				if strings.HasPrefix(line, "mount ") {
					line = "mount"
				}
				if !strings.HasPrefix(line, "gpart") {
					got = append(got, line)
				}
			}
			if !slices.Equal(got, tc.runs) {
				t.Fatal(got)
			}
			if tc.fail != nil && !strings.Contains(err.Error(), "RUN fsck MANUALLY") {
				t.Fatal(err)
			}
			logs, err := c.logs("case", 10)
			if err != nil || len(logs["fsck"]) == 0 {
				t.Fatal(logs, err)
			}
		})
	}
}

func TestRepairNeedsMountedGuest(t *testing.T) {
	dir, _, c := qemuController(t, "zfs")
	seed(t, c, dir)
	if _, err := c.create(protocol.Request{
		Name:       "case",
		Template:   "base",
		Kernel:     "debug",
		Disposable: true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.startWith("case", true, nil); err == nil || !strings.Contains(err.Error(), "--repair applies only") {
		t.Fatal(err)
	}
	if logs, err := c.logs("case", 10); err != nil || logs["fsck"] != nil {
		t.Fatal(logs, err)
	}
	if _, err := (&linuxPlatform{c}).checkUFS("/dev/x", false); err == nil {
		t.Fatal("Linux checked UFS")
	}
	if _, err := os.Stat(c.fsckLog("case")); !os.IsNotExist(err) {
		t.Fatal(err)
	}
}
