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
	case e := <-done:
		return e
	case <-time.After(5 * time.Second):
		t.Fatal("blocked on a guest file")
		return nil
	}
}

func mkfifo(t *testing.T, p string) {
	t.Helper()
	if e := os.MkdirAll(filepath.Dir(p), 0700); e != nil {
		t.Fatal(e)
	}
	if e := syscall.Mkfifo(p, 0600); e != nil {
		t.Fatal(e)
	}
}

func TestGuestFilesRefuseFIFOsAndHugeFiles(t *testing.T) {
	dir := t.TempDir()
	root, e := os.OpenRoot(dir)
	if e != nil {
		t.Fatal(e)
	}
	defer func() { _ = root.Close() }()
	mkfifo(t, filepath.Join(dir, "fifo"))
	if e := within(t, func() error { _, e := readGuestFile(root, "fifo", maxGuestFile); return e }); !errors.Is(e, errNotRegular) {
		t.Fatal(e)
	}
	if e := within(t, func() error { return writeGuestFile(root, "fifo", []byte("x"), 0644) }); e == nil {
		t.Fatal("wrote into a FIFO")
	}
	if e := within(t, func() error { _, e := readGuestDir(root, "fifo"); return e }); e == nil {
		t.Fatal("listed a FIFO")
	}
	// A sparse file claims its size without the bytes.
	f, e := os.Create(filepath.Join(dir, "huge"))
	if e != nil {
		t.Fatal(e)
	}
	if e = f.Truncate(1 << 40); e != nil {
		t.Fatal(e)
	}
	_ = f.Close()
	if _, e := readGuestFile(root, "huge", maxGuestFile); e == nil || !strings.Contains(e.Error(), "larger than") {
		t.Fatal(e)
	}
	// Writing replaces a regular file's contents.
	writeTest(t, filepath.Join(dir, "conf"), "a much longer original\n")
	if e := writeGuestFile(root, "conf", []byte("new\n"), 0644); e != nil {
		t.Fatal(e)
	}
	if b, e := readGuestFile(root, "conf", maxGuestFile); e != nil || string(b) != "new\n" {
		t.Fatalf("%q %v", b, e)
	}
	for i := range maxGuestDir + 1 {
		writeTest(t, filepath.Join(dir, "many", strings.Repeat("f", 1+i%200)+string(rune('a'+i/200))), "")
	}
	if _, e := readGuestDir(root, "many"); e == nil || !strings.Contains(e.Error(), "more than") {
		t.Fatal(e)
	}
}

// A guest that makes its rc.conf a FIFO fails its start instead of hanging
// the daemon, and a FIFO among its pkg configs is skipped.
func TestProvisioningSurvivesHostileGuestFiles(t *testing.T) {
	dir, _, c := testController(t)
	seed(t, c, dir)
	c.Config.GuestProxy = "http://192.0.2.1:3128"
	v := createTest(t, c, "hostile", false, true)
	kern, e := c.namedKernel("debug")
	if e != nil {
		t.Fatal(e)
	}
	root := filepath.Join(dir, "guest")
	if e = makeGuestRoot(root); e != nil {
		t.Fatal(e)
	}
	mkfifo(t, filepath.Join(root, "etc/pkg/FreeBSD.conf"))
	if e := within(t, func() error { return c.configureGuest(v, kern, root) }); e != nil {
		t.Fatal(e)
	}
	mkfifo(t, filepath.Join(root, "etc/ssh/sshd_config.fifo"))
	if e = os.Rename(filepath.Join(root, "etc/ssh/sshd_config.fifo"), filepath.Join(root, "etc/rc.conf")); e != nil {
		t.Fatal(e)
	}
	if e := within(t, func() error { return c.configureGuest(v, kern, root) }); !errors.Is(e, errNotRegular) {
		t.Fatal(e)
	}
}

func TestKdumpCopyIsBounded(t *testing.T) {
	mount, dest := t.TempDir(), t.TempDir()
	crash := filepath.Join(mount, "202611290101")
	mkfifo(t, filepath.Join(crash, "dump.202611290101"))
	// The FIFO is skipped, without blocking, leaving no vmcore.
	if e := within(t, func() error { return copyKdump(mount, filepath.Join(dest, "a"), 0, 1<<20) }); e == nil || !strings.Contains(e.Error(), "no vmcore") {
		t.Fatal(e)
	}
	if e := os.Remove(filepath.Join(crash, "dump.202611290101")); e != nil {
		t.Fatal(e)
	}
	writeTest(t, filepath.Join(crash, "dmesg.202611290101"), "panic\n")
	f, e := os.Create(filepath.Join(crash, "dump.202611290101"))
	if e != nil {
		t.Fatal(e)
	}
	if e = f.Truncate(1 << 40); e != nil {
		t.Fatal(e)
	}
	_ = f.Close()
	if e := copyKdump(mount, filepath.Join(dest, "b"), 0, 1<<20); e == nil || !strings.Contains(e.Error(), "exceed") {
		t.Fatal(e)
	}
	if l, e := dumpLimit(model.VM{Memory: "2G"}); e != nil || l != 2<<30+512<<20+64<<20 {
		t.Fatal(l, e)
	}
}

func TestLogsReadOnlyTheirEnds(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "serial.log")
	writeTest(t, log+".1", "old 1\nold 2\n")
	writeTest(t, log, "new 1\nnew 2\n")
	// The rotated file comes first.
	if lines, e := tail(log, 3); e != nil || strings.Join(lines, "|") != "old 2|new 1|new 2" {
		t.Fatal(lines, e)
	}
	// Only the end of a large log is read, from a whole line.
	big := strings.Repeat("x", maxTail) + "\nlast\n"
	writeTest(t, log, big)
	if lines, e := tail(log, 1<<20); e != nil || len(lines) != 1 || lines[0] != "last" {
		t.Fatal(len(lines), e)
	}
	if e := copyLog(log, filepath.Join(dir, "artifacts/serial.log")); e != nil {
		t.Fatal(e)
	}
	if info, e := os.Stat(filepath.Join(dir, "artifacts/serial.log")); e != nil || info.Size() != maxTail {
		t.Fatal(info, e)
	}
	mkfifo(t, filepath.Join(dir, "fifo.log"))
	if e := within(t, func() error { _, e := tail(filepath.Join(dir, "fifo.log"), 1); return e }); !errors.Is(e, errNotRegular) {
		t.Fatal(e)
	}
}
