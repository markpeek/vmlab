package controller

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"hash/crc32"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"vmlab/internal/model"
	"vmlab/internal/protocol"
	"vmlab/internal/store"
)

// elfWithDebugLink is a minimal little-endian ELF file for machine with a
// .gnu_debuglink section naming debug with checksum crc.
func elfWithDebugLink(machine uint16, debug string, crc uint32) []byte {
	shstrtab := []byte("\x00.shstrtab\x00.gnu_debuglink\x00")
	link := append([]byte(debug), 0)
	for len(link)%4 != 0 {
		link = append(link, 0)
	}
	link = binary.LittleEndian.AppendUint32(link, crc)
	var b bytes.Buffer
	le := binary.LittleEndian
	shoff := uint64(64 + len(shstrtab) + len(link))
	header := make([]byte, 64)
	copy(header, "\x7fELF\x02\x01\x01")
	le.PutUint16(header[16:], 2)
	le.PutUint16(header[18:], machine)
	le.PutUint32(header[20:], 1)
	le.PutUint64(header[40:], shoff)
	le.PutUint16(header[52:], 64)
	le.PutUint16(header[58:], 64)
	le.PutUint16(header[60:], 3)
	le.PutUint16(header[62:], 1)
	b.Write(header)
	b.Write(shstrtab)
	b.Write(link)
	section := func(name, kind uint32, offset, size uint64) {
		s := make([]byte, 64)
		le.PutUint32(s[0:], name)
		le.PutUint32(s[4:], kind)
		le.PutUint64(s[24:], offset)
		le.PutUint64(s[32:], size)
		le.PutUint64(s[48:], 1)
		b.Write(s)
	}
	section(0, 0, 0, 0)
	section(1, 3, 64, uint64(len(shstrtab)))
	section(11, 1, 64+uint64(len(shstrtab)), uint64(len(link)))
	return b.Bytes()
}

// writeKernelTree writes a FreeBSD build tree whose kernel and modules link
// to their debug files. Each file's contents include stamp, so trees with
// different stamps differ in every file.
func writeKernelTree(t *testing.T, dir, stamp string, modules ...string) {
	t.Helper()
	for _, name := range append([]string{"kernel"}, modules...) {
		debug := []byte("debug of " + name + " " + stamp)
		writeTest(t, filepath.Join(dir, name+".debug"), string(debug))
		writeTest(t, filepath.Join(dir, name), string(elfWithDebugLink(machineAMD64, name+".debug", crc32.ChecksumIEEE(debug))))
	}
}

func storeFiles(t *testing.T, c *Controller) []string {
	t.Helper()
	out := []string{}
	_ = filepath.WalkDir(filepath.Join(c.storeDir(), "sha256"), func(p string, d os.DirEntry, e error) error {
		if e == nil && d.Type().IsRegular() {
			out = append(out, filepath.Base(p))
		}
		return nil
	})
	return out
}

func TestKernelsShareStoredFiles(t *testing.T) {
	dir, _, c := testController(t)
	seed(t, c, dir)
	before := len(storeFiles(t, c))
	tree := filepath.Join(dir, "obj")
	writeKernelTree(t, tree, "1", "if_a.ko")
	if _, e := c.registerKernel(protocol.Request{Name: "one", Source: tree}); e != nil {
		t.Fatal(e)
	}
	if got := len(storeFiles(t, c)); got != before+4 {
		t.Fatal("stored", got-before, "files")
	}
	// A rebuilt kernel with the same module stores two new files.
	writeKernelTree(t, tree, "2")
	k, e := c.registerKernel(protocol.Request{Name: "two", Source: tree})
	if e != nil || k.NewBytes == 0 {
		t.Fatal(k.NewBytes, e)
	}
	if got := len(storeFiles(t, c)); got != before+6 {
		t.Fatal("stored", got-before, "files")
	}
	if _, e = c.registerKernel(protocol.Request{Name: "two", Source: tree}); e == nil {
		t.Fatal("replaced a kernel")
	}
	list, e := c.listKernels()
	if e != nil || len(list) != 3 {
		t.Fatal(list, e)
	}
	for _, u := range list {
		if u.Name == "one" && (u.UniqueBytes == 0 || u.UniqueBytes >= u.Bytes) {
			t.Fatalf("%+v", u)
		}
	}
	// A kernel a VM boots can't be removed; once the VM is gone it can, and
	// only the files no other kernel lists go.
	if _, e = c.create(protocol.Request{
		Name:       "uses",
		Template:   "base",
		Kernel:     "one",
		Disposable: true,
	}); e != nil {
		t.Fatal(e)
	}
	if e = c.removeKernel("one"); e == nil || !strings.Contains(e.Error(), "used by uses") {
		t.Fatal(e)
	}
	if e = c.destroy("uses", false); e != nil {
		t.Fatal(e)
	}
	if e = c.removeKernel("one"); e != nil {
		t.Fatal(e)
	}
	if got := len(storeFiles(t, c)); got != before+4 {
		t.Fatal("kept", got-before, "files")
	}
	if e = c.removeKernel("one"); e == nil {
		t.Fatal("removed a missing kernel")
	}
	c.Config.BuildMaxBytes = "100"
	if _, e = c.registerKernel(protocol.Request{Name: "big", Source: tree}); e == nil || !strings.Contains(e.Error(), "build_max_bytes") {
		t.Fatal(e)
	}
}

