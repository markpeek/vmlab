package controller

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"debug/elf"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"vmlab/internal/config"
	"vmlab/internal/model"
	"vmlab/internal/protocol"
	"vmlab/internal/store"
)

// A kernel is a manifest of files in the content store, keyed by SHA-256.
// Named kernels live in state_root/kernels; generations of a VM's build in
// state_root/generations/VM. A stored file is kept while any kernel, or any
// collected run's copy of one, lists it.

var hashRE = regexp.MustCompile(`^[0-9a-f]{64}$`)

func (c *Controller) storeDir() string { return filepath.Join(c.Config.StateRoot, "store") }

// blob is where the content store keeps the file with hash h.
func (c *Controller) blob(h string) string {
	return filepath.Join(c.storeDir(), "sha256", h[:2], h)
}
func (c *Controller) kernelPath(name string) string { return c.path("kernels", name) }
func (c *Controller) generationDir(vm string) string {
	return filepath.Join(c.Config.StateRoot, "generations", vm)
}
func (c *Controller) generationPath(vm string, n uint32) string {
	return filepath.Join(c.generationDir(vm), fmt.Sprintf("%d.json", n))
}

// generationName is how a generation is shown and recorded: VM#N.
func generationName(vm string, n uint32) string { return fmt.Sprintf("%s#%d", vm, n) }

// kernelFile is a verified file of a kernel: its path in the kernel and the
// stored file that holds it.
type kernelFile struct {
	rel, abs, role string
}

// manifestHash identifies a kernel by its files. Paths are relative, so a
// kernel's hash doesn't depend on where its files are stored.
func manifestHash(files []model.KernelFile) (string, error) {
	b, err := json.Marshal(files)
	if err != nil {
		return "", err
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:]), nil
}

// putFile stores the open file in, whose hash was computed from it as want,
// unless the store has it. The stored copy is hashed again, so a source that
// changes during the copy can't produce a file that disagrees with its name.
func (c *Controller) putFile(in *os.File, want string) (stored bool, err error) {
	if !hashRE.MatchString(want) {
		return false, fmt.Errorf("invalid hash")
	}
	dest := c.blob(want)
	// Already stored. A failed Lstat means it isn't; the next call sets
	// err again.
	var info os.FileInfo
	if info, err = os.Lstat(dest); err == nil && info.Mode().IsRegular() {
		return false, nil
	}
	if err = privateDir(filepath.Dir(dest)); err != nil {
		return false, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dest), ".new-")
	if err != nil {
		return false, err
	}
	defer func() {
		if err != nil {
			_ = os.Remove(tmp.Name())
		}
	}()
	if _, err = in.Seek(0, io.SeekStart); err != nil {
		_ = tmp.Close()
		return false, err
	}
	// copy_file_range shares blocks where the file system can.
	if _, err = io.Copy(tmp, in); err != nil {
		_ = tmp.Close()
		return false, err
	}
	if err = tmp.Sync(); err != nil {
		_ = tmp.Close()
		return false, err
	}
	if err = tmp.Close(); err != nil {
		return false, err
	}
	got, err := hashFile(tmp.Name())
	if err != nil {
		return false, err
	}
	if got != want {
		return false, fmt.Errorf("file changed while it was stored")
	}
	if err = os.Chmod(tmp.Name(), 0400); err != nil {
		return false, err
	}
	return true, os.Rename(tmp.Name(), dest)
}

// statKey identifies an unchanged source file between generations.
type statKey struct {
	Dev, Ino uint64
	Size     int64
	MTime    int64
}

func statOf(info fs.FileInfo) (statKey, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return statKey{}, false
	}
	return statKey{uint64(st.Dev), uint64(st.Ino), info.Size(), info.ModTime().UnixNano()}, true
}

// statCache maps a source path to its stat and hash at the last generation.
type statCache map[string]struct {
	Stat statKey `json:"stat"`
	Hash string  `json:"hash"`
}

// kernelSource is what a kernel is taken from.
type kernelSource struct {
	dir, kind, guestOS string
	moduleDirs         []string
}

// sourceFile is a selected file, opened beneath its import root.
type sourceFile struct {
	from, to, role, key string
	root                *os.Root
}

