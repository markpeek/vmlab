package controller

import (
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"vmlab/internal/config"
	"vmlab/internal/model"
	"vmlab/internal/runner"
)

func TestRootPartition(t *testing.T) {
	for device, want := range map[string]int{"/dev/vda": 0, "/dev/vda1": 1, "/dev/vda15": 15} {
		if n, ok := rootPartition(device); !ok || n != want {
			t.Fatal(device, n, ok)
		}
	}
	for _, device := range []string{"/dev/vdb1", "/dev/sda1", "/dev/vda0", "/dev/vda01", "/dev/vda1x", "LABEL=root", "/dev/vda129"} {
		if _, ok := rootPartition(device); ok {
			t.Fatal(device)
		}
	}
}

// writeGPT gives a disk image a GPT whose partition n starts at first.
func writeGPT(t *testing.T, disk string, n int, first, last uint64) {
	t.Helper()
	f, e := os.OpenFile(disk, os.O_RDWR, 0)
	if e != nil {
		t.Fatal(e)
	}
	defer func() { _ = f.Close() }()
	header := make([]byte, 92)
	copy(header, "EFI PART")
	binary.LittleEndian.PutUint64(header[72:], 2)
	binary.LittleEndian.PutUint32(header[80:], 128)
	binary.LittleEndian.PutUint32(header[84:], 128)
	entry := make([]byte, 128)
	entry[0] = 0xAF // any non-zero type GUID
	binary.LittleEndian.PutUint64(entry[32:], first)
	binary.LittleEndian.PutUint64(entry[40:], last)
	if _, e = f.WriteAt(header, 512); e != nil {
		t.Fatal(e)
	}
	if _, e = f.WriteAt(entry, 1024+int64(n-1)*128); e != nil {
		t.Fatal(e)
	}
}

func TestPartitionOffset(t *testing.T) {
	disk := filepath.Join(t.TempDir(), "disk")
	if e := os.WriteFile(disk, make([]byte, 1<<20), 0600); e != nil {
		t.Fatal(e)
	}
	if _, e := partitionOffset(disk, 1); e == nil || !strings.Contains(e.Error(), "no GPT") {
		t.Fatal(e)
	}
	writeGPT(t, disk, 2, 1024, 2047)
	if off, e := partitionOffset(disk, 2); e != nil || off != 1024*512 {
		t.Fatal(off, e)
	}
	for _, n := range []int{1, 3, 129} {
		if _, e := partitionOffset(disk, n); e == nil {
			t.Fatal("found partition", n)
		}
	}
	writeGPT(t, disk, 1, 1024, 4096) // ends past the disk
	if _, e := partitionOffset(disk, 1); e == nil {
		t.Fatal("accepted a partition past the end of the disk")
	}
	if off, e := partitionOffset(disk, 0); e != nil || off != 0 {
		t.Fatal(off, e)
	}
}

func TestReadExt4Super(t *testing.T) {
	disk := filepath.Join(t.TempDir(), "disk")
	b := make([]byte, 4096)
	if e := os.WriteFile(disk, b, 0600); e != nil {
		t.Fatal(e)
	}
	if _, e := readExt4Super(disk, 0); e == nil {
		t.Fatal("accepted a disk with no superblock")
	}
	for _, tc := range []struct {
		state           uint16
		incompat, rocom uint32
		dirty           bool
	}{
		{1, 0, 0, false},
		{0, 0, 0, true},
		{1 | ext4StateErrors, 0, 0, true},
		{1, ext4IncompatRecove, 0, true},
		{1, 0, ext4RocompatOrphan, true},
	} {
		sb := b[1024:2048]
		binary.LittleEndian.PutUint16(sb[0x38:], ext4Magic)
		binary.LittleEndian.PutUint16(sb[0x3A:], tc.state)
		binary.LittleEndian.PutUint32(sb[0x60:], tc.incompat)
		binary.LittleEndian.PutUint32(sb[0x64:], tc.rocom)
		if e := os.WriteFile(disk, b, 0600); e != nil {
			t.Fatal(e)
		}
		if s, e := readExt4Super(disk, 0); e != nil || s.dirty != tc.dirty {
			t.Fatal(tc, s, e)
		}
	}
}