func TestIncompleteBuildsAreRefused(t *testing.T) {
	dir, _, c := testController(t)
	tree := filepath.Join(dir, "obj")
	writeKernelTree(t, tree, "1", "if_a.ko")
	// The linker has written a new kernel, but not yet its debug file.
	writeTest(t, filepath.Join(tree, "kernel"), string(elfWithDebugLink(machineAMD64, "kernel.debug", 12345)))
	if _, e := c.registerKernel(protocol.Request{Name: "partial", Source: tree}); e == nil || !strings.Contains(e.Error(), "in progress or failed") {
		t.Fatal(e)
	}
	writeKernelTree(t, tree, "1")
	if e := os.Remove(filepath.Join(tree, "if_a.ko.debug")); e != nil {
		t.Fatal(e)
	}
	if _, e := c.registerKernel(protocol.Request{Name: "partial", Source: tree}); e == nil || !strings.Contains(e.Error(), "if_a.ko.debug, which is missing") {
		t.Fatal(e)
	}
	// Linux: the bzImage's release must be the modules'.
	q := filepath.Join(dir, "linux")
	bz := make([]byte, 0x400)
	copy(bz[0x202:], "HdrS")
	binary.LittleEndian.PutUint16(bz[0x20e:], 0x100)
	copy(bz[0x300:], "6.1.0-old (builder@host) #1\x00")
	writeTest(t, filepath.Join(q, "bzImage"), string(bz))
	writeTest(t, filepath.Join(q, "vmlinux"), "vmlinux")
	writeTest(t, filepath.Join(q, "lib/modules/6.12.0/kernel/x.ko"), "ko")
	if _, e := c.registerKernel(protocol.Request{
		Name:    "linux",
		Source:  q,
		Kind:    model.KernelKindBundle,
		GuestOS: model.Linux,
	}); e == nil || !strings.Contains(e.Error(), "bzImage is release 6.1.0-old") {
		t.Fatal(e)
	}
	copy(bz[0x300:], "6.12.0 (builder@host) #1\x00")
	writeTest(t, filepath.Join(q, "bzImage"), string(bz))
	if k, e := c.registerKernel(protocol.Request{
		Name:    "linux",
		Source:  q,
		Kind:    model.KernelKindBundle,
		GuestOS: model.Linux,
	}); e != nil || k.Release != "6.12.0" {
		t.Fatal(k.Release, e)
	}
}

