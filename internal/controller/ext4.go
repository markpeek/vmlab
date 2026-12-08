package controller

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"vmlab/internal/config"
	"vmlab/internal/model"
	"vmlab/internal/protocol"
)

// Linux guests that QEMU boots directly need their kernel's modules on disk
// before init starts: udev, modules-load and fstab mounts (vfat for
// /boot/efi) load them long before the seed script runs. vmlabd writes the
// module tree into an ext2/3/4 root before boot with e2fsprogs, which runs in
// userspace, so the host kernel never parses the guest's file system. Other
// roots, and hosts without e2fsprogs, keep the seed script's install.

// ext4Tools are the e2fsprogs (and kmod) programs a host uses. depmod is
// empty where the host has none.
type ext4Tools struct{ fsck, debugfs, depmod string }

const (
	ext4Magic          = 0xEF53
	ext4IncompatRecove = 0x0004  // the journal needs replaying
	ext4RocompatOrphan = 0x10000 // orphan_present: open unlinked files
	ext4StateErrors    = 0x0002
	modulesMarker      = ".vmlab-manifest"
	// Bounds on a guest's existing module trees, which the guest controls.
	maxTreeEntries = 200000
	maxTreeDepth   = 32
)

// safeName is what vmlabd passes to debugfs, whose command parser splits on
// whitespace and honors quotes: a guest-chosen name must not be able to
// become another command or argument, such as one that copies a host file in.
var safeName = regexp.MustCompile(`^[A-Za-z0-9._+,=@:~-]+$`)

// ext4Plan says whether vmlabd writes a Linux VM's modules, and if not why.
type ext4Plan struct {
	applies   bool // a Linux guest that QEMU boots directly
	release   string
	files     []kernelFile
	partition int   // of the VM's disk; 0 for the whole disk
	offset    int64 // of the partition, from the GPT
	skip      string
}

// planLinuxModules decides how vm's modules reach its root file system.
func (c *Controller) planLinuxModules(vm model.VM, kern model.Kernel, files []kernelFile) (ext4Plan, error) {
	plan := ext4Plan{release: kern.Release}
	if vm.GuestOS() != model.Linux || vm.Hypervisor() != config.QEMU {
		return plan, nil
	}
	plan.applies = true
	tools := c.platform.ext4Tools()
	prefix := "lib/modules/" + kern.Release + "/"
	for _, f := range files {
		if strings.HasPrefix(f.rel, prefix) && kern.Release != "" {
			plan.files = append(plan.files, f)
		}
	}
	switch {
	case len(plan.files) == 0:
		plan.skip = "the kernel has no modules"
	case !regularFile(tools.fsck) || !regularFile(tools.debugfs):
		plan.skip = "e2fsprogs (e2fsck and debugfs) is not installed on the host"
	case !safeName.MatchString(kern.Release):
		plan.skip = "the kernel release contains characters debugfs can't be given safely"
	}
	if plan.skip != "" {
		return plan, nil
	}
	partition, ok := rootPartition(vm.RootDevice)
	if !ok {
		plan.skip = "root device " + vm.RootDevice + " is not a partition of the first virtio disk"
		return plan, nil
	}
	offset, err := partitionOffset(vm.Disk, partition)
	if err != nil {
		plan.skip = err.Error()
		return plan, nil
	}
	if _, err = readExt4Super(vm.Disk, offset); err != nil {
		plan.skip = err.Error()
		return plan, nil
	}
	plan.partition, plan.offset = partition, offset
	return plan, nil
}

// rootPartition maps a guest root device on the first virtio disk to its
// partition number, 0 for the whole disk.
func rootPartition(device string) (int, bool) {
	rest, ok := strings.CutPrefix(device, "/dev/vda")
	if !ok {
		return 0, false
	}
	if rest == "" {
		return 0, true
	}
	n, err := strconv.Atoi(rest)
	return n, err == nil && n > 0 && n <= 128 && strconv.Itoa(n) == rest
}

