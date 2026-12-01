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

// planLinuxModules decides how v's modules reach its root file system.
func (c *Controller) planLinuxModules(v model.VM, k model.Kernel, files []kernelFile) (ext4Plan, error) {
	p := ext4Plan{release: k.Release}
	if v.GuestOS() != model.Linux || v.Hypervisor() != config.QEMU {
		return p, nil
	}
	p.applies = true
	tools := c.platform.ext4Tools()
	prefix := "lib/modules/" + k.Release + "/"
	for _, f := range files {
		if strings.HasPrefix(f.rel, prefix) && k.Release != "" {
			p.files = append(p.files, f)
		}
	}
	switch {
	case len(p.files) == 0:
		p.skip = "the kernel has no modules"
	case !regularFile(tools.fsck) || !regularFile(tools.debugfs):
		p.skip = "e2fsprogs (e2fsck and debugfs) is not installed on the host"
	case !safeName.MatchString(k.Release):
		p.skip = "the kernel release contains characters debugfs can't be given safely"
	}
	if p.skip != "" {
		return p, nil
	}
	partition, ok := rootPartition(v.RootDevice)
	if !ok {
		p.skip = "root device " + v.RootDevice + " is not a partition of the first virtio disk"
		return p, nil
	}
	offset, e := partitionOffset(v.Disk, partition)
	if e != nil {
		p.skip = e.Error()
		return p, nil
	}
	if _, e = readExt4Super(v.Disk, offset); e != nil {
		p.skip = e.Error()
		return p, nil
	}
	p.partition, p.offset = partition, offset
	return p, nil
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
	n, e := strconv.Atoi(rest)
	return n, e == nil && n > 0 && n <= 128 && strconv.Itoa(n) == rest
}

// partitionOffset reads partition n's byte offset from a disk's GPT, with
// 512-byte sectors; partition 0 is the whole disk.
func partitionOffset(disk string, n int) (int64, error) {
	if n == 0 {
		return 0, nil
	}
	f, e := os.Open(disk)
	if e != nil {
		return 0, e
	}
	defer func() { _ = f.Close() }()
	size, e := f.Seek(0, io.SeekEnd)
	if e != nil {
		return 0, e
	}
	header := make([]byte, 92)
	if _, e = f.ReadAt(header, 512); e != nil || string(header[:8]) != "EFI PART" {
		return 0, fmt.Errorf("the disk has no GPT partition table")
	}
	entries := binary.LittleEndian.Uint64(header[72:])
	count := binary.LittleEndian.Uint32(header[80:])
	entrySize := binary.LittleEndian.Uint32(header[84:])
	if uint32(n) > count || entrySize < 128 || entrySize > 4096 || entries > uint64(size)/512 {
		return 0, fmt.Errorf("the disk's GPT has no partition %d", n)
	}
	entry := make([]byte, 48)
	at := int64(entries)*512 + int64(n-1)*int64(entrySize)
	if _, e = f.ReadAt(entry, at); e != nil {
		return 0, fmt.Errorf("the disk's GPT has no partition %d", n)
	}
	first := binary.LittleEndian.Uint64(entry[32:])
	last := binary.LittleEndian.Uint64(entry[40:])
	if bytes.Equal(entry[:16], make([]byte, 16)) || first == 0 || last < first || last >= uint64(size)/512 {
		return 0, fmt.Errorf("the disk's GPT has no partition %d", n)
	}
	return int64(first) * 512, nil
}

// ext4Super is what vmlabd reads from a guest superblock itself: enough to
// recognize ext2/3/4 and to tell whether it was left dirty.
type ext4Super struct{ dirty bool }

func readExt4Super(disk string, offset int64) (ext4Super, error) {
	var s ext4Super
	f, e := os.Open(disk)
	if e != nil {
		return s, e
	}
	defer func() { _ = f.Close() }()
	b := make([]byte, 1024)
	if _, e = f.ReadAt(b, offset+1024); e != nil {
		return s, fmt.Errorf("the root file system is not ext2, ext3 or ext4")
	}
	if binary.LittleEndian.Uint16(b[0x38:]) != ext4Magic {
		return s, fmt.Errorf("the root file system is not ext2, ext3 or ext4")
	}
	state := binary.LittleEndian.Uint16(b[0x3A:])
	incompat := binary.LittleEndian.Uint32(b[0x60:])
	rocompat := binary.LittleEndian.Uint32(b[0x64:])
	s.dirty = state&1 == 0 || state&ext4StateErrors != 0 || incompat&ext4IncompatRecove != 0 || rocompat&ext4RocompatOrphan != 0
	return s, nil
}