// ext4Fixture is a real GPT disk image with an ext4 root on partition 1,
// made with the host's e2fsprogs.
func ext4Fixture(t *testing.T) (*Controller, model.VM, string) {
	t.Helper()
	tools := (&linuxPlatform{}).ext4Tools()
	mkfs := "/usr/sbin/mkfs.ext4"
	for _, p := range []string{tools.fsck, tools.debugfs, mkfs} {
		if !regularFile(p) {
			t.Skip("e2fsprogs is not installed")
		}
	}
	_, _, c := qemuController(t, "file")
	c.Config.DryRun = false
	c.Runner = &runner.Real{}
	c.platform = &linuxPlatform{c: c}
	dir := t.TempDir()
	disk := filepath.Join(dir, "disk.raw")
	if e := os.WriteFile(disk, nil, 0600); e != nil {
		t.Fatal(e)
	}
	if e := os.Truncate(disk, 64<<20); e != nil {
		t.Fatal(e)
	}
	writeGPT(t, disk, 1, 2048, 131000)
	if o, e := exec.Command(mkfs, "-q", "-F", "-E", "offset=1048576", disk, "60M").CombinedOutput(); e != nil {
		t.Fatal(string(o), e)
	}
	image := disk + "?offset=1048576"
	debugfsRun(t, image, "mkdir /usr\nmkdir /usr/lib\nsymlink /lib usr/lib\n")
	if e := os.MkdirAll(c.runtime("lin"), 0700); e != nil {
		t.Fatal(e)
	}
	attach := attachLinuxRoot
	t.Cleanup(func() { attachLinuxRoot = attach })
	attachLinuxRoot = func(_ *Controller, _ model.VM, p ext4Plan, fn func(string) error) error {
		return fn(fmt.Sprintf("%s?offset=%d", disk, p.offset))
	}
	v := model.VM{
		Name:           "lin",
		GuestOSName:    model.Linux,
		HypervisorName: config.QEMU,
		RootDevice:     "/dev/vda1",
		Disk:           disk,
	}
	return c, v, image
}

func debugfsRun(t *testing.T, image, script string) string {
	t.Helper()
	cmd := exec.Command("/usr/sbin/debugfs", "-w", "-f", "-", image)
	cmd.Stdin = strings.NewReader(script)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	o, e := cmd.Output()
	if msg := debugfsErrors([]byte(stderr.String())); e != nil || msg != "" {
		t.Fatal(msg, e)
	}
	return string(o)
}

func fsckClean(t *testing.T, image string) {
	t.Helper()
	if o, e := exec.Command("/usr/sbin/e2fsck", "-fn", image).CombinedOutput(); e != nil {
		t.Fatal(string(o), e)
	}
}

// testKernel is a Linux kernel with a module tree whose files are in dir.
func testKernel(t *testing.T, release string, names ...string) (model.Kernel, []kernelFile) {
	t.Helper()
	dir := t.TempDir()
	k := model.Kernel{Release: release, ManifestSHA256: strings.Repeat("ab", 32)}
	files := []kernelFile{{rel: "bzImage", abs: filepath.Join(dir, "bzImage")}}
	for _, n := range names {
		abs := filepath.Join(dir, strings.ReplaceAll(n, "/", "_"))
		files = append(files, kernelFile{rel: "lib/modules/" + release + "/" + n, abs: abs})
	}
	for _, f := range files {
		if e := os.WriteFile(f.abs, []byte("contents of "+f.rel), 0600); e != nil {
			t.Fatal(e)
		}
	}
	return k, files
}