// partitionOffset reads a partition's byte offset from a disk's GPT, with
// 512-byte sectors; partition 0 is the whole disk.
func partitionOffset(disk string, partition int) (int64, error) {
	if partition == 0 {
		return 0, nil
	}
	f, err := os.Open(disk)
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }()
	size, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return 0, err
	}
	header := make([]byte, 92)
	if _, err = f.ReadAt(header, 512); err != nil || string(header[:8]) != "EFI PART" {
		return 0, fmt.Errorf("the disk has no GPT partition table")
	}
	entries := binary.LittleEndian.Uint64(header[72:])
	count := binary.LittleEndian.Uint32(header[80:])
	entrySize := binary.LittleEndian.Uint32(header[84:])
	if uint32(partition) > count || entrySize < 128 || entrySize > 4096 || entries > uint64(size)/512 {
		return 0, fmt.Errorf("the disk's GPT has no partition %d", partition)
	}
	entry := make([]byte, 48)
	at := int64(entries)*512 + int64(partition-1)*int64(entrySize)
	if _, err = f.ReadAt(entry, at); err != nil {
		return 0, fmt.Errorf("the disk's GPT has no partition %d", partition)
	}
	first := binary.LittleEndian.Uint64(entry[32:])
	last := binary.LittleEndian.Uint64(entry[40:])
	if bytes.Equal(entry[:16], make([]byte, 16)) || first == 0 || last < first || last >= uint64(size)/512 {
		return 0, fmt.Errorf("the disk's GPT has no partition %d", partition)
	}
	return int64(first) * 512, nil
}

// ext4Super is what vmlabd reads from a guest superblock itself: enough to
// recognize ext2/3/4 and to tell whether it was left dirty.
type ext4Super struct{ dirty bool }

func readExt4Super(disk string, offset int64) (ext4Super, error) {
	var super ext4Super
	f, err := os.Open(disk)
	if err != nil {
		return super, err
	}
	defer func() { _ = f.Close() }()
	b := make([]byte, 1024)
	if _, err = f.ReadAt(b, offset+1024); err != nil {
		return super, fmt.Errorf("the root file system is not ext2, ext3 or ext4")
	}
	if binary.LittleEndian.Uint16(b[0x38:]) != ext4Magic {
		return super, fmt.Errorf("the root file system is not ext2, ext3 or ext4")
	}
	state := binary.LittleEndian.Uint16(b[0x3A:])
	incompat := binary.LittleEndian.Uint32(b[0x60:])
	rocompat := binary.LittleEndian.Uint32(b[0x64:])
	super.dirty = state&1 == 0 || state&ext4StateErrors != 0 || incompat&ext4IncompatRecove != 0 || rocompat&ext4RocompatOrphan != 0
	return super, nil
}

// exitCode is a failed command's exit status, or -1.
func exitCode(err error) int {
	var x interface{ ExitCode() int }
	if errors.As(err, &x) {
		return x.ExitCode()
	}
	return -1
}

// writeLinuxModules writes vm's module tree into its root before boot, or
// records why the seed script is left to do it. It returns the log text.
func (c *Controller) writeLinuxModules(vm model.VM, kern model.Kernel, files []kernelFile, repair bool) (string, error) {
	p, err := c.planLinuxModules(vm, kern, files)
	if err != nil || !p.applies || p.release == "" {
		return "", err
	}
	if p.skip != "" {
		return "modules: left to the guest at boot: " + p.skip + "\n", nil
	}
	text := ""
	err = attachLinuxRoot(c, vm, p, func(image string) error {
		var err error
		text, err = c.installLinuxModules(vm, kern, p, image, repair)
		return err
	})
	return text, err
}

// attachLinuxRoot runs fn with the device of vm's root partition. e2fsprogs
// gets a block device, not DISK?offset=N: e2fsck reopens the file system
// after replaying a journal and drops the offset then.
var attachLinuxRoot = func(c *Controller, vm model.VM, p ext4Plan, fn func(string) error) error {
	run := func(disk string) error {
		device := c.platform.partitionDevice(disk, p.partition)
		for i := 0; i < 50 && !exists(device); i++ {
			time.Sleep(100 * time.Millisecond) // partition nodes appear after the scan
		}
		if !exists(device) {
			return fmt.Errorf("partition %d of VM %s's disk did not appear as %s", p.partition, vm.Name, device)
		}
		return fn(device)
	}
	if vm.StorageBackend == config.StorageFile {
		return c.withImage(vm.Disk, filepath.Join(c.runtime(vm.Name), "mount"), run)
	}
	return run(vm.Disk)
}