// exitCode is a failed command's exit status, or -1.
func exitCode(e error) int {
	var x interface{ ExitCode() int }
	if errors.As(e, &x) {
		return x.ExitCode()
	}
	return -1
}

// writeLinuxModules writes v's module tree into its root before boot, or
// records why the seed script is left to do it. It returns the log text.
func (c *Controller) writeLinuxModules(v model.VM, k model.Kernel, files []kernelFile, repair bool) (string, error) {
	p, e := c.planLinuxModules(v, k, files)
	if e != nil || !p.applies || p.release == "" {
		return "", e
	}
	if p.skip != "" {
		return "modules: left to the guest at boot: " + p.skip + "\n", nil
	}
	text := ""
	e = attachLinuxRoot(c, v, p, func(image string) error {
		var e error
		text, e = c.installLinuxModules(v, k, p, image, repair)
		return e
	})
	return text, e
}

// attachLinuxRoot runs fn with the device of v's root partition. e2fsprogs
// gets a block device, not DISK?offset=N: e2fsck reopens the file system
// after replaying a journal and drops the offset then.
var attachLinuxRoot = func(c *Controller, v model.VM, p ext4Plan, fn func(string) error) error {
	run := func(disk string) error {
		device := c.platform.partitionDevice(disk, p.partition)
		for i := 0; i < 50 && !exists(device); i++ {
			time.Sleep(100 * time.Millisecond) // partition nodes appear after the scan
		}
		if !exists(device) {
			return fmt.Errorf("partition %d of VM %s's disk did not appear as %s", p.partition, v.Name, device)
		}
		return fn(device)
	}
	if v.StorageBackend == config.StorageFile {
		return c.withImage(v.Disk, filepath.Join(c.runtime(v.Name), "mount"), run)
	}
	return run(v.Disk)
}

// installLinuxModules checks the root at image and writes the module tree.
func (c *Controller) installLinuxModules(v model.VM, k model.Kernel, p ext4Plan, image string, repair bool) (string, error) {
	tools := c.platform.ext4Tools()
	super, e := readExt4Super(v.Disk, p.offset)
	if e != nil {
		return "", e
	}
	marker := "/lib/modules/" + p.release + "/" + modulesMarker
	if !super.dirty && !repair {
		o, e := c.Runner.Run(c.ctx, tools.debugfs, []string{"-R", "cat " + marker, image}, nil)
		if e == nil && strings.TrimSpace(string(o.Stdout)) == k.ManifestSHA256 {
			return "modules: " + p.release + " already installed\n", nil
		}
	}
	log, e := c.checkExt4(tools.fsck, image, repair)
	if e != nil {
		return log, e
	}
	index, e := c.depmodFiles(v, p, tools.depmod)
	if e != nil {
		return log, e
	}
	// Without depmod on the host the kernel's own index is used. It can't
	// list out-of-tree modules, so then the marker is left out and the seed
	// script reinstalls the tree and runs depmod at boot.
	files, withMarker, note := p.files, true, ""
	if index != nil {
		files = slices.Concat(slices.DeleteFunc(slices.Clone(p.files), func(f kernelFile) bool { return depmodOutput(path.Base(f.rel)) }), index)
	} else if !slices.ContainsFunc(p.files, func(f kernelFile) bool { return path.Base(f.rel) == "modules.dep" }) {
		return log + "modules: left to the guest at boot: the kernel has no modules.dep and this host has no depmod\n", nil
	} else if slices.ContainsFunc(p.files, func(f kernelFile) bool { return f.role != "" }) {
		withMarker, note = false, "; the guest indexes its out-of-tree modules at boot (no depmod on this host)"
	}
	script, count, e := c.modulesScript(v, p, tools.debugfs, image, k.ManifestSHA256, files, withMarker)
	if e != nil {
		return log, e
	}
	if e = c.debugfs(tools.debugfs, image, script); e != nil {
		return log, fmt.Errorf("writing modules into VM %s's root: %w; use vm start %s --repair", v.Name, e, v.Name)
	}
	if o, e := c.Runner.Run(c.ctx, tools.fsck, []string{"-fn", image}, nil); e != nil {
		return log + string(o.Stdout), fmt.Errorf("VM %s's root is inconsistent after writing its modules; use vm start %s --repair: %w", v.Name, v.Name, e)
	}
	return log + fmt.Sprintf("modules: wrote %d files of %s%s\n", count, p.release, note), nil
}

