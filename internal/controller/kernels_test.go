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
	_ = filepath.WalkDir(filepath.Join(c.storeDir(), "sha256"), func(p string, d os.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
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
	if _, err := c.registerKernel(protocol.Request{Name: "one", Source: tree}); err != nil {
		t.Fatal(err)
	}
	if got := len(storeFiles(t, c)); got != before+4 {
		t.Fatal("stored", got-before, "files")
	}
	// A rebuilt kernel with the same module stores two new files.
	writeKernelTree(t, tree, "2")
	kern, err := c.registerKernel(protocol.Request{Name: "two", Source: tree})
	if err != nil || kern.NewBytes == 0 {
		t.Fatal(kern.NewBytes, err)
	}
	if got := len(storeFiles(t, c)); got != before+6 {
		t.Fatal("stored", got-before, "files")
	}
	if _, err = c.registerKernel(protocol.Request{Name: "two", Source: tree}); err == nil {
		t.Fatal("replaced a kernel")
	}
	list, err := c.listKernels()
	if err != nil || len(list) != 3 {
		t.Fatal(list, err)
	}
	for _, u := range list {
		if u.Name == "one" && (u.UniqueBytes == 0 || u.UniqueBytes >= u.Bytes) {
			t.Fatalf("%+v", u)
		}
	}
	// A kernel a VM boots can't be removed; once the VM is gone it can, and
	// only the files no other kernel lists go.
	if _, err = c.create(protocol.Request{
		Name:       "uses",
		Template:   "base",
		Kernel:     "one",
		Disposable: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err = c.removeKernel("one"); err == nil || !strings.Contains(err.Error(), "used by uses") {
		t.Fatal(err)
	}
	if err = c.destroy("uses", false); err != nil {
		t.Fatal(err)
	}
	if err = c.removeKernel("one"); err != nil {
		t.Fatal(err)
	}
	if got := len(storeFiles(t, c)); got != before+4 {
		t.Fatal("kept", got-before, "files")
	}
	if err = c.removeKernel("one"); err == nil {
		t.Fatal("removed a missing kernel")
	}
	c.Config.BuildMaxBytes = "100"
	if _, err = c.registerKernel(protocol.Request{Name: "big", Source: tree}); err == nil || !strings.Contains(err.Error(), "build_max_bytes") {
		t.Fatal(err)
	}
}

func TestIncompleteBuildsAreRefused(t *testing.T) {
	dir, _, c := testController(t)
	tree := filepath.Join(dir, "obj")
	writeKernelTree(t, tree, "1", "if_a.ko")
	// The linker has written a new kernel, but not yet its debug file.
	writeTest(t, filepath.Join(tree, "kernel"), string(elfWithDebugLink(machineAMD64, "kernel.debug", 12345)))
	if _, err := c.registerKernel(protocol.Request{Name: "partial", Source: tree}); err == nil || !strings.Contains(err.Error(), "in progress or failed") {
		t.Fatal(err)
	}
	writeKernelTree(t, tree, "1")
	if err := os.Remove(filepath.Join(tree, "if_a.ko.debug")); err != nil {
		t.Fatal(err)
	}
	if _, err := c.registerKernel(protocol.Request{Name: "partial", Source: tree}); err == nil || !strings.Contains(err.Error(), "if_a.ko.debug, which is missing") {
		t.Fatal(err)
	}
	// Linux: the bzImage's release must be the modules'.
	path := filepath.Join(dir, "linux")
	bz := make([]byte, 0x400)
	copy(bz[0x202:], "HdrS")
	binary.LittleEndian.PutUint16(bz[0x20e:], 0x100)
	copy(bz[0x300:], "6.1.0-old (builder@host) #1\x00")
	writeTest(t, filepath.Join(path, "bzImage"), string(bz))
	writeTest(t, filepath.Join(path, "vmlinux"), "vmlinux")
	writeTest(t, filepath.Join(path, "lib/modules/6.12.0/kernel/x.ko"), "ko")
	if _, err := c.registerKernel(protocol.Request{
		Name:    "linux",
		Source:  path,
		Kind:    model.KernelKindBundle,
		GuestOS: model.Linux,
	}); err == nil || !strings.Contains(err.Error(), "bzImage is release 6.1.0-old") {
		t.Fatal(err)
	}
	copy(bz[0x300:], "6.12.0 (builder@host) #1\x00")
	writeTest(t, filepath.Join(path, "bzImage"), string(bz))
	if kern, err := c.registerKernel(protocol.Request{
		Name:    "linux",
		Source:  path,
		Kind:    model.KernelKindBundle,
		GuestOS: model.Linux,
	}); err != nil || kern.Release != "6.12.0" {
		t.Fatal(kern.Release, err)
	}
}

func TestBuildGenerations(t *testing.T) {
	dir, r, c := testController(t)
	seed(t, c, dir)
	c.Config.GenerationsRetain = 2
	tree := filepath.Join(dir, "obj")
	writeKernelTree(t, tree, "1", "if_a.ko")
	vm, err := c.create(protocol.Request{
		Name:       "dev",
		Template:   "base",
		Build:      tree,
		Disposable: true,
	})
	if err != nil || vm.Build == nil || vm.Generation != 1 || vm.Kernel != "" {
		t.Fatalf("%+v %v", vm, err)
	}
	build := func(want uint32, changed ...string) {
		t.Helper()
		kern, err := c.buildVM("dev")
		if err != nil || kern.Generation != want || !slices.Equal(kern.Changed, changed) {
			t.Fatal(kern.Generation, kern.Changed, err)
		}
	}
	build(1) // unchanged
	writeKernelTree(t, tree, "2")
	build(2, "kernel", "kernel.debug")
	if vm, err = c.start("dev"); err != nil || vm.Booted == nil || vm.Booted.Kernel != "dev#2" {
		t.Fatalf("%+v %v", vm.Booted, err)
	}
	// vm start never reads the tree.
	writeKernelTree(t, tree, "3")
	if _, err = c.stop("dev", false); err != nil {
		t.Fatal(err)
	}
	if vm, err = c.start("dev"); err != nil || vm.Booted.Kernel != "dev#2" {
		t.Fatal(vm.Booted, err)
	}
	if _, err = c.stop("dev", false); err != nil {
		t.Fatal(err)
	}
	build(3, "kernel", "kernel.debug")
	writeKernelTree(t, tree, "4")
	build(4, "kernel", "kernel.debug")
	// Retention keeps the newest two and the booted dev#2.
	gens, err := c.generations("dev")
	numbers := []uint32{}
	for _, g := range gens {
		numbers = append(numbers, g.Generation)
	}
	if err != nil || !slices.Equal(numbers, []uint32{2, 3, 4}) {
		t.Fatal(numbers, err)
	}
	// Going back.
	one := uint32(1)
	if _, err = c.startWith("dev", false, &one); err == nil || !strings.Contains(err.Error(), "no generation 1") {
		t.Fatal(err)
	}
	two := uint32(2)
	if vm, err = c.startWith("dev", false, &two); err != nil || vm.Generation != 2 || vm.Booted.Kernel != "dev#2" {
		t.Fatal(vm.Generation, err)
	}
	var argv struct {
		Args []string `json:"args"`
	}
	if err = store.Read(filepath.Join(c.runtime("dev"), "hypervisor-argv.json"), &argv); err != nil {
		t.Fatal(err)
	}
	// Pinning keeps a generation's files under a name.
	pinned, err := c.pinGeneration(protocol.Request{
		Name:       "dev",
		Kernel:     "dev-good",
		Generation: &two,
	})
	if err != nil || pinned.Name != "dev-good" || pinned.VM != "" {
		t.Fatalf("%+v %v", pinned, err)
	}
	use, err := c.listGenerations("dev")
	if err != nil || len(use) != 3 || !use[0].Current || !use[0].BootedNow || !slices.Equal(use[0].PinnedAs, []string{"dev-good"}) {
		t.Fatalf("%+v %v", use, err)
	}
	// A run's kernel survives switching the VM and destroying it.
	if _, err = c.stop("dev", true); err != nil {
		t.Fatal(err)
	}
	run := filepath.Join(c.Config.ArtifactRoot, "dev-1")
	booted, err := c.bootedKernel(func() model.VM { vm, _ := c.load("dev"); return vm }())
	if err != nil || booted.Name != "dev#2" {
		t.Fatal(booted.Name, err)
	}
	if err = store.Write(filepath.Join(run, "kernel.json"), booted); err != nil {
		t.Fatal(err)
	}
	if vm, err = c.setKernel(protocol.Request{Name: "dev", Kernel: "debug"}); err != nil || vm.Build != nil || vm.Kernel != "debug" {
		t.Fatalf("%+v %v", vm, err)
	}
	if err = c.destroy("dev", false); err != nil {
		t.Fatal(err)
	}
	if exists(c.generationDir("dev")) {
		t.Fatal("generations remain")
	}
	if _, err = c.verifiedKernel(booted); err != nil {
		t.Fatal("a run lost its kernel:", err)
	}
	_ = r
}

func TestSetKernelChecksTheGuest(t *testing.T) {
	dir, _, c := testController(t)
	seed(t, c, dir)
	createTest(t, c, "case", false, true)
	if _, err := c.start("case"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.setKernel(protocol.Request{Name: "case", Kernel: "debug"}); err == nil || !strings.Contains(err.Error(), "stop VM") {
		t.Fatal(err)
	}
	if _, err := c.stop("case", true); err != nil {
		t.Fatal(err)
	}
	writeTest(t, filepath.Join(dir, "arm/kernel"), elfHeader(machineARM64))
	writeTest(t, filepath.Join(dir, "arm/kernel.debug"), elfHeader(machineARM64))
	if _, err := c.setKernel(protocol.Request{Name: "case", Build: filepath.Join(dir, "arm")}); err == nil || !strings.Contains(err.Error(), "is for arm64") {
		t.Fatal(err)
	}
	vm, err := c.load("case")
	if err != nil || vm.Kernel != "debug" || vm.Build != nil {
		t.Fatal("a refused change was kept", vm, err)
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
		if _, err := c.setKernel(r); err == nil {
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
	if err := os.Remove(filepath.Join(mods, "kernel")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(mods, "kernel.debug")); err != nil {
		t.Fatal(err)
	}
	vm, err := c.create(protocol.Request{
		Name:       "dev",
		ModuleDirs: []string{mods},
		Template:   "base",
		Build:      tree,
		Disposable: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	kern, err := c.kernelFor(vm)
	if err != nil {
		t.Fatal(err)
	}
	roles := map[string]string{}
	for _, f := range kern.Files {
		roles[f.Path] = f.Role
	}
	if roles["extra/ebpf.ko"] != model.RoleExtra || roles["extra/ebpf.ko.debug"] != model.RoleExtraDebug || roles["if_a.ko"] != "" || len(kern.ModuleDirs) != 1 {
		t.Fatal(roles, kern.ModuleDirs)
	}
	// Installed in /boot/modules, without debug files, and removed when the
	// build no longer has them.
	root := filepath.Join(dir, "guest")
	for _, p := range []string{"etc/ssh", "boot/kernel"} {
		if err = os.MkdirAll(filepath.Join(root, p), 0700); err != nil {
			t.Fatal(err)
		}
	}
	writeTest(t, filepath.Join(root, "etc/ssh/sshd_config"), "")
	writeTest(t, filepath.Join(root, "boot/modules/theirs.ko"), "theirs")
	if err = c.configureGuest(vm, kern, root); err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]bool{"boot/modules/ebpf.ko": true, "boot/modules/ebpf_test.ko": true, "boot/modules/ebpf.ko.debug": false, "boot/kernel/ebpf.ko": false, "boot/kernel/if_a.ko": true, "boot/modules/theirs.ko": true} {
		if exists(filepath.Join(root, p)) != want {
			t.Fatal(p, want)
		}
	}
	if err = os.Remove(filepath.Join(mods, "ebpf_test.ko")); err != nil {
		t.Fatal(err)
	}
	if kern, err = c.buildVM("dev"); err != nil || !slices.Contains(kern.Changed, "extra/ebpf_test.ko (removed)") {
		t.Fatal(kern.Changed, err)
	}
	if vm, err = c.load("dev"); err != nil {
		t.Fatal(err)
	}
	if err = c.configureGuest(vm, kern, root); err != nil {
		t.Fatal(err)
	}
	if exists(filepath.Join(root, "boot/modules/ebpf_test.ko")) || !exists(filepath.Join(root, "boot/modules/ebpf.ko")) || !exists(filepath.Join(root, "boot/modules/theirs.ko")) {
		t.Fatal("stale module handling")
	}
	// The seed payload carries them to /boot/modules too.
	files, err := c.verifiedKernel(kern)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := c.payloadFiles(vm, kern, files)
	if err != nil {
		t.Fatal(err)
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
	extras, err := c.extraModules(run, files, map[string]bool{}, false)
	if err != nil || len(extras) != 1 || filepath.Base(extras[0].Module) != "ebpf.ko" || !exists(extras[0].Debug) {
		t.Fatalf("%+v %v", extras, err)
	}
	if m := extras[0]; filepath.Base(m.Source) != "ebpf.ko" || filepath.Base(m.DebugSource) != "ebpf.ko.debug" || m.ModuleSHA256 == m.DebugSHA256 || readTest(t, m.Module) == readTest(t, m.Debug) {
		t.Fatalf("the module and its debug file are mixed up: %+v", m)
	}
	// kgdb finds the kernel's own modules and the extras in one tree, by
	// their debug files, and nothing else.
	kld, linked, err := c.kldTree(vm.Name, files, extras)
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"if_a.ko": "debug of if_a.ko 1", "ebpf.ko": "debug of ebpf.ko 1"} {
		if got := readTest(t, filepath.Join(kld, name)); got != want {
			t.Fatalf("%s links to %q", name, got)
		}
	}
	if entries, err := os.ReadDir(kld); err != nil || len(entries) != 2 || linked["if_a.ko"].Source != "if_a.ko" || linked["ebpf.ko"] != extras[0] {
		t.Fatalf("%v %+v %v", entries, linked, err)
	}
	// Symbols kgdb read from the host are reported; the tree's are not.
	ownDebug, err := filepath.EvalSymlinks(filepath.Join(kld, "if_a.ko"))
	if err != nil {
		t.Fatal(err)
	}
	report := "Reading symbols from /k/kernel.debug...\n" +
		"Reading symbols from " + ownDebug + "...\n" +
		"Reading symbols from /boot/kernel/dtrace.ko...\n" +
		"Reading symbols from /usr/lib/debug//boot/kernel/dtrace.ko.debug…\n"
	foreign, used := foreignSymbols(report, "/k/kernel.debug", linked)
	if !slices.Equal(foreign, []string{"/boot/kernel/dtrace.ko", "/usr/lib/debug//boot/kernel/dtrace.ko.debug"}) || !used["if_a.ko"] || used["ebpf.ko"] {
		t.Fatal(foreign, used)
	}
	if extras, err = c.extraModules(run, files, map[string]bool{"ebpf.ko": true}, false); err != nil || len(extras) != 0 {
		t.Fatal("--module didn't take precedence", extras, err)
	}
	// A module also in the kernel's tree, or in two directories, is refused.
	writeKernelTree(t, filepath.Join(dir, "clash"), "1", "if_a.ko")
	if _, err = c.registerKernel(protocol.Request{
		Name:       "clash",
		Source:     tree,
		ModuleDirs: []string{filepath.Join(dir, "clash")},
	}); err == nil || !strings.Contains(err.Error(), "also in the kernel's tree") {
		t.Fatal(err)
	}
	if _, err = c.registerKernel(protocol.Request{
		Name:       "twice",
		Source:     tree,
		ModuleDirs: []string{mods, mods},
	}); err == nil || !strings.Contains(err.Error(), "is in both") {
		t.Fatal(err)
	}
}

func TestLinuxOutOfTreeModules(t *testing.T) {
	dir, _, c := qemuController(t, "zfs")
	seedLinux(t, c, dir)
	mods := filepath.Join(dir, "linux-extra")
	writeTest(t, filepath.Join(mods, "probe.ko"), "probe")
	kern, err := c.registerKernel(protocol.Request{
		Name:       "with-extra",
		Source:     filepath.Join(dir, "linux-build"),
		ModuleDirs: []string{mods},
		GuestOS:    model.Linux,
	})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, f := range kern.Files {
		found = found || f.Path == "lib/modules/6.12.0-vmlab/extra/probe.ko" && f.Role == model.RoleExtra
	}
	if !found {
		t.Fatal(kern.Files)
	}
	// Analysis loads it, though it has no separate debug file.
	files, err := c.verifiedKernel(kern)
	if err != nil {
		t.Fatal(err)
	}
	extras, err := c.extraModules(filepath.Join(c.Config.ArtifactRoot, "dev-8"), files, map[string]bool{}, true)
	if err != nil || len(extras) != 1 || filepath.Base(extras[0].Source) != "probe.ko" || readTest(t, extras[0].Module) != "probe" || extras[0].Debug != "" {
		t.Fatalf("%+v %v", extras, err)
	}
}

func TestRunExport(t *testing.T) {
	dir, _, c := testController(t)
	seed(t, c, dir)
	vm := createTest(t, c, "case", false, true)
	kern, err := c.kernelFor(vm)
	if err != nil {
		t.Fatal(err)
	}
	run := filepath.Join(c.Config.ArtifactRoot, "case-12345")
	if err = store.Write(filepath.Join(run, "kernel.json"), kern); err != nil {
		t.Fatal(err)
	}
	out, err := c.exportRun("case")
	if err != nil || out != filepath.Join(run, "kernel") {
		t.Fatal(out, err)
	}
	if b, err := os.ReadFile(filepath.Join(out, "kernel.debug")); err != nil || string(b) != "debug" {
		t.Fatal(string(b), err)
	}
	if _, err = c.exportRun("case"); err != nil {
		t.Fatal("export is not repeatable:", err)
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
	manifest, err := manifestHash(files)
	if err != nil {
		t.Fatal(err)
	}
	old := map[string]any{"schema_version": 2, "name": "old", "source_kind": "host-build", "source": "/usr/obj/x", "stored_at": filepath.Join(state, "symbol-files/old"), "files": files, "manifest_sha256": manifest, "created_at": 1}
	writeJSON(t, filepath.Join(state, "symbols/old.json"), old)
	writeTest(t, filepath.Join(state, "symbol-files/old/kernel"), "old kernel")
	writeTest(t, filepath.Join(state, "symbol-files/old/kernel.debug"), "old debug")
	seed(t, c, dir)
	created := createTest(t, c, "vm1", false, true)
	raw := map[string]any{}
	data, _ := os.ReadFile(c.path("vms", "vm1"))
	_ = json.Unmarshal(data, &raw)
	delete(raw, "kernel")
	raw["symbols"], raw["schema_version"] = "old", 2
	writeJSON(t, c.path("vms", "vm1"), raw)
	// A run collected with a symbol set stays analyzable.
	writeJSON(t, filepath.Join(c.Config.ArtifactRoot, "vm1-3/symbols.json"), old)
	c2, err := New(c.Config, r)
	if err != nil {
		t.Fatal(err)
	}
	kern, err := c2.namedKernel("old")
	if err != nil || kern.ManifestSHA256 != manifest || kern.SourceKind != model.KernelKindBuild || kern.SchemaVersion != model.SchemaVersion {
		t.Fatalf("%+v %v", kern, err)
	}
	if _, err = c2.verifiedKernel(kern); err != nil {
		t.Fatal(err)
	}
	vm, err := c2.load("vm1")
	if err != nil || vm.Kernel != "old" || vm.Name != created.Name {
		t.Fatal(vm.Kernel, err)
	}
	run, err := runKernel(filepath.Join(c.Config.ArtifactRoot, "vm1-3"))
	if err != nil || run.ManifestSHA256 != manifest {
		t.Fatal(run, err)
	}
	for _, p := range []string{"symbols", "symbol-files"} {
		if exists(filepath.Join(state, p)) {
			t.Fatal(p, "remains")
		}
	}
	// A second start finds nothing to do.
	if _, err = New(c.Config, r); err != nil {
		t.Fatal(err)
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
	if _, err := New(c.Config, r); err == nil || !strings.Contains(err.Error(), "symbol set bad") {
		t.Fatal(err)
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
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	writeTest(t, p, string(b))
}

func hashBytes(b []byte) (string, error) {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:]), nil
}