// selectFiles opens the tree and module directories and lists what a kernel
// takes from them. Every returned root must be closed.
func (c *Controller) selectFiles(src kernelSource) (files []sourceFile, release string, roots []*os.Root, canonical string, mods []string, err error) {
	defer func() {
		if err != nil {
			for _, r := range roots {
				_ = r.Close()
			}
			roots = nil
		}
	}()
	open := func(dir string) (*os.Root, string, error) {
		root, rel, source, err := c.openImport(dir)
		if err != nil {
			return nil, "", err
		}
		roots = append(roots, root)
		info, err := root.Stat(rel)
		if err != nil {
			return nil, "", err
		}
		if !info.IsDir() {
			return nil, "", fmt.Errorf("%s must be a directory", dir)
		}
		tree, err := root.OpenRoot(rel)
		if err != nil {
			return nil, "", err
		}
		roots = append(roots, tree)
		return tree, source, nil
	}
	tree, canonical, err := open(src.dir)
	if err != nil {
		return
	}
	add := func(root *os.Root, base string, copies []kernelCopy, role string) {
		for _, f := range copies {
			files = append(files, sourceFile{
				from: f.from,
				to:   f.to,
				role: role,
				key:  base + "/" + f.from,
				root: root,
			})
		}
	}
	if src.guestOS == model.Linux {
		var copies []kernelCopy
		if copies, release, err = linuxKernelFiles(tree.FS(), src.kind); err != nil {
			return
		}
		add(tree, canonical, copies, "")
	} else {
		var candidates []string
		if candidates, err = collectKernelFiles(tree.FS()); err != nil {
			return
		}
		copies := []kernelCopy{}
		kernel, debug := false, false
		for _, p := range candidates {
			kernel = kernel || filepath.Base(p) == "kernel"
			debug = debug || filepath.Base(p) == "kernel.debug"
			copies = append(copies, kernelCopy{p, p})
		}
		if !kernel || !debug {
			err = fmt.Errorf("a FreeBSD kernel source must contain kernel and kernel.debug")
			return
		}
		add(tree, canonical, copies, "")
	}
	own := map[string]bool{}
	for _, f := range files {
		own[path.Base(f.to)] = true
	}
	extras := map[string]string{}
	for _, dir := range src.moduleDirs {
		var root *os.Root
		var source string
		if root, source, err = open(dir); err != nil {
			return
		}
		mods = append(mods, source)
		err = fs.WalkDir(root.FS(), ".", func(file string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			name := entry.Name()
			module := strings.HasSuffix(name, ".ko")
			debug := src.guestOS == model.FreeBSD && strings.HasSuffix(name, ".ko.debug")
			if entry.IsDir() || !module && !debug {
				return nil
			}
			if !entry.Type().IsRegular() {
				return fmt.Errorf("module is not a regular file: %s", file)
			}
			if own[name] {
				return fmt.Errorf("module %s is also in the kernel's tree; the guest would load only one of them", name)
			}
			if other, ok := extras[name]; ok {
				return fmt.Errorf("module %s is in both %s and %s", name, other, source)
			}
			extras[name] = source
			to, role := "extra/"+name, model.RoleExtra
			if debug {
				role = model.RoleExtraDebug
			}
			if src.guestOS == model.Linux {
				if release == "" {
					return fmt.Errorf("out-of-tree Linux modules need the kernel's release")
				}
				to = "lib/modules/" + release + "/extra/" + name
			}
			files = append(files, sourceFile{
				from: file,
				to:   to,
				role: role,
				key:  source + "/" + file,
				root: root,
			})
			return nil
		})
		if err != nil {
			return
		}
	}
	slices.SortFunc(files, func(a, b sourceFile) int { return strings.Compare(a.to, b.to) })
	return
}

// takeKernel stores the files of src and returns the kernel they make. A
// stat cache, when given, skips hashing unchanged source files and is
// updated.
func (c *Controller) takeKernel(src kernelSource, cache statCache) (model.Kernel, error) {
	var kern model.Kernel
	limit, err := config.SizeBytes(c.Config.BuildMaxBytes)
	if err != nil {
		return kern, err
	}
	files, release, roots, canonical, mods, err := c.selectFiles(src)
	if err != nil {
		return kern, err
	}
	defer func() {
		for _, r := range roots {
			_ = r.Close()
		}
	}()
	var total uint64
	seen := map[string]bool{}
	for _, file := range files {
		in, err := openRegular(file.root, file.from)
		if err != nil {
			return kern, err
		}
		info, err := in.Stat()
		if err != nil {
			_ = in.Close()
			return kern, err
		}
		if total += uint64(info.Size()); total > limit {
			_ = in.Close()
			return kern, fmt.Errorf("the kernel's files exceed build_max_bytes (%s)", c.Config.BuildMaxBytes)
		}
		key, statOK := statOf(info)
		hash := ""
		if cached, ok := cache[file.key]; ok && statOK && cached.Stat == key {
			hash = cached.Hash
		}
		if hash == "" || !exists(c.blob(hash)) {
			if hash, err = hashOpen(in); err != nil {
				_ = in.Close()
				return kern, err
			}
		}
		stored, err := c.putFile(in, hash)
		_ = in.Close()
		if err != nil {
			return kern, fmt.Errorf("%s: %w", file.from, err)
		}
		if stored && !seen[hash] {
			kern.NewBytes += uint64(info.Size())
		}
		seen[hash] = true
		if cache != nil && statOK {
			cache[file.key] = struct {
				Stat statKey `json:"stat"`
				Hash string  `json:"hash"`
			}{key, hash}
		}
		kern.Files = append(kern.Files, model.KernelFile{
			Path:   filepath.FromSlash(file.to),
			SHA256: hash,
			Bytes:  uint64(info.Size()),
			Role:   file.role,
		})
	}
	arch := ""
	for _, f := range kern.Files {
		fileArch, err := elfArch(c.blob(f.SHA256))
		if err != nil {
			return kern, fmt.Errorf("%s: %w", f.Path, err)
		}
		if fileArch != "" && arch != "" && fileArch != arch {
			return kern, fmt.Errorf("%s is for %s but other files are for %s", f.Path, fileArch, arch)
		}
		arch = cmp.Or(arch, fileArch)
	}
	if err = c.checkComplete(kern.Files, src.guestOS, release); err != nil {
		return kern, err
	}
	if arch = cmp.Or(arch, model.AMD64); arch != model.AMD64 {
		if src.guestOS != model.FreeBSD {
			return kern, fmt.Errorf("%s kernels must be FreeBSD", arch)
		}
		kern.ArchName = arch
	}
	if kern.ManifestSHA256, err = manifestHash(kern.Files); err != nil {
		return kern, err
	}
	kern.Record, kern.SourceKind, kern.Source, kern.ModuleDirs, kern.Release, kern.CreatedAt = model.NewRecord(), src.kind, canonical, mods, release, c.now()
	if src.guestOS != model.FreeBSD {
		kern.GuestOSName = src.guestOS
	}
	return kern, nil
}

