package controller

import (
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"vmlab/internal/config"
	"vmlab/internal/flatdump"
	"vmlab/internal/kerneldump"
	"vmlab/internal/model"

	"golang.org/x/sys/unix"
)

// An absent backend in schema-v1 records means ZFS. Never reinterpret existing
// resources when an administrator changes the selected backend.
func backend(s string) string {
	if s == "" {
		return config.StorageZFS
	}
	return s
}

func (c *Controller) filePath(kind, name string) string {
	return filepath.Join(c.Config.StorageRoot, kind, name)
}

func (c *Controller) validateTemplate(t model.Template, name string) error {
	if t.Name != name || backend(t.StorageBackend) != c.Config.StorageBackend {
		return fmt.Errorf("template storage backend does not match configuration")
	}
	if c.Config.StorageBackend == config.StorageFile {
		if t.Disk != c.filePath("templates", name+".raw") || t.Dataset != "" || t.Snapshot != "" {
			return fmt.Errorf("invalid file template state")
		}
		return nil
	}
	if t.Dataset != c.Config.TemplateDataset(name) || t.Snapshot != t.Dataset+"@ready" || t.Disk != "" {
		return fmt.Errorf("invalid template state")
	}
	return nil
}

func (c *Controller) validateVMStorage(v model.VM) error {
	if backend(v.StorageBackend) != c.Config.StorageBackend {
		return fmt.Errorf("VM storage backend does not match configuration")
	}
	if len(v.DataDisks) > model.MaxDataDisks {
		return fmt.Errorf("VM state has %d data disks, more than %d", len(v.DataDisks), model.MaxDataDisks)
	}
	for _, d := range v.DataDisks {
		if _, e := config.DiskSize(d.Size); e != nil {
			return fmt.Errorf("VM state: %w", e)
		}
	}
	if c.Config.StorageBackend == config.StorageFile {
		dir := c.filePath("vms", v.Name)
		if v.Dataset != "" || v.DumpDataset != "" || v.Disk != filepath.Join(dir, "disk.raw") || v.DumpDevice != filepath.Join(dir, "dump.raw") {
			return fmt.Errorf("VM state does not match owned files")
		}
		return nil
	}
	if v.Dataset != c.Config.VMDataset(v.Name) || v.Disk != "/dev/zvol/"+v.Dataset+"/disk" || v.DumpDataset != v.Dataset+"/dump" || v.DumpDevice != "/dev/zvol/"+v.DumpDataset {
		return fmt.Errorf("VM state does not match owned resources")
	}
	return nil
}

// External host tools need paths, rather than os.Root handles. Refuse symlinks
// in every path component and keep storage directories private to the daemon.
func privatePath(path string, allowMissing bool) error {
	path = filepath.Clean(path)
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	current := "/"
	for i, part := range parts {
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if os.IsNotExist(err) && allowMissing {
			return nil
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("storage path contains symlink: %s", current)
		}
		if i < len(parts)-1 && !info.IsDir() {
			return fmt.Errorf("storage parent is not a directory: %s", current)
		}
	}
	return nil
}

func (c *Controller) initFileStorage() error {
	if err := privatePath(c.Config.StorageRoot, true); err != nil {
		return err
	}
	for _, dir := range []string{c.Config.StorageRoot, filepath.Join(c.Config.StorageRoot, "templates"), filepath.Join(c.Config.StorageRoot, "vms")} {
		if err := privatePath(dir, true); err != nil {
			return err
		}
		if err := os.MkdirAll(dir, 0700); err != nil {
			return err
		}
		if err := os.Chmod(dir, 0700); err != nil {
			return err
		}
	}
	return nil
}