func TestInstallLinuxModules(t *testing.T) {
	c, v, image := ext4Fixture(t)
	const r = "6.12.0-test"
	// An earlier tree of the same release, and a half-installed one the
	// seed script left, both go.
	debugfsRun(t, image, "mkdir /usr/lib/modules\nmkdir /usr/lib/modules/"+r+"\nmkdir /usr/lib/modules/"+r+"/kernel\nwrite /etc/os-release /usr/lib/modules/"+r+"/kernel/stale.ko\nmkdir /usr/lib/modules/"+r+".vmlab-new\nwrite /etc/os-release /usr/lib/modules/"+r+".vmlab-new/x.ko\nmkdir /usr/lib/modules/6.1.0-other\n")
	k, files := testKernel(t, r, "kernel/drivers/a.ko.xz", "kernel/fs/vfat.ko.xz", "modules.dep", "extra/mine.ko")
	text, e := c.writeLinuxModules(v, k, files, false)
	if e != nil || !strings.Contains(text, "modules: wrote ") || !strings.Contains(text, " files of "+r+"\n") {
		t.Fatal(text, e)
	}
	fsckClean(t, image)
	ls := debugfsRun(t, image, "ls -p /lib/modules\nls -p /lib/modules/"+r+"\nls -p /lib/modules/"+r+"/kernel\nstat /lib/modules/"+r+"/kernel/fs/vfat.ko.xz\ncat /lib/modules/"+r+"/"+modulesMarker+"\ncat /lib/modules/"+r+"/extra/mine.ko\ncat /lib/modules/"+r+"/modules.dep\n")
	for _, want := range []string{"/6.1.0-other/", "/modules.dep/", "/extra/", "Mode:  0644", "User:     0   Group:     0", k.ManifestSHA256, "contents of lib/modules/" + r + "/extra/mine.ko", "extra/mine.ko:", "/modules.alias/"} {
		if !strings.Contains(ls, want) {
			t.Fatal(want, "\n", ls)
		}
	}
	for _, gone := range []string{"stale.ko", ".vmlab-new"} {
		if strings.Contains(ls, gone) {
			t.Fatal(gone, "\n", ls)
		}
	}
	// The next start finds the tree in place and changes nothing.
	if text, e = c.writeLinuxModules(v, k, files, false); e != nil || !strings.Contains(text, "already installed") {
		t.Fatal(text, e)
	}
	// A new build replaces it, dropping the out-of-tree module.
	k.ManifestSHA256 = strings.Repeat("cd", 32)
	k2, files2 := testKernel(t, r, "kernel/drivers/a.ko.xz", "modules.dep")
	k2.ManifestSHA256 = k.ManifestSHA256
	if text, e = c.writeLinuxModules(v, k2, files2, false); e != nil || !strings.Contains(text, "modules: wrote ") {
		t.Fatal(text, e)
	}
	fsckClean(t, image)
	if ls = debugfsRun(t, image, "ls -p /lib/modules/"+r+"\n"); strings.Contains(ls, "extra") || strings.Contains(ls, "/fs/") {
		t.Fatal(ls)
	}
}

func TestInstallLinuxModulesRefusesUnsafeNames(t *testing.T) {
	c, v, image := ext4Fixture(t)
	const r = "6.12.0-test"
	// A guest can name files anything; a name with a space could otherwise
	// become a second debugfs argument.
	debugfsRun(t, image, "mkdir /usr/lib/modules\nmkdir /usr/lib/modules/"+r+"\nwrite /etc/os-release \"/usr/lib/modules/"+r+"/a b\"\n")
	k, files := testKernel(t, r, "modules.dep")
	if _, e := c.writeLinuxModules(v, k, files, false); e == nil || !strings.Contains(e.Error(), "can't handle safely") {
		t.Fatal(e)
	}
	fsckClean(t, image)
}

func TestInstallLinuxModulesLeavesOtherRootsToTheSeed(t *testing.T) {
	c, v, _ := ext4Fixture(t)
	k, files := testKernel(t, "6.12.0-test", "modules.dep")
	for _, tc := range []struct {
		change func(*model.VM)
		want   string
	}{
		{func(v *model.VM) { v.RootDevice = "/dev/sda1" }, "not a partition of the first virtio disk"},
		{func(v *model.VM) { v.RootDevice = "/dev/vda2" }, "no partition 2"},
		{func(v *model.VM) { v.RootDevice = "/dev/vda" }, "not ext2, ext3 or ext4"},
	} {
		w := v
		tc.change(&w)
		if text, e := c.writeLinuxModules(w, k, files, false); e != nil || !strings.Contains(text, "left to the guest at boot: ") || !strings.Contains(text, tc.want) {
			t.Fatal(text, e)
		}
	}
	w := v
	w.HypervisorName = config.Bhyve
	if text, e := c.writeLinuxModules(w, k, files, false); e != nil || text != "" {
		t.Fatal(text, e)
	}
}

type exitErr int

func (e exitErr) Error() string { return "exit status " + strconv.Itoa(int(e)) }
func (e exitErr) ExitCode() int { return int(e) }

// codeRunner exits each run of a program with the next of its codes.
type codeRunner struct {
	codes map[string][]int
	runs  []string
}

func (r *codeRunner) Run(_ context.Context, p string, args []string, _ []byte) (runner.Output, error) {
	r.runs = append(r.runs, filepath.Base(p)+" "+args[0])
	codes := r.codes[args[0]]
	if len(codes) == 0 {
		return runner.Output{}, nil
	}
	code := codes[0]
	r.codes[args[0]] = codes[1:]
	if code == 0 {
		return runner.Output{Stdout: []byte("ok\n")}, nil
	}
	return runner.Output{Stdout: []byte("e2fsck said " + strconv.Itoa(code) + "\n")}, exitErr(code)
}