func TestBuildGenerations(t *testing.T) {
	dir, r, c := testController(t)
	seed(t, c, dir)
	c.Config.GenerationsRetain = 2
	tree := filepath.Join(dir, "obj")
	writeKernelTree(t, tree, "1", "if_a.ko")
	v, e := c.create(protocol.Request{
		Name:       "dev",
		Template:   "base",
		Build:      tree,
		Disposable: true,
	})
	if e != nil || v.Build == nil || v.Generation != 1 || v.Kernel != "" {
		t.Fatalf("%+v %v", v, e)
	}
	build := func(want uint32, changed ...string) {
		t.Helper()
		k, e := c.buildVM("dev")
		if e != nil || k.Generation != want || !slices.Equal(k.Changed, changed) {
			t.Fatal(k.Generation, k.Changed, e)
		}
	}
	build(1) // unchanged
	writeKernelTree(t, tree, "2")
	build(2, "kernel", "kernel.debug")
	if v, e = c.start("dev"); e != nil || v.Booted == nil || v.Booted.Kernel != "dev#2" {
		t.Fatalf("%+v %v", v.Booted, e)
	}
	// vm start never reads the tree.
	writeKernelTree(t, tree, "3")
	if _, e = c.stop("dev", false); e != nil {
		t.Fatal(e)
	}
	if v, e = c.start("dev"); e != nil || v.Booted.Kernel != "dev#2" {
		t.Fatal(v.Booted, e)
	}
	if _, e = c.stop("dev", false); e != nil {
		t.Fatal(e)
	}
	build(3, "kernel", "kernel.debug")
	writeKernelTree(t, tree, "4")
	build(4, "kernel", "kernel.debug")
	// Retention keeps the newest two and the booted dev#2.
	gens, e := c.generations("dev")
	numbers := []uint32{}
	for _, g := range gens {
		numbers = append(numbers, g.Generation)
	}
	if e != nil || !slices.Equal(numbers, []uint32{2, 3, 4}) {
		t.Fatal(numbers, e)
	}
	// Going back.
	one := uint32(1)
	if _, e = c.startWith("dev", false, &one); e == nil || !strings.Contains(e.Error(), "no generation 1") {
		t.Fatal(e)
	}
	two := uint32(2)
	if v, e = c.startWith("dev", false, &two); e != nil || v.Generation != 2 || v.Booted.Kernel != "dev#2" {
		t.Fatal(v.Generation, e)
	}
	var argv struct {
		Args []string `json:"args"`
	}
	if e = store.Read(filepath.Join(c.runtime("dev"), "hypervisor-argv.json"), &argv); e != nil {
		t.Fatal(e)
	}
	// Pinning keeps a generation's files under a name.
	pinned, e := c.pinGeneration(protocol.Request{
		Name:       "dev",
		Kernel:     "dev-good",
		Generation: &two,
	})
	if e != nil || pinned.Name != "dev-good" || pinned.VM != "" {
		t.Fatalf("%+v %v", pinned, e)
	}
	use, e := c.listGenerations("dev")
	if e != nil || len(use) != 3 || !use[0].Current || !use[0].BootedNow || !slices.Equal(use[0].PinnedAs, []string{"dev-good"}) {
		t.Fatalf("%+v %v", use, e)
	}
	// A run's kernel survives switching the VM and destroying it.
	if _, e = c.stop("dev", true); e != nil {
		t.Fatal(e)
	}
	run := filepath.Join(c.Config.ArtifactRoot, "dev-1")
	booted, e := c.bootedKernel(func() model.VM { v, _ := c.load("dev"); return v }())
	if e != nil || booted.Name != "dev#2" {
		t.Fatal(booted.Name, e)
	}
	if e = store.Write(filepath.Join(run, "kernel.json"), booted); e != nil {
		t.Fatal(e)
	}
	if v, e = c.setKernel(protocol.Request{Name: "dev", Kernel: "debug"}); e != nil || v.Build != nil || v.Kernel != "debug" {
		t.Fatalf("%+v %v", v, e)
	}
	if e = c.destroy("dev", false); e != nil {
		t.Fatal(e)
	}
	if exists(c.generationDir("dev")) {
		t.Fatal("generations remain")
	}
	if _, e = c.verifiedKernel(booted); e != nil {
		t.Fatal("a run lost its kernel:", e)
	}
	_ = r
}

func TestSetKernelChecksTheGuest(t *testing.T) {
	dir, _, c := testController(t)
	seed(t, c, dir)
	createTest(t, c, "case", false, true)
	if _, e := c.start("case"); e != nil {
		t.Fatal(e)
	}
	if _, e := c.setKernel(protocol.Request{Name: "case", Kernel: "debug"}); e == nil || !strings.Contains(e.Error(), "stop VM") {
		t.Fatal(e)
	}
	if _, e := c.stop("case", true); e != nil {
		t.Fatal(e)
	}
	writeTest(t, filepath.Join(dir, "arm/kernel"), elfHeader(machineARM64))
	writeTest(t, filepath.Join(dir, "arm/kernel.debug"), elfHeader(machineARM64))
	if _, e := c.setKernel(protocol.Request{Name: "case", Build: filepath.Join(dir, "arm")}); e == nil || !strings.Contains(e.Error(), "is for arm64") {
		t.Fatal(e)
	}
	v, e := c.load("case")
	if e != nil || v.Kernel != "debug" || v.Build != nil {
		t.Fatal("a refused change was kept", v, e)
	}
	for _, r := range []protocol.Request{{Name: "case"}, {
		Name:   "case",
		Kernel: "debug",
		Build:  dir,
	}, {
		Name:       "case",
		ModuleDirs: []string{dir},
		Kernel:     "debug",
	}} {
		if _, e := c.setKernel(r); e == nil {
			t.Fatal("accepted", r)
		}
	}
}