func (c *Controller) checkFile(path string) error {
	if !withinPath(c.Config.StorageRoot, path) && !withinPath(c.Config.ArtifactRoot, path) {
		return fmt.Errorf("file outside managed storage")
	}
	if err := privatePath(path, false); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	allowedPermissions := os.FileMode(0600)
	if withinPath(c.Config.ArtifactRoot, path) && !withinPath(c.Config.StorageRoot, path) {
		allowedPermissions = 0640
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() & ^allowedPermissions != 0 {
		return fmt.Errorf("storage file has unsafe type or permissions: %s", path)
	}
	if st, ok := info.Sys().(*syscall.Stat_t); !ok || st.Nlink != 1 {
		return fmt.Errorf("storage file must have one link: %s", path)
	}
	return nil
}

func storageBytes(s string) (int64, error) {
	if err := config.Size(s); err != nil {
		return 0, err
	}
	multiplier := uint64(1)
	last := s[len(s)-1]
	if last < '0' || last > '9' {
		shift := strings.IndexByte("kmgt", strings.ToLower(string(last))[0])
		if shift < 0 {
			return 0, fmt.Errorf("invalid size")
		}
		multiplier <<= uint(10 * (shift + 1))
		s = s[:len(s)-1]
	}
	n, err := strconv.ParseUint(s, 10, 64)
	if err != nil || n > math.MaxInt64/multiplier {
		return 0, fmt.Errorf("storage size overflows")
	}
	return int64(n * multiplier), nil
}

func requireSpace(dir string, size int64) error {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return err
	}
	if st.Bsize <= 0 || size < 0 || uint64(size)/uint64(st.Bsize)+1 > uint64(max(0, st.Bavail)) {
		return fmt.Errorf("insufficient free space for %d bytes in %s", size, dir)
	}
	return nil
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) { clear(p); return len(p), nil }

