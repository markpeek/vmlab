package controller

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"syscall"

	"vmlab/internal/config"
	"vmlab/internal/model"
)

// Files that a guest or lab user controls are opened through these helpers.
// A directory entry's type is whatever the file system says, so a guest can
// swap a FIFO in where a regular file was expected, and opening a FIFO blocks
// until a writer appears: under the controller's lock, that would hang every
// request. The helpers open without blocking, check the type with fstat, and
// bound what they read.

// maxGuestFile bounds a configuration file vmlab reads from a guest.
const maxGuestFile = 1 << 20

// maxGuestDir bounds the entries vmlab lists in a guest directory.
const maxGuestDir = 4096

// errNotRegular reports a FIFO, device, socket or directory where a regular
// file was expected.
var errNotRegular = errors.New("not a regular file")

// openRegular opens name under root for reading without blocking on a FIFO,
// and returns it only if it is a regular file.
func openRegular(root *os.Root, name string) (*os.File, error) {
	f, e := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if e != nil {
		return nil, e
	}
	if e = checkRegular(f, name); e != nil {
		_ = f.Close()
		return nil, e
	}
	return f, nil
}

func checkRegular(f *os.File, name string) error {
	info, e := f.Stat()
	if e != nil {
		return e
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s: %w", name, errNotRegular)
	}
	return nil
}

// readGuestFile reads a regular file of at most limit bytes.
func readGuestFile(root *os.Root, name string, limit int64) ([]byte, error) {
	f, e := openRegular(root, name)
	if e != nil {
		return nil, e
	}
	defer func() { _ = f.Close() }()
	b, e := io.ReadAll(io.LimitReader(f, limit+1))
	if e != nil {
		return nil, e
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("%s is larger than %d bytes", name, limit)
	}
	return b, nil
}

// writeGuestFile replaces the contents of a regular file, creating it with
// perm if it is missing. Opening a FIFO for writing without blocking fails
// when nothing reads it, and fstat refuses one that something does.
func writeGuestFile(root *os.Root, name string, data []byte, perm fs.FileMode) error {
	f, e := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|syscall.O_NONBLOCK, perm)
	if e != nil {
		return e
	}
	e = checkRegular(f, name)
	if e == nil {
		e = f.Truncate(0)
	}
	if e == nil {
		_, e = f.Write(data)
	}
	return errors.Join(e, f.Close())
}

// readGuestDir lists at most maxGuestDir entries of a directory.
func readGuestDir(root *os.Root, name string) ([]fs.DirEntry, error) {
	f, e := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_DIRECTORY, 0)
	if e != nil {
		return nil, e
	}
	defer func() { _ = f.Close() }()
	entries, e := f.ReadDir(maxGuestDir + 1)
	if e != nil && e != io.EOF {
		return nil, e
	}
	if len(entries) > maxGuestDir {
		return nil, fmt.Errorf("%s has more than %d entries", name, maxGuestDir)
	}
	return entries, nil
}

// dumpLimit bounds what collection writes for one crash. A vmcore holds at
// most the guest's memory, plus the format's page descriptors and headers,
// so anything larger is a crafted dump: kdump-tools writes the vmcore from
// inside the guest, and a flattened dump's records choose their own offsets.
func dumpLimit(v model.VM) (int64, error) {
	mem, e := config.SizeBytes(v.Memory)
	if e != nil {
		return 0, e
	}
	return int64(mem + mem/4 + 64<<20), nil
}