// installLinuxModules checks the root at image and writes the module tree.
func (c *Controller) installLinuxModules(vm model.VM, kern model.Kernel, plan ext4Plan, image string, repair bool) (string, error) {
	tools := c.platform.ext4Tools()
	super, err := readExt4Super(vm.Disk, plan.offset)
	if err != nil {
		return "", err
	}
	marker := "/lib/modules/" + plan.release + "/" + modulesMarker
	if !super.dirty && !repair {
		o, err := c.Runner.Run(c.ctx, tools.debugfs, []string{"-R", "cat " + marker, image}, nil)
		if err == nil && strings.TrimSpace(string(o.Stdout)) == kern.ManifestSHA256 {
			return "modules: " + plan.release + " already installed\n", nil
		}
	}
	log, err := c.checkExt4(tools.fsck, image, repair)
	if err != nil {
		return log, err
	}
	index, err := c.depmodFiles(vm, plan, tools.depmod)
	if err != nil {
		return log, err
	}
	// Without depmod on the host the kernel's own index is used. It can't
	// list out-of-tree modules, so then the marker is left out and the seed
	// script reinstalls the tree and runs depmod at boot.
	files, withMarker, note := plan.files, true, ""
	if index != nil {
		files = slices.Concat(slices.DeleteFunc(slices.Clone(plan.files), func(f kernelFile) bool { return depmodOutput(path.Base(f.rel)) }), index)
	} else if !slices.ContainsFunc(plan.files, func(f kernelFile) bool { return path.Base(f.rel) == "modules.dep" }) {
		return log + "modules: left to the guest at boot: the kernel has no modules.dep and this host has no depmod\n", nil
	} else if slices.ContainsFunc(plan.files, func(f kernelFile) bool { return f.role != "" }) {
		withMarker, note = false, "; the guest indexes its out-of-tree modules at boot (no depmod on this host)"
	}
	script, count, err := c.modulesScript(vm, plan, tools.debugfs, image, kern.ManifestSHA256, files, withMarker)
	if err != nil {
		return log, err
	}
	if err = c.debugfs(tools.debugfs, image, script); err != nil {
		return log, fmt.Errorf("writing modules into VM %s's root: %w; use vm start %s --repair", vm.Name, err, vm.Name)
	}
	if o, err := c.Runner.Run(c.ctx, tools.fsck, []string{"-fn", image}, nil); err != nil {
		return log + string(o.Stdout), fmt.Errorf("VM %s's root is inconsistent after writing its modules; use vm start %s --repair: %w", vm.Name, vm.Name, err)
	}
	return log + fmt.Sprintf("modules: wrote %d files of %s%s\n", count, plan.release, note), nil
}

// checkExt4 replays the journal and preens, as the guest would at boot. A
// panicked guest leaves needs_recovery set, which ext4's clean flag doesn't
// show, so it always runs. With repair, e2fsck -y fixes everything first.
func (c *Controller) checkExt4(fsck, image string, repair bool) (string, error) {
	out := ""
	if repair {
		o, err := c.Runner.Run(c.ctx, fsck, []string{"-fy", image}, nil)
		out += string(o.Stdout)
		if code := exitCode(err); err != nil && code != 1 && code != 2 {
			return out, err
		}
	}
	o, err := c.Runner.Run(c.ctx, fsck, []string{"-p", image}, nil)
	out += string(o.Stdout) + string(o.Stderr)
	switch code := exitCode(err); {
	case err == nil, code == 1, code == 2:
		return out, nil
	case code == 4:
		return out, errDamaged
	default:
		return out, err
	}
}

var errDamaged = errors.New("e2fsck -p could not fix it")

// depmodOutput reports whether a file in a module tree is one depmod
// writes. modules.order, modules.builtin and modules.builtin.modinfo come
// from the kernel build and are its input.
func depmodOutput(name string) bool {
	switch name {
	case "modules.builtin", "modules.builtin.modinfo", "modules.order":
		return false
	}
	return strings.HasPrefix(name, "modules.")
}