// checkExt4 replays the journal and preens, as the guest would at boot. A
// panicked guest leaves needs_recovery set, which ext4's clean flag doesn't
// show, so it always runs. With repair, e2fsck -y fixes everything first.
func (c *Controller) checkExt4(fsck, image string, repair bool) (string, error) {
	out := ""
	if repair {
		o, e := c.Runner.Run(c.ctx, fsck, []string{"-fy", image}, nil)
		out += string(o.Stdout)
		if code := exitCode(e); e != nil && code != 1 && code != 2 {
			return out, e
		}
	}
	o, e := c.Runner.Run(c.ctx, fsck, []string{"-p", image}, nil)
	out += string(o.Stdout) + string(o.Stderr)
	switch code := exitCode(e); {
	case e == nil, code == 1, code == 2:
		return out, nil
	case code == 4:
		return out, errDamaged
	default:
		return out, e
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
func (c *Controller) depmodFiles(v model.VM, p ext4Plan, depmod string) ([]kernelFile, error) {
	if depmod == "" || !regularFile(depmod) {
		return nil, nil
	}
	stage := filepath.Join(c.runtime(v.Name), "depmod")
	if e := os.RemoveAll(stage); e != nil {
		return nil, e
	}
	if e := os.MkdirAll(filepath.Join(stage, "lib", "modules", p.release), 0700); e != nil {
		return nil, e
	}
	for _, f := range p.files {
		if depmodOutput(path.Base(f.rel)) {
			continue
		}
		link := filepath.Join(stage, filepath.FromSlash(f.rel))
		if e := os.MkdirAll(filepath.Dir(link), 0700); e != nil {
			return nil, e
		}
		if e := os.Symlink(f.abs, link); e != nil {
			return nil, e
		}
	}
	if _, e := c.run(depmod, "-b", stage, p.release); e != nil {
		return nil, e
	}
	dir := filepath.Join(stage, "lib", "modules", p.release)
	entries, e := os.ReadDir(dir)
	if e != nil {
		return nil, e
	}
	out := []kernelFile{}
	for _, d := range entries {
		if d.Type().IsRegular() && depmodOutput(d.Name()) {
			out = append(out, kernelFile{rel: "lib/modules/" + p.release + "/" + d.Name(), abs: filepath.Join(dir, d.Name())})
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
	kind, target, e := c.debugfsStat(debugfs, image, lib)
	switch {
	case e != nil:
		return "", false, e
	case kind == "symlink":
		if !strings.HasPrefix(target, "/") {
			target = "/" + target
		}
		lib = path.Clean(target)
		if kind, _, e = c.debugfsStat(debugfs, image, lib); e != nil {
			return "", false, e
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
	kind, _, e = c.debugfsStat(debugfs, image, dir)
	switch {
	case e != nil:
		return "", false, e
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
func (c *Controller) debugfsStat(debugfs, image, p string) (kind, target string, err error) {
	o, e := c.Runner.Run(c.ctx, debugfs, []string{"-R", "stat " + p, image}, nil)
	if e != nil {
		return "", "", e
	}
	if msg := debugfsErrors(o.Stderr); msg != "" {
		if strings.Contains(msg, "File not found") {
			return "", "", nil
		}
		return "", "", errors.New(msg)
	}
	if m := statType.FindStringSubmatch(string(o.Stdout)); m != nil {
		kind = m[1]
	}
	if m := statLink.FindStringSubmatch(string(o.Stdout)); m != nil {
		target = m[1]
	} else if kind == "symlink" {
		return "", "", fmt.Errorf("the guest's %s is a symlink vmlab can't read", p)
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
		listed, e := c.listDirs(debugfs, image, abs)
		if e != nil {
			return nil, e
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
	o, e := c.Runner.Run(c.ctx, debugfs, []string{"-f", "-", image}, []byte(script.String()))
	if e != nil {
		return nil, e
	}
	if msg := debugfsErrors(o.Stderr); msg != "" {
		return nil, errors.New(msg)
	}
	out := map[string][]treeEntry{}
	current := ""
	for _, line := range strings.Split(string(o.Stdout), "\n") {
		if d, ok := strings.CutPrefix(line, "debugfs: ls -p "); ok {
			current = d
			continue
		}
		if line == "" {
			continue
		}
		m := lsLine.FindStringSubmatch(line)
		if m == nil || current == "" {
			return nil, fmt.Errorf("unexpected debugfs output %q", line)
		}
		name := m[5]
		if name == "." || name == ".." {
			continue
		}
		if !safeName.MatchString(name) {
			return nil, fmt.Errorf("the guest's module tree has a name vmlab can't handle safely: %q", name)
		}
		mode, e := strconv.ParseUint(m[2], 8, 32)
		if e != nil {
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
	o, e := c.Runner.Run(c.ctx, debugfs, []string{"-w", "-f", "-", image}, []byte(script))
	if e != nil {
		return e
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
func (c *Controller) modulesScript(v model.VM, p ext4Plan, debugfs, image, manifest string, files []kernelFile, marker bool) (string, int, error) {
	r := p.release
	base, exists, e := c.modulesDir(debugfs, image)
	if e != nil {
		return "", 0, e
	}
	old := []treeEntry{}
	if exists {
		if old, e = c.listTrees(debugfs, image, base, []string{r, r + ".vmlab-new", r + ".vmlab-old"}); e != nil {
			return "", 0, e
		}
	}
	markerFile := filepath.Join(c.runtime(v.Name), "modules-manifest")
	if e = os.WriteFile(markerFile, []byte(manifest+"\n"), 0600); e != nil {
		return "", 0, e
	}
	var s strings.Builder
	if !exists {
		fmt.Fprintf(&s, "mkdir %s\n", base)
	}
	// Every path is absolute, so a command that fails can't make a later
	// one write somewhere else.
	for _, o := range old {
		if o.dir {
			fmt.Fprintf(&s, "rmdir %s/%s\n", base, o.path)
		} else {
			fmt.Fprintf(&s, "rm %s/%s\n", base, o.path)
		}
	}
	if marker {
		files = append(slices.Clone(files), kernelFile{rel: "lib/modules/" + r + "/" + modulesMarker, abs: markerFile})
	}
	prefix := "lib/modules/" + r + "/"
	made := map[string]bool{"": true}
	var mkdir func(string)
	mkdir = func(d string) {
		if made[d] {
			return
		}
		mkdir(path.Dir(d))
		made[d] = true
		fmt.Fprintf(&s, "mkdir %[1]s/%[2]s\nsif %[1]s/%[2]s mode 040755\nsif %[1]s/%[2]s uid 0\nsif %[1]s/%[2]s gid 0\n", base, d)
	}
	made["."] = true
	written := map[string]bool{}
	for _, f := range files {
		rel := r + "/" + strings.TrimPrefix(f.rel, prefix)
		if written[rel] {
			continue
		}
		written[rel] = true
		for _, part := range strings.Split(rel, "/") {
			if !safeName.MatchString(part) || part == "." || part == ".." {
				return "", 0, fmt.Errorf("module path %s can't be given to debugfs safely", f.rel)
			}
		}
		if !filepath.IsAbs(f.abs) || strings.ContainsAny(f.abs, " \t\n\"'\\") {
			return "", 0, fmt.Errorf("store path %s can't be given to debugfs safely", f.abs)
		}
		mkdir(path.Dir(rel))
		fmt.Fprintf(&s, "write %[3]s %[1]s/%[2]s\nsif %[1]s/%[2]s mode 0100644\nsif %[1]s/%[2]s uid 0\nsif %[1]s/%[2]s gid 0\n", base, rel, f.abs)
	}
	return s.String(), len(written), nil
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