// Write every byte (including zero padding) so a successful create has paid for
// its disk space. Publish only a synced, complete file, without replacing any
// existing image. A leftover .image-* file is never treated as a ready image.
func allocateImage(in *os.File, dest string, size int64) (err error) {
	if err = privatePath(dest, true); err != nil {
		return err
	}
	if err = requireSpace(filepath.Dir(dest), size); err != nil {
		return err
	}
	out, err := os.CreateTemp(filepath.Dir(dest), ".image-*")
	if err != nil {
		return err
	}
	defer func() { _ = out.Close(); _ = os.Remove(out.Name()) }()
	var copied int64
	if in != nil {
		info, e := in.Stat()
		if e != nil {
			return e
		}
		if !info.Mode().IsRegular() || info.Size() > size {
			return fmt.Errorf("image exceeds requested size or is not regular")
		}
		// Wrapping the writer prevents sparse-copy optimizations.
		copied, e = io.Copy(struct{ io.Writer }{out}, in)
		if e != nil {
			return e
		}
	}
	if copied > size {
		return fmt.Errorf("source image grew during copy")
	}
	if _, err = io.CopyN(out, zeroReader{}, size-copied); err != nil {
		return err
	}
	if err = out.Sync(); err != nil {
		return err
	}
	if err = out.Close(); err != nil {
		return err
	}
	if err = os.Link(out.Name(), dest); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = os.Remove(dest)
		}
	}()
	// Remove the temporary hard link before external tools validate this image.
	if err = os.Remove(out.Name()); err != nil {
		return err
	}
	return syncDirectory(filepath.Dir(dest))
}
func syncDirectory(path string) error {
	d, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

// importDisk copies the image into the template's storage. With hidden, its
// ZFS volume has volmode=dev, so the host's GEOM never tastes the guest's
// partitions.
func (c *Controller) importDisk(name, source, size string, in *os.File, hidden bool) (t model.Template, err error) {
	t = model.Template{
		Record:         model.NewRecord(),
		Name:           name,
		Source:         source,
		CreatedAt:      c.now(),
		StorageBackend: c.Config.StorageBackend,
	}
	if c.Config.StorageBackend == config.StorageFile {
		if err = c.initFileStorage(); err != nil {
			return t, err
		}
		n, e := storageBytes(size)
		if e != nil {
			return t, e
		}
		t.StorageBackend = config.StorageFile
		t.Disk = c.filePath("templates", name+".raw")
		err = allocateImage(in, t.Disk, n)
		return t, err
	}
	t.Dataset = c.Config.TemplateDataset(name)
	t.Snapshot = t.Dataset + "@ready"
	if err = c.datasetChild(t.Dataset); err != nil {
		return t, err
	}
	// Only the shared parent may already exist. Never reuse a leftover volume.
	if _, err = c.run(zfs, "create", "-p", "-o", "canmount=off", "-o", "mountpoint=none", c.Config.ZFSRoot+"/templates"); err != nil {
		return t, err
	}
	create := []string{"create", "-V", size}
	if hidden {
		create = append(create, "-o", "volmode=dev")
	}
	if _, err = c.run(zfs, append(create, t.Dataset)...); err != nil {
		return t, err
	}
	defer func() {
		if err != nil {
			_, _ = c.run(zfs, "destroy", "-r", t.Dataset)
		}
	}()
	if !c.Config.DryRun {
		if err = writeVolume("/dev/zvol/"+t.Dataset, in); err != nil {
			return t, err
		}
	}
	_, err = c.run(zfs, "snapshot", t.Snapshot)
	return t, err
}

func (c *Controller) removeTemplateDisk(t model.Template) error {
	if err := c.validateTemplate(t, t.Name); err != nil {
		return err
	}
	if c.Config.StorageBackend == config.StorageFile {
		if err := privatePath(t.Disk, true); err != nil {
			return err
		}
		if err := os.Remove(t.Disk); err != nil && !os.IsNotExist(err) {
			return err
		}
		return syncDirectory(filepath.Dir(t.Disk))
	}
	if err := c.datasetChild(t.Dataset); err != nil {
		return err
	}
	_, err := c.run(zfs, "destroy", "-r", t.Dataset)
	return err
}

// dataDiskName is the file or dataset name of a VM's data disk i.
func dataDiskName(i int) string { return fmt.Sprintf("data%d", i) }

// dataDiskSerial is the disk serial a guest finds data disk i by: the
// disk ident (diskinfo -s) on FreeBSD, /dev/disk/by-id/virtio-vmlab-dataN on
// Linux.
func dataDiskSerial(i int) string { return "vmlab-" + dataDiskName(i) }

// dataDiskPaths are the devices or files of v's data disks, derived from
// its storage rather than stored, so a record can't name another device.
func (c *Controller) dataDiskPaths(v model.VM) []string {
	paths := []string{}
	for i := range v.DataDisks {
		if c.Config.StorageBackend == config.StorageFile {
			paths = append(paths, filepath.Join(c.filePath("vms", v.Name), dataDiskName(i)+".raw"))
		} else {
			paths = append(paths, "/dev/zvol/"+v.Dataset+"/"+dataDiskName(i))
		}
	}
	return paths
}

// createDataDisks adds v's data disks: sparse zvols with volmode=dev, so
// the host never tastes what the guest writes to them, or sparse files.
// Neither reserves space.
func (c *Controller) createDataDisks(v model.VM) error {
	for i, d := range v.DataDisks {
		if c.Config.StorageBackend == config.StorageFile {
			if e := createSparseFile(c.dataDiskPaths(v)[i], d.Size); e != nil {
				return e
			}
			continue
		}
		if _, e := c.run(zfs, "create", "-s", "-V", d.Size, "-o", "volmode=dev", v.Dataset+"/"+dataDiskName(i)); e != nil {
			return e
		}
	}
	return nil
}

func createSparseFile(path, size string) error {
	n, e := config.DiskSize(size)
	if e != nil {
		return e
	}
	if e = privatePath(path, true); e != nil {
		return e
	}
	f, e := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
	if e != nil {
		return e
	}
	if e = f.Truncate(int64(n)); e != nil {
		_ = f.Close()
		return e
	}
	return f.Close()
}

// createDisks makes a VM's system, dump and data disks. With hidden, its
// system disk clone has volmode=dev: a guest the host never mounts needn't
// have its partitions tasted.
func (c *Controller) createDisks(name string, t model.Template, data []model.DataDisk, hidden bool) (v model.VM, err error) {
	v.Name = name
	v.DataDisks = data
	v.StorageBackend = c.Config.StorageBackend
	if c.Config.StorageBackend == config.StorageFile {
		in, e := c.openImage(t.Disk)
		if e != nil {
			return v, e
		}
		defer func() { _ = in.Close() }()
		if err = c.initFileStorage(); err != nil {
			return v, err
		}
		dir := c.filePath("vms", name)
		if err = os.Mkdir(dir, 0700); err != nil {
			return v, err
		}
		defer func() {
			if err != nil {
				_ = os.RemoveAll(dir)
			}
		}()
		v.StorageBackend = config.StorageFile
		v.Disk = filepath.Join(dir, "disk.raw")
		v.DumpDevice = filepath.Join(dir, "dump.raw")
		info, e := in.Stat()
		if e != nil {
			return v, e
		}
		n, e := storageBytes(c.Config.DumpSize)
		if e != nil {
			return v, e
		}
		if n > math.MaxInt64-info.Size() {
			return v, fmt.Errorf("combined disk size overflows")
		}
		if err = requireSpace(dir, n+info.Size()); err != nil {
			return v, err
		}
		if err = allocateImage(in, v.Disk, info.Size()); err != nil {
			return v, err
		}
		if err = allocateImage(nil, v.DumpDevice, n); err != nil {
			return v, err
		}
		if err = c.createDataDisks(v); err != nil {
			return v, err
		}
		err = syncDirectory(filepath.Dir(dir))
		return v, err
	}
	v.Dataset = c.Config.VMDataset(name)
	v.Disk = "/dev/zvol/" + v.Dataset + "/disk"
	v.DumpDataset = v.Dataset + "/dump"
	v.DumpDevice = "/dev/zvol/" + v.DumpDataset
	if err = c.datasetChild(v.Dataset); err != nil {
		return v, err
	}
	// -p is only for the shared parent; a leftover VM must fail creation.
	if _, err = c.run(zfs, "create", "-p", "-o", "canmount=off", "-o", "mountpoint=none", c.Config.ZFSRoot+"/vms"); err != nil {
		return v, err
	}
	if _, err = c.run(zfs, "create", "-o", "canmount=off", "-o", "mountpoint=none", v.Dataset); err != nil {
		return v, err
	}
	defer func() {
		if err != nil {
			_, _ = c.run(zfs, "destroy", "-r", v.Dataset)
		}
	}()
	clone := []string{"clone"}
	if hidden {
		clone = append(clone, "-o", "volmode=dev")
	}
	if _, err = c.run(zfs, append(clone, t.Snapshot, v.Dataset+"/disk")...); err != nil {
		return v, err
	}
	if _, err = c.run(zfs, "create", "-V", c.Config.DumpSize, v.DumpDataset); err != nil {
		return v, err
	}
	err = c.createDataDisks(v)
	return v, err
}

func (c *Controller) removeDisks(v model.VM) error {
	if err := c.validateVMStorage(v); err != nil {
		return err
	}
	if c.Config.StorageBackend == config.StorageFile {
		dir := c.filePath("vms", v.Name)
		if err := privatePath(dir, true); err != nil {
			return err
		}
		for _, path := range []string{v.Disk, v.DumpDevice} {
			if exists(path) {
				if err := c.releaseImage(path, filepath.Join(c.runtime(v.Name), "mount")); err != nil {
					return err
				}
			}
		}
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
		return syncDirectory(filepath.Dir(dir))
	}
	if err := c.datasetChild(v.Dataset); err != nil {
		return err
	}
	// A destroy that failed at a later step is retried from the start, so a
	// dataset that is already gone is not an error.
	if _, err := c.run(zfs, "list", "-H", "-o", "name", v.Dataset); err != nil && strings.Contains(err.Error(), "dataset does not exist") {
		return nil
	}
	_, err := c.run(zfs, "destroy", "-r", v.Dataset)
	return err
}

// releaseImage detaches every device backed by path. Devices are found by
// backing filename, never from saved state, because units are reused. A
// previous interrupted preparation is recovered only when its mount is ours.
func (c *Controller) releaseImage(path, mountpoint string) error {
	if err := c.checkFile(path); err != nil {
		return err
	}
	if c.Config.DryRun {
		return nil
	}
	var err error
	path, err = filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	if mountpoint != "" {
		mountpoint, err = config.CanonicalPath(mountpoint)
		if err != nil {
			return err
		}
	}
	units, err := c.platform.attachedImages(path)
	if err != nil {
		return err
	}
	for _, unit := range units {
		mounts, e := c.platform.mounts()
		if e != nil {
			return e
		}
		for _, m := range mounts {
			if m.device != unit && !strings.HasPrefix(m.device, unit+"p") {
				continue
			}
			if m.mountpoint != mountpoint {
				return fmt.Errorf("%s mounted outside VM mountpoint; refusing recovery", unit)
			}
			if e = c.platform.unmount(mountpoint); e != nil {
				return e
			}
		}
		if e = c.platform.detachImage(unit); e != nil {
			return e
		}
	}
	return nil
}

func (c *Controller) withImage(path, mountpoint string, fn func(string) error) error {
	return c.withImageMode(path, mountpoint, false, fn)
}

func (c *Controller) withImageMode(path, mountpoint string, readOnly bool, fn func(string) error) (err error) {
	if err = c.releaseImage(path, mountpoint); err != nil {
		return err
	}
	if c.Config.DryRun {
		return fn(path)
	}
	device, err := c.platform.attachImage(path, readOnly)
	if err != nil {
		return err
	}
	// releaseImage also recovers a failed unmount without forcing a detach.
	defer func() { err = errors.Join(err, c.releaseImage(path, mountpoint)) }()
	return fn(device)
}

func (c *Controller) checkFileStorage() error {
	if err := privatePath(c.Config.StorageRoot, false); err != nil {
		return err
	}
	info, err := os.Stat(c.Config.StorageRoot)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return fmt.Errorf("storage root must be a private directory; run host init")
	}
	n, err := storageBytes(c.Config.DumpSize)
	if err != nil {
		return err
	}
	if err = requireSpace(c.Config.StorageRoot, n); err != nil {
		return err
	}
	f, err := os.CreateTemp(c.Config.StorageRoot, ".doctor-*")
	if err != nil {
		return err
	}
	return errors.Join(f.Close(), os.Remove(f.Name()))
}