func hashOpen(f *os.File) (string, error) {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// checkComplete refuses a tree caught during or after a failed build. A
// FreeBSD kernel or module records the CRC32 of its debug file in
// .gnu_debuglink; a Linux bzImage records its release.
func (c *Controller) checkComplete(files []model.KernelFile, guestOS, release string) error {
	byPath := map[string]model.KernelFile{}
	for _, f := range files {
		byPath[filepath.ToSlash(f.Path)] = f
	}
	for _, file := range files {
		rel := filepath.ToSlash(file.Path)
		switch {
		case guestOS == model.FreeBSD && (path.Base(rel) == "kernel" || strings.HasSuffix(rel, ".ko")):
			name, crc, ok, err := debugLink(c.blob(file.SHA256))
			if err != nil || !ok {
				continue // not an ELF file, or stripped without a link
			}
			debug, found := byPath[path.Join(path.Dir(rel), name)]
			if !found {
				return fmt.Errorf("%s names debug file %s, which is missing; is the build complete?", rel, name)
			}
			got, err := crcFile(c.blob(debug.SHA256))
			if err != nil {
				return err
			}
			if got != crc {
				return fmt.Errorf("%s doesn't match %s; the build is in progress or failed", rel, debug.Path)
			}
		case guestOS == model.Linux && rel == linuxKernel && release != "":
			version, err := bzImageVersion(c.blob(file.SHA256))
			if err != nil || version == "" {
				continue // not a bzImage with a version string
			}
			if v, _, _ := strings.Cut(version, " "); v != release {
				return fmt.Errorf("bzImage is release %s but the modules are %s; the build is in progress or failed", v, release)
			}
		}
	}
	return nil
}

// debugLink reads the .gnu_debuglink section: a file name, padding to four
// bytes, and the CRC32 of the debug file.
func debugLink(file string) (name string, crc uint32, ok bool, err error) {
	f, err := elf.Open(file)
	if err != nil {
		return "", 0, false, err
	}
	defer func() { _ = f.Close() }()
	s := f.Section(".gnu_debuglink")
	if s == nil {
		return "", 0, false, nil
	}
	b, err := s.Data()
	if err != nil {
		return "", 0, false, err
	}
	end := bytes.IndexByte(b, 0)
	if end <= 0 {
		return "", 0, false, fmt.Errorf("bad .gnu_debuglink in %s", file)
	}
	at := (end + 4) &^ 3
	if at+4 > len(b) || strings.ContainsAny(string(b[:end]), "/\\") {
		return "", 0, false, fmt.Errorf("bad .gnu_debuglink in %s", file)
	}
	return string(b[:end]), f.ByteOrder.Uint32(b[at:]), true, nil
}

func crcFile(p string) (uint32, error) {
	f, err := os.Open(p)
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }()
	h := crc32.NewIEEE()
	_, err = io.Copy(h, f)
	return h.Sum32(), err
}

// bzImageVersion reads the version string a Linux bzImage's setup header
// points to, or "" when the file isn't a bzImage.
func bzImageVersion(file string) (string, error) {
	f, err := os.Open(file)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := make([]byte, 0x210)
	if _, err = io.ReadFull(f, h); err != nil || string(h[0x202:0x206]) != "HdrS" {
		return "", nil
	}
	offset := int64(binary.LittleEndian.Uint16(h[0x20e:])) + 0x200
	b := make([]byte, 256)
	n, _ := f.ReadAt(b, offset)
	if end := bytes.IndexByte(b[:n], 0); end > 0 {
		return string(b[:end]), nil
	}
	return "", nil
}