// depmodFiles indexes the module tree on the host, out-of-tree modules
// included, from a tree of symlinks into the store. It returns nil when the
// host has no depmod.
func (c *Controller) depmodFiles(vm model.VM, plan ext4Plan, depmod string) ([]kernelFile, error) {
	if depmod == "" || !regularFile(depmod) {
		return nil, nil
	}
	stage := filepath.Join(c.runtime(vm.Name), "depmod")
	if err := os.RemoveAll(stage); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(stage, "lib", "modules", plan.release), 0700); err != nil {
		return nil, err
	}
	for _, f := range plan.files {
		if depmodOutput(path.Base(f.rel)) {
			continue
		}
		link := filepath.Join(stage, filepath.FromSlash(f.rel))
		if err := os.MkdirAll(filepath.Dir(link), 0700); err != nil {
			return nil, err
		}
		if err := os.Symlink(f.abs, link); err != nil {
			return nil, err
		}
	}
	if _, err := c.run(depmod, "-b", stage, plan.release); err != nil {
		return nil, err
	}
	dir := filepath.Join(stage, "lib", "modules", plan.release)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	out := []kernelFile{}
	for _, d := range entries {
		if d.Type().IsRegular() && depmodOutput(d.Name()) {
			out = append(out, kernelFile{rel: "lib/modules/" + plan.release + "/" + d.Name(), abs: filepath.Join(dir, d.Name())})
		}
	}
	return out, nil
}

// treeEntry is a name debugfs listed, relative to the module directory.
type treeEntry struct {
	path string
	dir  bool
}

var lsLine = regexp.MustCompile(`^/(\d+)/(\d+)/(\d+)/(\d+)/(.*)/(\d*)/$`)

// modulesDir finds the guest's real module directory. debugfs follows a
// symlink in the middle of a path but not at its end, so with /lib a link
// to usr/lib (merged /usr) "mkdir /lib/modules/R" fails while
// "mkdir /usr/lib/modules/R" works. It reports whether the directory exists.
func (c *Controller) modulesDir(debugfs, image string) (string, bool, error) {
	lib := "/lib"
	kind, target, err := c.debugfsStat(debugfs, image, lib)
	switch {
	case err != nil:
		return "", false, err
	case kind == "symlink":
		if !strings.HasPrefix(target, "/") {
			target = "/" + target
		}
		lib = path.Clean(target)
		if kind, _, err = c.debugfsStat(debugfs, image, lib); err != nil {
			return "", false, err
		}
		if kind != "directory" {
			return "", false, fmt.Errorf("the guest's /lib links to %s, which is not a directory", lib)
		}
	case kind != "directory":
		return "", false, fmt.Errorf("the guest's /lib is not a directory")
	}
	for _, part := range strings.Split(strings.TrimPrefix(lib, "/"), "/") {
		if !safeName.MatchString(part) || part == ".." {
			return "", false, fmt.Errorf("the guest's /lib links to %q, which vmlab can't handle safely", lib)
		}
	}
	dir := lib + "/modules"
	kind, _, err = c.debugfsStat(debugfs, image, dir)
	switch {
	case err != nil:
		return "", false, err
	case kind == "":
		return dir, false, nil
	case kind != "directory":
		return "", false, fmt.Errorf("the guest's %s is not a directory", dir)
	}
	return dir, true, nil
}

var (
	statType = regexp.MustCompile(`Type: (\S+)`)
	statLink = regexp.MustCompile(`Fast link dest: "([^"]*)"`)
)

// debugfsStat reports a path's type ("" when it doesn't exist) and, for a
// short symlink, its target.
func (c *Controller) debugfsStat(debugfs, image, guestPath string) (kind, target string, err error) {
	out, err := c.Runner.Run(c.ctx, debugfs, []string{"-R", "stat " + guestPath, image}, nil)
	if err != nil {
		return "", "", err
	}
	if msg := debugfsErrors(out.Stderr); msg != "" {
		if strings.Contains(msg, "File not found") {
			return "", "", nil
		}
		return "", "", errors.New(msg)
	}
	if m := statType.FindStringSubmatch(string(out.Stdout)); m != nil {
		kind = m[1]
	}
	if m := statLink.FindStringSubmatch(string(out.Stdout)); m != nil {
		target = m[1]
	} else if kind == "symlink" {
		return "", "", fmt.Errorf("the guest's %s is a symlink vmlab can't read", guestPath)
	}
	return kind, target, nil
}

