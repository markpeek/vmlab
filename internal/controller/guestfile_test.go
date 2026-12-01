package controller

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"vmlab/internal/model"
)

// within fails the test if f doesn't return promptly: a FIFO would block it.
func within(t *testing.T, f func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- f() }()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("blocked on a guest file")
		return nil
	}
}

func mkfifo(t *testing.T, p string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(p, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestGuestFilesRefuseFIFOsAndHugeFiles(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	mkfifo(t, filepath.Join(dir, "fifo"))
	if err := within(t, func() error { _, err := readGuestFile(root, "fifo", maxGuestFile); return err }); !errors.Is(err, errNotRegular) {
		t.Fatal(err)
	}
	if err := within(t, func() error { return writeGuestFile(root, "fifo", []byte("x"), 0644) }); err == nil {
		t.Fatal("wrote into a FIFO")
	}
	if err := within(t, func() error { _, err := readGuestDir(root, "fifo"); return err }); err == nil {
		t.Fatal("listed a FIFO")
	}
	// A sparse file claims its size without the bytes.
	f, err := os.Create(filepath.Join(dir, "huge"))
	if err != nil {
		t.Fatal(err)
	}
	if err = f.Truncate(1 << 40); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	if _, err := readGuestFile(root, "huge", maxGuestFile); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Fatal(err)
	}
	// Writing replaces a regular file's contents.
	writeTest(t, filepath.Join(dir, "conf"), "a much longer original\n")
	if err := writeGuestFile(root, "conf", []byte("new\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if b, err := readGuestFile(root, "conf", maxGuestFile); err != nil || string(b) != "new\n" {
		t.Fatalf("%q %v", b, err)
	}
	for i := range maxGuestDir + 1 {
		writeTest(t, filepath.Join(dir, "many", strings.Repeat("f", 1+i%200)+string(rune('a'+i/200))), "")
	}
	if _, err := readGuestDir(root, "many"); err == nil || !strings.Contains(err.Error(), "more than") {
		t.Fatal(err)
	}
}

// A guest that makes its rc.conf a FIFO fails its start instead of hanging
// the daemon, and a FIFO among its pkg configs is skipped.
func TestProvisioningSurvivesHostileGuestFiles(t *testing.T) {
	dir, _, c := testController(t)
	seed(t, c, dir)
	c.Config.GuestProxy = "http://10.231.0.1:3128"
	vm := createTest(t, c, "hostile", false, true)
	kern, err := c.namedKernel("debug")
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(dir, "guest")
	if err = makeGuestRoot(root); err != nil {
		t.Fatal(err)
	}
	mkfifo(t, filepath.Join(root, "etc/pkg/FreeBSD.conf"))
	if err := within(t, func() error { return c.configureGuest(vm, kern, root) }); err != nil {
		t.Fatal(err)
	}
	mkfifo(t, filepath.Join(root, "etc/ssh/sshd_config.fifo"))
	if err = os.Rename(filepath.Join(root, "etc/ssh/sshd_config.fifo"), filepath.Join(root, "etc/rc.conf")); err != nil {
		t.Fatal(err)
	}
	if err := within(t, func() error { return c.configureGuest(vm, kern, root) }); !errors.Is(err, errNotRegular) {
		t.Fatal(err)
	}
}

func TestKdumpCopyIsBounded(t *testing.T) {
	mount, dest := t.TempDir(), t.TempDir()
	crash := filepath.Join(mount, "202611290101")
	mkfifo(t, filepath.Join(crash, "dump.202611290101"))
	// The FIFO is skipped, without blocking, leaving no vmcore.
	if err := within(t, func() error { return copyKdump(mount, filepath.Join(dest, "a"), 0, 1<<20) }); err == nil || !strings.Contains(err.Error(), "no vmcore") {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(crash, "dump.202611290101")); err != nil {
		t.Fatal(err)
	}
	writeTest(t, filepath.Join(crash, "dmesg.202611290101"), "panic\n")
	f, err := os.Create(filepath.Join(crash, "dump.202611290101"))
	if err != nil {
		t.Fatal(err)
	}
	if err = f.Truncate(1 << 40); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	if err := copyKdump(mount, filepath.Join(dest, "b"), 0, 1<<20); err == nil || !strings.Contains(err.Error(), "exceed") {
		t.Fatal(err)
	}
	if l, err := dumpLimit(model.VM{Memory: "2G"}); err != nil || l != 2<<30+512<<20+64<<20 {
		t.Fatal(l, err)
	}
}

func TestLogsReadOnlyTheirEnds(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "serial.log")
	writeTest(t, log+".1", "old 1\nold 2\n")
	writeTest(t, log, "new 1\nnew 2\n")
	// The rotated file comes first.
	if lines, err := tail(log, 3); err != nil || strings.Join(lines, "|") != "old 2|new 1|new 2" {
		t.Fatal(lines, err)
	}
	// Only the end of a large log is read, from a whole line.
	big := strings.Repeat("x", maxTail) + "\nlast\n"
	writeTest(t, log, big)
	if lines, err := tail(log, 1<<20); err != nil || len(lines) != 1 || lines[0] != "last" {
		t.Fatal(len(lines), err)
	}
	if err := copyLog(log, filepath.Join(dir, "artifacts/serial.log")); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(filepath.Join(dir, "artifacts/serial.log")); err != nil || info.Size() != maxTail {
		t.Fatal(info, err)
	}
	mkfifo(t, filepath.Join(dir, "fifo.log"))
	if err := within(t, func() error { _, err := tail(filepath.Join(dir, "fifo.log"), 1); return err }); !errors.Is(err, errNotRegular) {
		t.Fatal(err)
	}
}