// sourceFor is how a request names a kernel source.
func kernelKind(kind string) (string, error) {
	switch kind {
	case "", model.KernelKindBuild:
		return model.KernelKindBuild, nil
	case model.KernelKindBundle:
		return model.KernelKindBundle, nil
	}
	return "", fmt.Errorf("kernel kind must be build or bundle")
}

func (c *Controller) registerKernel(r protocol.Request) (model.Kernel, error) {
	var kern model.Kernel
	kind, err := kernelKind(r.Kind)
	if err != nil {
		return kern, err
	}
	osName, err := guestOS(r.GuestOS)
	if err != nil {
		return kern, err
	}
	if exists(c.kernelPath(r.Name)) {
		return kern, fmt.Errorf("kernel %s already exists", r.Name)
	}
	if kern, err = c.takeKernel(kernelSource{
		dir:        r.Source,
		kind:       kind,
		guestOS:    osName,
		moduleDirs: r.ModuleDirs,
	}, nil); err != nil {
		return kern, err
	}
	kern.Name = r.Name
	if err = store.Write(c.kernelPath(r.Name), kern); err != nil {
		return kern, err
	}
	return kern, c.collectGarbage()
}

// namedKernel reads a named kernel.
func (c *Controller) namedKernel(name string) (model.Kernel, error) {
	var kern model.Kernel
	if err := config.Name(name); err != nil {
		return kern, err
	}
	if err := store.Read(c.kernelPath(name), &kern); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return kern, fmt.Errorf("no kernel named %s", name)
		}
		return kern, err
	}
	if kern.Name != name {
		return kern, fmt.Errorf("kernel record %s doesn't match its name", name)
	}
	return kern, nil
}

// generation reads generation n of a VM.
func (c *Controller) generation(vm string, n uint32) (model.Kernel, error) {
	var kern model.Kernel
	if err := store.Read(c.generationPath(vm, n), &kern); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return kern, fmt.Errorf("VM %s has no generation %d", vm, n)
		}
		return kern, err
	}
	if kern.VM != vm || kern.Generation != n || kern.Name != generationName(vm, n) {
		return kern, fmt.Errorf("generation record %d of %s doesn't match", n, vm)
	}
	return kern, nil
}

// kernelFor is the kernel vm boots next.
func (c *Controller) kernelFor(vm model.VM) (model.Kernel, error) {
	if vm.Build != nil {
		return c.generation(vm.Name, vm.Generation)
	}
	return c.namedKernel(vm.Kernel)
}

// verifiedKernel returns a kernel's stored files after checking each against
// its recorded hash, so a tampered store can't reach a guest or analyzer.
func (c *Controller) verifiedKernel(kern model.Kernel) ([]kernelFile, error) {
	out := []kernelFile{}
	for _, f := range kern.Files {
		if !filepath.IsLocal(f.Path) || !hashRE.MatchString(f.SHA256) {
			return nil, fmt.Errorf("unsafe kernel file %s", f.Path)
		}
		abs := c.blob(f.SHA256)
		hash, err := hashFile(abs)
		if err != nil {
			return nil, fmt.Errorf("kernel %s: %s: %w", kern.Name, f.Path, err)
		}
		if hash != f.SHA256 {
			return nil, fmt.Errorf("kernel %s: checksum mismatch for %s", kern.Name, f.Path)
		}
		out = append(out, kernelFile{filepath.ToSlash(f.Path), abs, f.Role})
	}
	return out, nil
}

// kernelChoice validates how a request names a VM's kernel: a named kernel,
// or a build tree with optional module directories.
func kernelChoice(r protocol.Request) (named string, build *model.Build, err error) {
	switch {
	case r.Kernel != "" && r.Build != "":
		return "", nil, fmt.Errorf("use --kernel or --build, not both")
	case r.Kernel != "":
		if len(r.ModuleDirs) > 0 || r.Kind != "" {
			return "", nil, fmt.Errorf("--modules and --kind apply to --build; register a kernel with them instead")
		}
		return r.Kernel, nil, config.Name(r.Kernel)
	case r.Build != "":
		kind, err := kernelKind(r.Kind)
		return "", &model.Build{
			Source:     r.Build,
			ModuleDirs: r.ModuleDirs,
			Kind:       kind,
		}, err
	}
	return "", nil, fmt.Errorf("a VM needs --kernel NAME or --build DIR")
}