func (c *Controller) preserveDump(v model.VM, output string) (snapshot, backup string, err error) {
	if v.StorageBackend != config.StorageFile {
		snapshot = v.DumpDataset + "@collect-" + strings.TrimPrefix(filepath.Base(output), v.Name+"-")
		if err = c.datasetChild(v.DumpDataset); err != nil {
			return
		}
		_, err = c.run(zfs, "snapshot", snapshot)
		return
	}
	for _, path := range []string{v.Disk, v.DumpDevice} {
		if err = c.releaseImage(path, filepath.Join(c.runtime(v.Name), "mount")); err != nil {
			return
		}
	}
	raw := filepath.Join(output, "raw")
	if err = os.Mkdir(raw, 0700); err != nil {
		return
	}
	backup = filepath.Join(raw, "dump.raw")
	in, e := c.openImage(v.DumpDevice)
	if e != nil {
		err = e
		return
	}
	defer func() { _ = in.Close() }()
	info, e := in.Stat()
	if e != nil {
		err = e
		return
	}
	if err = allocateImage(in, backup, info.Size()); err != nil {
		return
	}
	err = syncDirectory(output)
	return
}

// extractDump copies a FreeBSD kernel dump out of the dump disk: with
// savecore on a FreeBSD host, or with the built-in reader elsewhere.
func (c *Controller) extractDump(v model.VM, output, backup string) error {
	if !c.platform.hasSavecore() {
		if c.Config.DryRun {
			return nil
		}
		source := v.DumpDevice
		if v.StorageBackend == config.StorageFile {
			source = backup
		}
		_, _, err := kerneldump.Extract(source, output)
		return err
	}
	if v.StorageBackend != config.StorageFile {
		_, err := c.run(savecore, "-k", output, v.DumpDevice)
		return err
	}
	return c.withImageMode(backup, "", true, func(device string) error { _, err := c.run(savecore, "-k", output, device); return err })
}
func (c *Controller) clearDump(v model.VM, method string) error {
	switch {
	case method != model.DumpDisk:
		// Guest memory needs no clearing; kdump collection only accepts
		// vmcores written after the VM last started.
		return nil
	case !c.platform.hasSavecore():
		if c.Config.DryRun {
			return nil
		}
		return kerneldump.Clear(v.DumpDevice)
	case v.StorageBackend != config.StorageFile:
		_, err := c.run(savecore, "-c", v.DumpDevice)
		return err
	}
	return c.withImage(v.DumpDevice, "", func(device string) error { _, err := c.run(savecore, "-c", device); return err })
}