// listTrees lists the named trees in the module directory base, depth
// first with children before their directory, so removing them in order
// works.
func (c *Controller) listTrees(debugfs, image, base string, names []string) (entries []treeEntry, err error) {
	top, err := c.listDirs(debugfs, image, []string{base})
	if err != nil {
		return nil, err
	}
	level := []string{}
	for _, e := range top[base] {
		if slices.Contains(names, e.path) {
			if !e.dir {
				entries = append(entries, treeEntry{e.path, false})
				continue
			}
			level = append(level, e.path)
		}
	}
	dirs := [][]string{level}
	for depth := 0; len(level) > 0; depth++ {
		if depth > maxTreeDepth {
			return nil, fmt.Errorf("the guest's module tree is deeper than %d", maxTreeDepth)
		}
		abs := []string{}
		for _, d := range level {
			abs = append(abs, base+"/"+d)
		}
		listed, err := c.listDirs(debugfs, image, abs)
		if err != nil {
			return nil, err
		}
		next := []string{}
		for _, d := range level {
			for _, child := range listed[base+"/"+d] {
				p := d + "/" + child.path
				if child.dir {
					next = append(next, p)
				} else {
					entries = append(entries, treeEntry{p, false})
				}
				if len(entries)+len(next) > maxTreeEntries {
					return nil, fmt.Errorf("the guest's module tree has more than %d entries", maxTreeEntries)
				}
			}
		}
		level = next
		dirs = append(dirs, next)
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		for _, d := range dirs[i] {
			entries = append(entries, treeEntry{d, true})
		}
	}
	return entries, nil
}

// listDirs lists directories in one debugfs session. Every name must be
// safe to hand back to debugfs.
func (c *Controller) listDirs(debugfs, image string, dirs []string) (map[string][]treeEntry, error) {
	var script strings.Builder
	for _, d := range dirs {
		fmt.Fprintf(&script, "ls -p %s\n", d)
	}
	output, err := c.Runner.Run(c.ctx, debugfs, []string{"-f", "-", image}, []byte(script.String()))
	if err != nil {
		return nil, err
	}
	if msg := debugfsErrors(output.Stderr); msg != "" {
		return nil, errors.New(msg)
	}
	out := map[string][]treeEntry{}
	current := ""
	for _, line := range strings.Split(string(output.Stdout), "\n") {
		if d, ok := strings.CutPrefix(line, "debugfs: ls -p "); ok {
			current = d
			continue
		}
		if line == "" {
			continue
		}
		match := lsLine.FindStringSubmatch(line)
		if match == nil || current == "" {
			return nil, fmt.Errorf("unexpected debugfs output %q", line)
		}
		name := match[5]
		if name == "." || name == ".." {
			continue
		}
		if !safeName.MatchString(name) {
			return nil, fmt.Errorf("the guest's module tree has a name vmlab can't handle safely: %q", name)
		}
		mode, err := strconv.ParseUint(match[2], 8, 32)
		if err != nil {
			return nil, fmt.Errorf("unexpected debugfs output %q", line)
		}
		out[current] = append(out[current], treeEntry{name, mode&0170000 == 0040000})
	}
	return out, nil
}

// debugfsErrors is debugfs's stderr less its version banner. debugfs exits
// 0 when a command fails, so this is the only failure report.
func debugfsErrors(stderr []byte) string {
	lines := []string{}
	for _, l := range strings.Split(strings.TrimSpace(string(stderr)), "\n") {
		if l != "" && !strings.HasPrefix(l, "debugfs ") {
			lines = append(lines, l)
		}
	}
	return strings.Join(lines, "; ")
}

func (c *Controller) debugfs(debugfs, image, script string) error {
	o, err := c.Runner.Run(c.ctx, debugfs, []string{"-w", "-f", "-", image}, []byte(script))
	if err != nil {
		return err
	}
	if msg := debugfsErrors(o.Stderr); msg != "" {
		return errors.New(msg)
	}
	return nil
}