// takeGeneration stores a new generation of vm's build if the build changed,
// and makes the newest generation vm's current one. It reports whether a
// generation was made.
func (c *Controller) takeGeneration(vm *model.VM, guestOS string) (model.Kernel, bool, error) {
	var kern model.Kernel
	if vm.Build == nil {
		return kern, false, fmt.Errorf("VM %s boots kernel %s and has no build", vm.Name, vm.Kernel)
	}
	if err := privateDir(c.generationDir(vm.Name)); err != nil {
		return kern, false, err
	}
	cachePath := filepath.Join(c.generationDir(vm.Name), "cache.json")
	cache := statCache{}
	if b, err := os.ReadFile(cachePath); err == nil {
		_ = json.Unmarshal(b, &cache)
	}
	kern, err := c.takeKernel(kernelSource{
		dir:        vm.Build.Source,
		kind:       vm.Build.Kind,
		guestOS:    guestOS,
		moduleDirs: vm.Build.ModuleDirs,
	}, cache)
	if err != nil {
		return kern, false, err
	}
	if b, err := json.Marshal(cache); err == nil {
		_ = os.WriteFile(cachePath, b, 0600)
	}
	gens, err := c.generations(vm.Name)
	if err != nil {
		return kern, false, err
	}
	if len(gens) > 0 {
		last := gens[len(gens)-1]
		if last.ManifestSHA256 == kern.ManifestSHA256 {
			vm.Generation = last.Generation
			return last, false, nil
		}
		before := map[string]string{}
		for _, f := range last.Files {
			before[f.Path] = f.SHA256
		}
		for _, f := range kern.Files {
			if before[f.Path] != f.SHA256 {
				kern.Changed = append(kern.Changed, f.Path)
			}
			delete(before, f.Path)
		}
		for p := range before {
			kern.Changed = append(kern.Changed, p+" (removed)")
		}
		slices.Sort(kern.Changed)
		kern.Generation = last.Generation + 1
	} else {
		kern.Generation = 1
	}
	kern.VM, kern.Name = vm.Name, generationName(vm.Name, kern.Generation)
	if err = store.Write(c.generationPath(vm.Name, kern.Generation), kern); err != nil {
		return kern, false, err
	}
	vm.Generation = kern.Generation
	return kern, true, nil
}

// generations lists a VM's generation records, oldest first.
func (c *Controller) generations(vm string) ([]model.Kernel, error) {
	entries, err := os.ReadDir(c.generationDir(vm))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out := []model.Kernel{}
	for _, entry := range entries {
		n, err := strconv.ParseUint(strings.TrimSuffix(entry.Name(), ".json"), 10, 32)
		if err != nil || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		kern, err := c.generation(vm, uint32(n))
		if err != nil {
			return nil, err
		}
		out = append(out, kern)
	}
	slices.SortFunc(out, func(a, b model.Kernel) int { return cmp.Compare(a.Generation, b.Generation) })
	return out, nil
}

// pruneGenerations removes generations of vm beyond generations_retain,
// keeping its current and last-booted ones. Collected runs keep their own
// copy of the kernel they used.
func (c *Controller) pruneGenerations(vm model.VM) error {
	gens, err := c.generations(vm.Name)
	if err != nil {
		return err
	}
	for i, kern := range gens {
		keep := len(gens)-i <= c.Config.GenerationsRetain || kern.Generation == vm.Generation ||
			vm.Booted != nil && vm.Booted.Kernel == kern.Name
		if !keep {
			if err = os.Remove(c.generationPath(vm.Name, kern.Generation)); err != nil {
				return err
			}
		}
	}
	return nil
}

// buildVM takes a generation of a VM's build, for vm build.
func (c *Controller) buildVM(name string) (model.Kernel, error) {
	vm, err := c.status(name)
	if err != nil {
		return model.Kernel{}, err
	}
	kern, made, err := c.takeGeneration(&vm, vm.GuestOS())
	if err != nil {
		return kern, err
	}
	if !made {
		kern.Changed = nil
	}
	if err = c.checkKernelFits(vm, kern); err != nil {
		return kern, err
	}
	if err = c.save(vm); err != nil {
		return kern, err
	}
	return kern, errors.Join(c.pruneGenerations(vm), c.collectGarbage())
}

// checkKernelFits refuses a kernel for another guest OS or architecture.
func (c *Controller) checkKernelFits(vm model.VM, kern model.Kernel) error {
	switch {
	case kern.GuestOS() != vm.GuestOS():
		return fmt.Errorf("kernel %s is for %s but VM %s is a %s guest", kern.Name, kern.GuestOS(), vm.Name, vm.GuestOS())
	case kern.Arch() != vm.Arch():
		return fmt.Errorf("kernel %s is for %s but VM %s is %s", kern.Name, kern.Arch(), vm.Name, vm.Arch())
	}
	return c.checkKernelMountsRoot(vm, kern)
}

// checkKernelMountsRoot refuses a kernel without ZFS for a VM whose
// template has a ZFS root: the guest would install it and fail to mount
// root. It runs for vm set-kernel and every start, which covers new
// generations of a build.
func (c *Controller) checkKernelMountsRoot(vm model.VM, kern model.Kernel) error {
	if vm.GuestOS() != model.FreeBSD || vm.Provisioning() != model.ProvisionSeed {
		return nil
	}
	var tmpl model.Template
	if err := store.Read(c.path("templates", vm.Template), &tmpl); err != nil || tmpl.RootFS != model.RootZFS {
		// A template that can't be read tells nothing about the root.
		return nil
	}
	ok, err := c.kernelHasZFS(kern)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("kernel %s has no ZFS (no zfs.ko and not built in), so VM %s couldn't mount its ZFS root", kern.Name, vm.Name)
	}
	return nil
}