func TestOutOfTreeModules(t *testing.T) {
	dir, _, c := testController(t)
	seed(t, c, dir)
	tree, mods := filepath.Join(dir, "obj"), filepath.Join(dir, "ebpf")
	writeKernelTree(t, tree, "1", "if_a.ko")
	writeKernelTree(t, mods, "1", "ebpf.ko", "ebpf_test.ko")
	if e := os.Remove(filepath.Join(mods, "kernel")); e != nil {
		t.Fatal(e)
	}
	if e := os.Remove(filepath.Join(mods, "kernel.debug")); e != nil {
		t.Fatal(e)
	}
	v, e := c.create(protocol.Request{
		Name:       "dev",
		ModuleDirs: []string{mods},
		Template:   "base",
		Build:      tree,
		Disposable: true,
	})
	if e != nil {
		t.Fatal(e)
	}
	k, e := c.kernelFor(v)
	if e != nil {
		t.Fatal(e)
	}
	roles := map[string]string{}
	for _, f := range k.Files {
		roles[f.Path] = f.Role
	}
	if roles["extra/ebpf.ko"] != model.RoleExtra || roles["extra/ebpf.ko.debug"] != model.RoleExtraDebug || roles["if_a.ko"] != "" || len(k.ModuleDirs) != 1 {
		t.Fatal(roles, k.ModuleDirs)
	}
	// Installed in /boot/modules, without debug files, and removed when the
	// build no longer has them.
	root := filepath.Join(dir, "guest")
	for _, p := range []string{"etc/ssh", "boot/kernel"} {
		if e = os.MkdirAll(filepath.Join(root, p), 0700); e != nil {
			t.Fatal(e)
		}
	}
	writeTest(t, filepath.Join(root, "etc/ssh/sshd_config"), "")
	writeTest(t, filepath.Join(root, "boot/modules/theirs.ko"), "theirs")
	if e = c.configureGuest(v, k, root); e != nil {
		t.Fatal(e)
	}
	for p, want := range map[string]bool{"boot/modules/ebpf.ko": true, "boot/modules/ebpf_test.ko": true, "boot/modules/ebpf.ko.debug": false, "boot/kernel/ebpf.ko": false, "boot/kernel/if_a.ko": true, "boot/modules/theirs.ko": true} {
		if exists(filepath.Join(root, p)) != want {
			t.Fatal(p, want)
		}
	}
	if e = os.Remove(filepath.Join(mods, "ebpf_test.ko")); e != nil {
		t.Fatal(e)
	}
	if k, e = c.buildVM("dev"); e != nil || !slices.Contains(k.Changed, "extra/ebpf_test.ko (removed)") {
		t.Fatal(k.Changed, e)
	}
	if v, e = c.load("dev"); e != nil {
		t.Fatal(e)
	}
	if e = c.configureGuest(v, k, root); e != nil {
		t.Fatal(e)
	}
	if exists(filepath.Join(root, "boot/modules/ebpf_test.ko")) || !exists(filepath.Join(root, "boot/modules/ebpf.ko")) || !exists(filepath.Join(root, "boot/modules/theirs.ko")) {
		t.Fatal("stale module handling")
	}
	// The seed payload carries them to /boot/modules too.
	files, e := c.verifiedKernel(k)
	if e != nil {
		t.Fatal(e)
	}
	payload, e := c.payloadFiles(v, k, files)
	if e != nil {
		t.Fatal(e)
	}
	paths := []string{}
	for _, f := range payload {
		paths = append(paths, f.Path)
	}
	if !slices.Contains(paths, "boot/modules/ebpf.ko") || slices.Contains(paths, "boot/kernel/ebpf.ko") {
		t.Fatal(paths)
	}
	// Analysis loads them, with their debug files, without --module.
	run := filepath.Join(c.Config.ArtifactRoot, "dev-7")
	extras, e := c.extraModules(run, files, map[string]bool{}, false)
	if e != nil || len(extras) != 1 || filepath.Base(extras[0].Module) != "ebpf.ko" || !exists(extras[0].Debug) {
		t.Fatalf("%+v %v", extras, e)
	}
	if extras, e = c.extraModules(run, files, map[string]bool{"ebpf.ko": true}, false); e != nil || len(extras) != 0 {
		t.Fatal("--module didn't take precedence", extras, e)
	}
	// A module also in the kernel's tree, or in two directories, is refused.
	writeKernelTree(t, filepath.Join(dir, "clash"), "1", "if_a.ko")
	if _, e = c.registerKernel(protocol.Request{
		Name:       "clash",
		Source:     tree,
		ModuleDirs: []string{filepath.Join(dir, "clash")},
	}); e == nil || !strings.Contains(e.Error(), "also in the kernel's tree") {
		t.Fatal(e)
	}
	if _, e = c.registerKernel(protocol.Request{
		Name:       "twice",
		Source:     tree,
		ModuleDirs: []string{mods, mods},
	}); e == nil || !strings.Contains(e.Error(), "is in both") {
		t.Fatal(e)
	}
}