// modulesScript is the debugfs session that replaces the module tree:
// remove the old tree (and any half-installed one the seed script left),
// write the new one owned by root, and write the marker the seed script
// compares last, so an interrupted write is redone at the next start.
func (c *Controller) modulesScript(vm model.VM, plan ext4Plan, debugfs, image, manifest string, files []kernelFile, marker bool) (string, int, error) {
	kernelRelease := plan.release
	base, exists, err := c.modulesDir(debugfs, image)
	if err != nil {
		return "", 0, err
	}
	old := []treeEntry{}
	if exists {
		if old, err = c.listTrees(debugfs, image, base, []string{kernelRelease, kernelRelease + ".vmlab-new", kernelRelease + ".vmlab-old"}); err != nil {
			return "", 0, err
		}
	}
	markerFile := filepath.Join(c.runtime(vm.Name), "modules-manifest")
	if err = os.WriteFile(markerFile, []byte(manifest+"\n"), 0600); err != nil {
		return "", 0, err
	}
	var text strings.Builder
	if !exists {
		fmt.Fprintf(&text, "mkdir %s\n", base)
	}
	// Every path is absolute, so a command that fails can't make a later
	// one write somewhere else.
	for _, o := range old {
		if o.dir {
			fmt.Fprintf(&text, "rmdir %s/%s\n", base, o.path)
		} else {
			fmt.Fprintf(&text, "rm %s/%s\n", base, o.path)
		}
	}
	if marker {
		files = append(slices.Clone(files), kernelFile{rel: "lib/modules/" + kernelRelease + "/" + modulesMarker, abs: markerFile})
	}
	prefix := "lib/modules/" + kernelRelease + "/"
	made := map[string]bool{"": true}
	var mkdir func(string)
	mkdir = func(d string) {
		if made[d] {
			return
		}
		mkdir(path.Dir(d))
		made[d] = true
		fmt.Fprintf(&text, "mkdir %[1]s/%[2]s\nsif %[1]s/%[2]s mode 040755\nsif %[1]s/%[2]s uid 0\nsif %[1]s/%[2]s gid 0\n", base, d)
	}
	made["."] = true
	written := map[string]bool{}
	for _, file := range files {
		rel := kernelRelease + "/" + strings.TrimPrefix(file.rel, prefix)
		if written[rel] {
			continue
		}
		written[rel] = true
		for _, part := range strings.Split(rel, "/") {
			if !safeName.MatchString(part) || part == "." || part == ".." {
				return "", 0, fmt.Errorf("module path %s can't be given to debugfs safely", file.rel)
			}
		}
		if !filepath.IsAbs(file.abs) || strings.ContainsAny(file.abs, " \t\n\"'\\") {
			return "", 0, fmt.Errorf("store path %s can't be given to debugfs safely", file.abs)
		}
		mkdir(path.Dir(rel))
		fmt.Fprintf(&text, "write %[3]s %[1]s/%[2]s\nsif %[1]s/%[2]s mode 0100644\nsif %[1]s/%[2]s uid 0\nsif %[1]s/%[2]s gid 0\n", base, rel, file.abs)
	}
	return text.String(), len(written), nil
}

// linuxModulesCheck reports how Linux guests on QEMU get their modules. It
// doesn't fail: without e2fsprogs they still boot, as long as each kernel
// release's modules are already on the template.
func (c *Controller) linuxModulesCheck() protocol.DoctorCheck {
	t := c.platform.ext4Tools()
	detail := "written into ext2/3/4 roots before boot with " + t.fsck + " and " + t.debugfs
	if !regularFile(t.fsck) || !regularFile(t.debugfs) {
		detail = "e2fsprogs not installed; Linux guests on QEMU get modules only from the seed at boot, so a new kernel release may not boot"
	} else if t.depmod == "" {
		detail += "; kernels without modules.dep are left to the seed (no depmod)"
	}
	return protocol.DoctorCheck{
		Name:   "linux-modules",
		OK:     true,
		Detail: detail,
	}
}