// setKernel switches a stopped VM to another named kernel or build.
func (c *Controller) setKernel(r protocol.Request) (model.VM, error) {
	vm, err := c.status(r.Name)
	if err != nil {
		return vm, err
	}
	if vm.Phase == model.Running {
		return vm, fmt.Errorf("stop VM %s before changing its kernel", vm.Name)
	}
	named, build, err := kernelChoice(r)
	if err != nil {
		return vm, err
	}
	next := vm
	next.Kernel, next.Build = named, build
	if build == nil {
		next.Generation = 0
		kern, err := c.namedKernel(named)
		if err != nil {
			return vm, err
		}
		if err = c.checkKernelFits(next, kern); err != nil {
			return vm, err
		}
	} else {
		kern, _, err := c.takeGeneration(&next, vm.GuestOS())
		if err != nil {
			return vm, err
		}
		if err = c.checkKernelFits(next, kern); err != nil {
			return vm, err
		}
	}
	if err = c.save(next); err != nil {
		return vm, err
	}
	return next, errors.Join(c.pruneGenerations(next), c.collectGarbage())
}

// selectGeneration makes generation n vm's current one, for vm start.
func (c *Controller) selectGeneration(vm *model.VM, n uint32) error {
	if vm.Build == nil {
		return fmt.Errorf("VM %s boots kernel %s, which has no generations", vm.Name, vm.Kernel)
	}
	if _, err := c.generation(vm.Name, n); err != nil {
		return err
	}
	vm.Generation = n
	return nil
}

// pinGeneration makes a generation a named kernel sharing its files.
func (c *Controller) pinGeneration(r protocol.Request) (model.Kernel, error) {
	var kern model.Kernel
	if r.Generation == nil {
		return kern, fmt.Errorf("a generation number is required")
	}
	if err := config.Name(r.Kernel); err != nil {
		return kern, err
	}
	if exists(c.kernelPath(r.Kernel)) {
		return kern, fmt.Errorf("kernel %s already exists", r.Kernel)
	}
	kern, err := c.generation(r.Name, *r.Generation)
	if err != nil {
		return kern, err
	}
	kern.Source = fmt.Sprintf("%s (%s)", kern.Name, kern.Source)
	kern.Name, kern.VM, kern.Generation, kern.Changed, kern.NewBytes, kern.CreatedAt = r.Kernel, "", 0, nil, 0, c.now()
	return kern, store.Write(c.kernelPath(r.Kernel), kern)
}

// KernelUse is how kernel_list and vm_generations report a kernel.
type KernelUse struct {
	model.Kernel
	Bytes       uint64   `json:"bytes"`
	UniqueBytes uint64   `json:"unique_bytes"`
	VMs         []string `json:"vms"`
	Runs        int      `json:"runs"`
	Current     bool     `json:"current,omitempty"`
	BootedNow   bool     `json:"booted,omitempty"`
	PinnedAs    []string `json:"pinned_as,omitempty"`
}

// manifests are every kernel that keeps stored files: named kernels,
// generations and collected runs.
type manifests struct {
	named, generations, runs []model.Kernel
}

func (c *Controller) allManifests() (manifests, error) {
	var all manifests
	var err error
	if all.named, err = store.List[model.Kernel](c.stateDir("kernels")); err != nil {
		return all, err
	}
	vms, err := os.ReadDir(filepath.Join(c.Config.StateRoot, "generations"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return all, err
	}
	for _, d := range vms {
		gens, err := c.generations(d.Name())
		if err != nil {
			return all, err
		}
		all.generations = append(all.generations, gens...)
	}
	runs, err := os.ReadDir(c.Config.ArtifactRoot)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return all, err
	}
	for _, entry := range runs {
		if !entry.IsDir() {
			continue
		}
		kern, err := runKernel(filepath.Join(c.Config.ArtifactRoot, entry.Name()))
		switch {
		case errors.Is(err, fs.ErrNotExist):
			// A collection that failed before recording its kernel refers
			// to no stored files.
		case err != nil:
			// A run that can't be read, corrupt or from a newer vmlab,
			// might still need its files: keep everything rather than
			// break its analysis.
			return all, fmt.Errorf("run %s: %w", entry.Name(), err)
		default:
			all.runs = append(all.runs, kern)
		}
	}
	return all, nil
}

// runKernel reads the kernel a collected run used. Runs collected before
// kernels replaced symbol sets have symbols.json, with the same fields.
func runKernel(dir string) (model.Kernel, error) {
	var kern model.Kernel
	err := store.Read(filepath.Join(dir, "kernel.json"), &kern)
	if errors.Is(err, fs.ErrNotExist) {
		err = store.Read(filepath.Join(dir, "symbols.json"), &kern)
	}
	return kern, err
}