func TestCheckExt4(t *testing.T) {
	_, _, c := qemuController(t, "file")
	for _, tc := range []struct {
		name   string
		repair bool
		codes  map[string][]int
		runs   []string
		err    string
	}{
		{"clean", false, nil, []string{"e2fsck -p"}, ""},
		{"journal replayed", false, map[string][]int{"-p": {1}}, []string{"e2fsck -p"}, ""},
		{"damaged", false, map[string][]int{"-p": {4}}, []string{"e2fsck -p"}, "could not fix"},
		{"unsupported feature", false, map[string][]int{"-p": {8}}, []string{"e2fsck -p"}, "exit status 8"},
		{"repaired", true, map[string][]int{"-fy": {1}}, []string{"e2fsck -fy", "e2fsck -p"}, ""},
		{"repair fails", true, map[string][]int{"-fy": {4}}, []string{"e2fsck -fy"}, "exit status 4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &codeRunner{codes: map[string][]int{}}
			for k, v := range tc.codes {
				r.codes[k] = v
			}
			c.Runner = r
			_, e := c.checkExt4(e2fsck, "disk?offset=1", tc.repair)
			if (tc.err == "") != (e == nil) || e != nil && !strings.Contains(e.Error(), tc.err) {
				t.Fatal(e)
			}
			if !slices.Equal(r.runs, tc.runs) {
				t.Fatal(r.runs)
			}
		})
	}
}

func TestPartitionDevice(t *testing.T) {
	l, f := &linuxPlatform{}, &freebsdPlatform{}
	for _, tc := range []struct{ got, want string }{
		{l.partitionDevice("/dev/loop3", 1), "/dev/loop3p1"},
		{l.partitionDevice("/dev/zvol/tank/vmlab/vms/a/disk", 2), "/dev/zvol/tank/vmlab/vms/a/disk-part2"},
		{l.partitionDevice("/dev/loop3", 0), "/dev/loop3"},
		{f.partitionDevice("/dev/md0", 1), "/dev/md0p1"},
		{f.partitionDevice("/dev/zvol/tank/vmlab/vms/a/disk", 1), "/dev/zvol/tank/vmlab/vms/a/diskp1"},
	} {
		if tc.got != tc.want {
			t.Fatal(tc.got, tc.want)
		}
	}
}

// noDepmod is a Linux host without depmod, as FreeBSD hosts are.
type noDepmod struct{ *linuxPlatform }

func (p noDepmod) ext4Tools() ext4Tools {
	t := p.linuxPlatform.ext4Tools()
	t.depmod = ""
	return t
}

func TestInstallLinuxModulesWithoutDepmod(t *testing.T) {
	c, v, image := ext4Fixture(t)
	c.platform = noDepmod{&linuxPlatform{c: c}}
	const r = "6.12.0-test"
	k, files := testKernel(t, r, "kernel/a.ko", "modules.dep")
	if text, e := c.writeLinuxModules(v, k, files, false); e != nil || !strings.Contains(text, "modules: wrote 3 files") {
		t.Fatal(text, e)
	}
	// The kernel's index can't list an out-of-tree module, so the marker is
	// left out and the seed script reinstalls and indexes the tree at boot.
	files = append(files, kernelFile{
		rel:  "lib/modules/" + r + "/extra/mine.ko",
		abs:  files[1].abs,
		role: model.RoleExtra,
	})
	k.ManifestSHA256 = strings.Repeat("ef", 32)
	if text, e := c.writeLinuxModules(v, k, files, false); e != nil || !strings.Contains(text, "indexes its out-of-tree modules at boot") {
		t.Fatal(text, e)
	}
	fsckClean(t, image)
	if ls := debugfsRun(t, image, "ls -p /lib/modules/"+r+"\nls -p /lib/modules/"+r+"/extra\n"); strings.Contains(ls, modulesMarker) || !strings.Contains(ls, "/mine.ko/") {
		t.Fatal(ls)
	}
	files = files[:2]
	if text, e := c.writeLinuxModules(v, k, files, false); e != nil || !strings.Contains(text, "has no modules.dep and this host has no depmod") {
		t.Fatal(text, e)
	}
}