func TestLinuxOutOfTreeModules(t *testing.T) {
	dir, _, c := qemuController(t, "zfs")
	seedLinux(t, c, dir)
	mods := filepath.Join(dir, "linux-extra")
	writeTest(t, filepath.Join(mods, "probe.ko"), "probe")
	k, e := c.registerKernel(protocol.Request{
		Name:       "with-extra",
		Source:     filepath.Join(dir, "linux-build"),
		ModuleDirs: []string{mods},
		GuestOS:    model.Linux,
	})
	if e != nil {
		t.Fatal(e)
	}
	found := false
	for _, f := range k.Files {
		found = found || f.Path == "lib/modules/6.12.0-vmlab/extra/probe.ko" && f.Role == model.RoleExtra
	}
	if !found {
		t.Fatal(k.Files)
	}
}

func TestRunExport(t *testing.T) {
	dir, _, c := testController(t)
	seed(t, c, dir)
	v := createTest(t, c, "case", false, true)
	k, e := c.kernelFor(v)
	if e != nil {
		t.Fatal(e)
	}
	run := filepath.Join(c.Config.ArtifactRoot, "case-5")
	if e = store.Write(filepath.Join(run, "kernel.json"), k); e != nil {
		t.Fatal(e)
	}
	out, e := c.exportRun("case")
	if e != nil || out != filepath.Join(run, "kernel") {
		t.Fatal(out, e)
	}
	if b, e := os.ReadFile(filepath.Join(out, "kernel.debug")); e != nil || string(b) != "debug" {
		t.Fatal(string(b), e)
	}
	if _, e = c.exportRun("case"); e != nil {
		t.Fatal("export is not repeatable:", e)
	}
}

func TestMigrationFromSymbolSets(t *testing.T) {
	dir, r, c := testController(t)
	// The layout of releases with symbol sets.
	state := c.Config.StateRoot
	files := []model.KernelFile{{
		Path:   "kernel",
		SHA256: hashOf("old kernel"),
		Bytes:  10,
	}, {
		Path:   "kernel.debug",
		SHA256: hashOf("old debug"),
		Bytes:  9,
	}}
	manifest, e := manifestHash(files)
	if e != nil {
		t.Fatal(e)
	}
	old := map[string]any{"schema_version": 2, "name": "old", "source_kind": "host-build", "source": "/usr/obj/x", "stored_at": filepath.Join(state, "symbol-files/old"), "files": files, "manifest_sha256": manifest, "created_at": 1}
	writeJSON(t, filepath.Join(state, "symbols/old.json"), old)
	writeTest(t, filepath.Join(state, "symbol-files/old/kernel"), "old kernel")
	writeTest(t, filepath.Join(state, "symbol-files/old/kernel.debug"), "old debug")
	seed(t, c, dir)
	vm := createTest(t, c, "vm1", false, true)
	raw := map[string]any{}
	b, _ := os.ReadFile(c.path("vms", "vm1"))
	_ = json.Unmarshal(b, &raw)
	delete(raw, "kernel")
	raw["symbols"], raw["schema_version"] = "old", 2
	writeJSON(t, c.path("vms", "vm1"), raw)
	// A run collected with a symbol set stays analyzable.
	writeJSON(t, filepath.Join(c.Config.ArtifactRoot, "vm1-3/symbols.json"), old)
	c2, e := New(c.Config, r)
	if e != nil {
		t.Fatal(e)
	}
	k, e := c2.namedKernel("old")
	if e != nil || k.ManifestSHA256 != manifest || k.SourceKind != model.KernelKindBuild || k.SchemaVersion != model.SchemaVersion {
		t.Fatalf("%+v %v", k, e)
	}
	if _, e = c2.verifiedKernel(k); e != nil {
		t.Fatal(e)
	}
	v, e := c2.load("vm1")
	if e != nil || v.Kernel != "old" || v.Name != vm.Name {
		t.Fatal(v.Kernel, e)
	}
	run, e := runKernel(filepath.Join(c.Config.ArtifactRoot, "vm1-3"))
	if e != nil || run.ManifestSHA256 != manifest {
		t.Fatal(run, e)
	}
	for _, p := range []string{"symbols", "symbol-files"} {
		if exists(filepath.Join(state, p)) {
			t.Fatal(p, "remains")
		}
	}
	// A second start finds nothing to do.
	if _, e = New(c.Config, r); e != nil {
		t.Fatal(e)
	}
}