// extractKdump copies the newest vmcore directory from a Linux guest's
// ext4 dump disk, mounted read-only, into output/kdump.
func (c *Controller) extractKdump(v model.VM, output, backup string) error {
	limit, err := dumpLimit(v)
	if err != nil {
		return err
	}
	mountpoint := filepath.Join(c.runtime(v.Name), "mount-dump")
	if err := os.MkdirAll(mountpoint, 0700); err != nil {
		return err
	}
	if info, err := os.Lstat(mountpoint); err != nil || !info.IsDir() {
		return fmt.Errorf("dump mount point %s is not a directory", mountpoint)
	}
	copyNewest := func(device string) (err error) {
		if err = c.platform.mount(c.platform.fsType("ext4"), device, mountpoint, true); err != nil {
			return err
		}
		defer func() { err = errors.Join(err, c.platform.unmount(mountpoint)) }()
		var since uint64
		if v.StartedAt != nil {
			since = *v.StartedAt
		}
		return copyKdump(mountpoint, filepath.Join(output, "kdump"), since, limit)
	}
	if c.Config.DryRun {
		return copyKdump(mountpoint, filepath.Join(output, "kdump"), 0, limit)
	}
	if v.StorageBackend == config.StorageFile {
		return c.withImageMode(backup, mountpoint, true, copyNewest)
	}
	return copyNewest(v.DumpDevice)
}