// collectGarbage removes stored files no kernel lists.
func (c *Controller) collectGarbage() error {
	all, err := c.allManifests()
	if err != nil {
		return err
	}
	live := map[string]bool{}
	for _, list := range [][]model.Kernel{all.named, all.generations, all.runs} {
		for _, kern := range list {
			for _, f := range kern.Files {
				live[f.SHA256] = true
			}
		}
	}
	root := filepath.Join(c.storeDir(), "sha256")
	dirs, err := os.ReadDir(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, d := range dirs {
		files, err := os.ReadDir(filepath.Join(root, d.Name()))
		if err != nil {
			return err
		}
		for _, f := range files {
			if !live[f.Name()] {
				if err = os.Remove(filepath.Join(root, d.Name(), f.Name())); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// storeBytes is the size of the content store.
func (c *Controller) storeBytes() (uint64, error) {
	var total uint64
	err := filepath.WalkDir(filepath.Join(c.storeDir(), "sha256"), func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if d.Type().IsRegular() {
			info, err := d.Info()
			if err != nil {
				return err
			}
			total += uint64(info.Size())
		}
		return nil
	})
	return total, err
}

// kernelStoreCheck reports the content store's size for host doctor.
func (c *Controller) kernelStoreCheck() protocol.DoctorCheck {
	n, err := c.storeBytes()
	if err != nil {
		return protocol.DoctorCheck{
			Name:   "kernel-store",
			OK:     false,
			Detail: err.Error(),
		}
	}
	return protocol.DoctorCheck{
		Name:   "kernel-store",
		OK:     true,
		Detail: fmt.Sprintf("%.1f GiB in %s; generations_retain = %d", float64(n)/(1<<30), c.storeDir(), c.Config.GenerationsRetain),
	}
}

// usage reports each kernel's size, the bytes only it holds, and its users.
func (c *Controller) usage(kernels []model.Kernel, all manifests) ([]KernelUse, error) {
	refs := map[string]int{}
	for _, list := range [][]model.Kernel{all.named, all.generations, all.runs} {
		for _, kern := range list {
			seen := map[string]bool{}
			for _, f := range kern.Files {
				if !seen[f.SHA256] {
					refs[f.SHA256]++
					seen[f.SHA256] = true
				}
			}
		}
	}
	vms, err := store.List[model.VM](c.stateDir("vms"))
	if err != nil {
		return nil, err
	}
	out := []KernelUse{}
	for _, kern := range kernels {
		use := KernelUse{Kernel: kern, VMs: []string{}}
		seen := map[string]bool{}
		for _, f := range kern.Files {
			use.Bytes += f.Bytes
			if !seen[f.SHA256] && refs[f.SHA256] == 1 {
				use.UniqueBytes += f.Bytes
			}
			seen[f.SHA256] = true
		}
		for _, vm := range vms {
			if vm.Build == nil && vm.Kernel == kern.Name || vm.Build != nil && vm.Name == kern.VM && vm.Generation == kern.Generation {
				use.VMs = append(use.VMs, vm.Name)
			}
			if vm.Name == kern.VM && vm.Booted != nil && vm.Booted.Kernel == kern.Name {
				use.BootedNow = true
			}
			if vm.Name == kern.VM && vm.Build != nil && vm.Generation == kern.Generation {
				use.Current = true
			}
		}
		for _, r := range all.runs {
			if r.ManifestSHA256 == kern.ManifestSHA256 {
				use.Runs++
			}
		}
		for _, n := range all.named {
			if kern.VM != "" && n.ManifestSHA256 == kern.ManifestSHA256 {
				use.PinnedAs = append(use.PinnedAs, n.Name)
			}
		}
		out = append(out, use)
	}
	return out, nil
}

func (c *Controller) listKernels() ([]KernelUse, error) {
	m, err := c.allManifests()
	if err != nil {
		return nil, err
	}
	return c.usage(m.named, m)
}

func (c *Controller) listGenerations(name string) ([]KernelUse, error) {
	vm, err := c.load(name)
	if err != nil {
		return nil, err
	}
	if vm.Build == nil {
		return nil, fmt.Errorf("VM %s boots kernel %s and has no generations", name, vm.Kernel)
	}
	m, err := c.allManifests()
	if err != nil {
		return nil, err
	}
	gens, err := c.generations(name)
	if err != nil {
		return nil, err
	}
	return c.usage(gens, m)
}

// removeKernel deletes a named kernel no VM uses. Collected runs keep their
// own copy of the kernel they used, so their files stay.
func (c *Controller) removeKernel(name string) error {
	if _, err := c.namedKernel(name); err != nil {
		return err
	}
	vms, err := store.List[model.VM](c.stateDir("vms"))
	if err != nil {
		return err
	}
	users, booted := []string{}, []string{}
	for _, vm := range vms {
		switch {
		case vm.Build == nil && vm.Kernel == name:
			users = append(users, vm.Name)
		// A VM that booted this kernel and hasn't been collected since may
		// hold a dump that needs it: collection records the kernel with the
		// run, which keeps its files.
		case vm.Booted != nil && vm.Booted.Kernel == name && vm.Phase != model.Collected:
			booted = append(booted, vm.Name)
		}
	}
	if len(users) > 0 {
		return fmt.Errorf("kernel %s is used by %s; destroy them or vm set-kernel them first", name, strings.Join(users, ", "))
	}
	if len(booted) > 0 {
		return fmt.Errorf("kernel %s was last booted by %s, whose crash dump would need it; run collect, start them on another kernel, or destroy them first", name, strings.Join(booted, ", "))
	}
	if err = os.Remove(c.kernelPath(name)); err != nil {
		return err
	}
	return c.collectGarbage()
}

// exportRun copies the files of a run's kernel into the run directory, at
// their paths under kernel/, so it can be analyzed without this host.
func (c *Controller) exportRun(name string) (string, error) {
	vm, err := c.load(name)
	if err != nil {
		return "", err
	}
	dir, err := latestRun(c.Config.ArtifactRoot, name, vm.CreatedAt)
	if err != nil {
		return "", err
	}
	kern, err := runKernel(dir)
	if err != nil {
		return "", err
	}
	files, err := c.verifiedKernel(kern)
	if err != nil {
		return "", err
	}
	out := filepath.Join(dir, "kernel")
	for _, f := range files {
		dest := filepath.Join(out, filepath.FromSlash(f.rel))
		if !withinPath(out, dest) {
			return "", fmt.Errorf("unsafe kernel path %s", f.rel)
		}
		if err = os.MkdirAll(filepath.Dir(dest), 0750); err != nil {
			return "", err
		}
		if exists(dest) {
			continue
		}
		if err = copyFile(f.abs, dest); err != nil {
			return "", err
		}
	}
	return out, c.chmodTree(out, "a-w,g+rX,o-rwx")
}

// migrateSymbolSets moves symbol sets from releases before kernels into the
// content store as named kernels, and points VMs at them. Each step can be
// repeated, so an interrupted migration finishes at the next start.
func (c *Controller) migrateSymbolSets() error {
	oldDir := c.stateDir("symbols")
	sets, err := os.ReadDir(oldDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err = os.MkdirAll(c.stateDir("kernels"), 0750); err != nil {
		return err
	}
	for _, entry := range sets {
		name, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || config.Name(name) != nil {
			continue
		}
		if exists(c.kernelPath(name)) {
			continue
		}
		var kern model.Kernel
		if err = store.Read(filepath.Join(oldDir, entry.Name()), &kern); err != nil {
			return fmt.Errorf("symbol set %s: %w", name, err)
		}
		stored := filepath.Join(c.Config.StateRoot, "symbol-files", name)
		for _, f := range kern.Files {
			if !filepath.IsLocal(f.Path) {
				return fmt.Errorf("symbol set %s: unsafe path %s", name, f.Path)
			}
			in, err := os.Open(filepath.Join(stored, f.Path))
			if err != nil {
				return fmt.Errorf("symbol set %s: %w", name, err)
			}
			_, err = c.putFile(in, f.SHA256)
			_ = in.Close()
			if err != nil {
				return fmt.Errorf("symbol set %s: %s: %w", name, f.Path, err)
			}
		}
		if hash, err := manifestHash(kern.Files); err != nil || hash != kern.ManifestSHA256 {
			return fmt.Errorf("symbol set %s: manifest hash doesn't match its files", name)
		}
		if kern.SourceKind == "host-build" {
			kern.SourceKind = model.KernelKindBuild
		}
		kern.Name = name
		kern.UpgradeRecord()
		if err = store.Write(c.kernelPath(name), kern); err != nil {
			return err
		}
	}
	vms, err := os.ReadDir(c.stateDir("vms"))
	if err != nil {
		return err
	}
	for _, entry := range vms {
		file := filepath.Join(c.stateDir("vms"), entry.Name())
		if !strings.HasSuffix(file, ".json") {
			continue
		}
		data, err := os.ReadFile(file)
		if err != nil {
			return err
		}
		raw := map[string]json.RawMessage{}
		if err = json.Unmarshal(data, &raw); err != nil {
			return fmt.Errorf("%s: %w", file, err)
		}
		old, ok := raw["symbols"]
		if !ok {
			continue
		}
		var name string
		if err = json.Unmarshal(old, &name); err != nil {
			return fmt.Errorf("%s: %w", file, err)
		}
		var vm model.VM
		if err = store.Read(file, &vm); err != nil {
			return err
		}
		vm.Kernel = name
		vm.UpgradeRecord()
		if err = store.Write(file, vm); err != nil {
			return err
		}
	}
	// Everything is in the store; the old layout can go.
	if err = os.RemoveAll(filepath.Join(c.Config.StateRoot, "symbol-files")); err != nil {
		return err
	}
	return os.RemoveAll(oldDir)
}