func TestMigrationStopsOnDamagedSymbolSet(t *testing.T) {
	_, r, c := testController(t)
	state := c.Config.StateRoot
	files := []model.KernelFile{{
		Path:   "kernel",
		SHA256: hashOf("kernel"),
		Bytes:  6,
	}}
	manifest, _ := manifestHash(files)
	writeJSON(t, filepath.Join(state, "symbols/bad.json"), map[string]any{"schema_version": 2, "name": "bad", "files": files, "manifest_sha256": manifest})
	writeTest(t, filepath.Join(state, "symbol-files/bad/kernel"), "changed")
	if _, e := New(c.Config, r); e == nil || !strings.Contains(e.Error(), "symbol set bad") {
		t.Fatal(e)
	}
	if !exists(filepath.Join(state, "symbol-files/bad/kernel")) || !exists(filepath.Join(state, "symbols/bad.json")) {
		t.Fatal("a failed migration removed the old layout")
	}
}

func TestKernelOperationsThroughHandle(t *testing.T) {
	dir, _, c := testController(t)
	seed(t, c, dir)
	tree := filepath.Join(dir, "obj")
	writeKernelTree(t, tree, "1")
	call := func(r protocol.Request) protocol.Response {
		r.Version = protocol.Version
		return c.Handle(context.Background(), r)
	}
	if r := call(protocol.Request{
		Operation:  protocol.VMCreate,
		Name:       "dev",
		Template:   "base",
		Build:      tree,
		Disposable: true,
	}); !r.OK {
		t.Fatal(r.Message)
	}
	if r := call(protocol.Request{Operation: protocol.VMBuild, Name: "dev"}); !r.OK || !strings.Contains(r.Message, "unchanged") {
		t.Fatal(r)
	}
	writeKernelTree(t, tree, "2")
	if r := call(protocol.Request{Operation: protocol.VMBuild, Name: "dev"}); !r.OK || r.Message != "new generation dev#2" {
		t.Fatal(r)
	}
	if r := call(protocol.Request{Operation: protocol.VMGenerations, Name: "dev"}); !r.OK || !strings.Contains(string(r.Data), `"generation":2`) {
		t.Fatal(r)
	}
	if r := call(protocol.Request{
		Operation: protocol.VMCreate,
		Name:      "neither",
		Template:  "base",
	}); r.OK || !strings.Contains(r.Message, "--kernel NAME or --build DIR") {
		t.Fatal(r)
	}
	if r := call(protocol.Request{Operation: protocol.KernelList}); !r.OK || !strings.Contains(string(r.Data), `"name":"debug"`) {
		t.Fatal(r)
	}
	if r := call(protocol.Request{Operation: protocol.VMGenerations, Name: "neither"}); r.OK {
		t.Fatal(r)
	}
}

func hashOf(s string) string {
	h, _ := hashBytes([]byte(s))
	return h
}

func writeJSON(t *testing.T, p string, v any) {
	t.Helper()
	b, e := json.Marshal(v)
	if e != nil {
		t.Fatal(e)
	}
	writeTest(t, p, string(b))
}

func hashBytes(b []byte) (string, error) {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:]), nil
}