// copyKdump copies the vmcore and dmesg of the newest crash directory that
// was written since the VM started, through os.Root so a guest-controlled
// file system cannot redirect the copy with symlinks. The guest wrote every
// file, so each is checked to be regular by fstat, and together they may not
// exceed limit: a sparse file can claim far more than the dump disk holds.
func copyKdump(mountpoint, dest string, since uint64, limit int64) error {
	root, err := os.OpenRoot(mountpoint)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	entries, err := readGuestDir(root, ".")
	if err != nil {
		return err
	}
	newest, newestTime := "", int64(0)
	for _, item := range entries {
		info, e := root.Lstat(item.Name())
		if e != nil || !info.IsDir() || item.Name() == "lost+found" {
			continue
		}
		if t := info.ModTime().Unix(); t >= int64(since) && t >= newestTime {
			newest, newestTime = item.Name(), t
		}
	}
	if newest == "" {
		return fmt.Errorf("no kdump vmcore written since the VM started")
	}
	crash, err := root.OpenRoot(newest)
	if err != nil {
		return err
	}
	defer func() { _ = crash.Close() }()
	files, err := readGuestDir(crash, ".")
	if err != nil {
		return err
	}
	if err = os.MkdirAll(dest, 0750); err != nil {
		return err
	}
	copied, total := 0, int64(0)
	for _, f := range files {
		n := f.Name()
		crashFile := n == "vmcore" || strings.HasPrefix(n, "dump.") || strings.HasPrefix(n, "dmesg.") || strings.HasPrefix(n, "vmcore-dmesg")
		if !crashFile {
			continue
		}
		in, err := openRegular(crash, n)
		if errors.Is(err, errNotRegular) {
			continue
		}
		if err != nil {
			return err
		}
		info, err := in.Stat()
		if err == nil {
			if total += info.Size(); total > limit {
				err = fmt.Errorf("crash files in %s exceed %d bytes, more than the guest's memory", newest, limit)
			}
		}
		if err == nil {
			_, _, err = copyFrom(in, filepath.Join(dest, n))
		}
		_ = in.Close()
		if err != nil {
			return err
		}
		copied++
	}
	if copied == 0 {
		return fmt.Errorf("crash directory %s has no vmcore", newest)
	}
	return reassembleFlattened(dest, limit)
}

// reassembleFlattened converts vmcores that kdump-tools wrote in
// makedumpfile's flattened format into NAME.kdump, which crash reads; the
// original is kept.
func reassembleFlattened(dir string, limit int64) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, item := range entries {
		n := item.Name()
		if !strings.HasPrefix(n, "dump.") && n != "vmcore" {
			continue
		}
		p := filepath.Join(dir, n)
		flat, err := flatdump.Is(p)
		if err != nil {
			return err
		}
		if flat {
			if err = flatdump.Reassemble(p, p+".kdump", limit); err != nil {
				return err
			}
		}
	}
	return nil
}

// openImage pins a checked internal image for the lifetime of a copy. Source
// imports are instead opened by openImport under the configured import root.
func (c *Controller) openImage(path string) (*os.File, error) {
	if err := c.checkFile(path); err != nil {
		return nil, err
	}
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
}
