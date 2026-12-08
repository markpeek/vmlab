package detach

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestSplit(t *testing.T) {
	rest, d, p, o, err := Split([]string{"--status", "s", Flag, "--pidfile", "/p", "--output", "/o", "--", "/usr/sbin/bhyve", "--pidfile"})
	if err != nil || !d || p != "/p" || o != "/o" || !slices.Equal(rest, []string{"--status", "s", "--", "/usr/sbin/bhyve", "--pidfile"}) {
		t.Fatal(rest, d, p, o, err)
	}
	for _, bad := range [][]string{{Flag}, {Flag, "--pidfile", "/p"}, {"--output", "/o"}, {"--pidfile"}} {
		if _, _, _, _, err := Split(bad); err == nil {
			t.Fatal("accepted", bad)
		}
	}
	if rest, d, _, _, err := Split([]string{"--status", "s"}); err != nil || d || len(rest) != 2 {
		t.Fatal(rest, d, err)
	}
}

func TestStartDetachesAndRecordsPID(t *testing.T) {
	dir := t.TempDir()
	pidfile, output := filepath.Join(dir, "x.pid"), filepath.Join(dir, "x.log")
	if err := os.WriteFile(pidfile, []byte("999999\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := Start("/bin/sh", []string{"-c", "echo started; sleep 5"}, pidfile, output); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(pidfile)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid == 999999 {
		t.Fatal("stale PID kept", string(data))
	}
	defer func() { _ = syscall.Kill(pid, syscall.SIGKILL) }()
	sid, err := syscall.Getpgid(pid)
	if err != nil || sid != pid {
		t.Fatal("child is not a session/group leader", sid, err)
	}
	for i := 0; i < 100; i++ {
		if b, _ := os.ReadFile(output); strings.Contains(string(b), "started") {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("child output not captured")
}

func TestStartRejectsRecursiveAndRelative(t *testing.T) {
	dir := t.TempDir()
	if Start("/bin/sh", []string{Flag}, filepath.Join(dir, "p"), filepath.Join(dir, "o")) == nil {
		t.Fatal("accepted recursive detach")
	}
	if Start("sh", nil, filepath.Join(dir, "p"), filepath.Join(dir, "o")) == nil {
		t.Fatal("accepted relative program")
	}
}
