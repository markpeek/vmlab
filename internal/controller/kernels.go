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
	b, e := json.Marshal(files)
	if e != nil {
		return "", e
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
	if info, e := os.Lstat(dest); e == nil && info.Mode().IsRegular() {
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
		root, rel, source, e := c.openImport(dir)
		if e != nil {
			return nil, "", e
		}
		roots = append(roots, root)
		info, e := root.Stat(rel)
		if e != nil {
			return nil, "", e
		}
		if !info.IsDir() {
			return nil, "", fmt.Errorf("%s must be a directory", dir)
		}
		tree, e := root.OpenRoot(rel)
		if e != nil {
			return nil, "", e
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
		candidates, e := collectKernelFiles(tree.FS())
		if e != nil {
			err = e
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
		root, source, e := open(dir)
		if e != nil {
			err = e
			return
		}
		mods = append(mods, source)
		e = fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, e error) error {
			if e != nil {
				return e
			}
			name := d.Name()
			module := strings.HasSuffix(name, ".ko")
			debug := src.guestOS == model.FreeBSD && strings.HasSuffix(name, ".ko.debug")
			if d.IsDir() || !module && !debug {
				return nil
			}
			if !d.Type().IsRegular() {
				return fmt.Errorf("module is not a regular file: %s", p)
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
				from: p,
				to:   to,
				role: role,
				key:  source + "/" + p,
				root: root,
			})
			return nil
		})
		if e != nil {
			err = e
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
	var k model.Kernel
	limit, e := config.SizeBytes(c.Config.BuildMaxBytes)
	if e != nil {
		return k, e
	}
	files, release, roots, canonical, mods, e := c.selectFiles(src)
	if e != nil {
		return k, e
	}
	defer func() {
		for _, r := range roots {
			_ = r.Close()
		}
	}()
	var total uint64
	seen := map[string]bool{}
	for _, f := range files {
		in, e := openRegular(f.root, f.from)
		if e != nil {
			return k, e
		}
		info, e := in.Stat()
		if e != nil {
			_ = in.Close()
			return k, e
		}
		if total += uint64(info.Size()); total > limit {
			_ = in.Close()
			return k, fmt.Errorf("the kernel's files exceed build_max_bytes (%s)", c.Config.BuildMaxBytes)
		}
		key, statOK := statOf(info)
		hash := ""
		if cached, ok := cache[f.key]; ok && statOK && cached.Stat == key {
			hash = cached.Hash
		}
		if hash == "" || !exists(c.blob(hash)) {
			if hash, e = hashOpen(in); e != nil {
				_ = in.Close()
				return k, e
			}
		}
		stored, e := c.putFile(in, hash)
		_ = in.Close()
		if e != nil {
			return k, fmt.Errorf("%s: %w", f.from, e)
		}
		if stored && !seen[hash] {
			k.NewBytes += uint64(info.Size())
		}
		seen[hash] = true
		if cache != nil && statOK {
			cache[f.key] = struct {
				Stat statKey `json:"stat"`
				Hash string  `json:"hash"`
			}{key, hash}
		}
		k.Files = append(k.Files, model.KernelFile{
			Path:   filepath.FromSlash(f.to),
			SHA256: hash,
			Bytes:  uint64(info.Size()),
			Role:   f.role,
		})
	}
	arch := ""
	for _, f := range k.Files {
		fileArch, e := elfArch(c.blob(f.SHA256))
		if e != nil {
			return k, fmt.Errorf("%s: %w", f.Path, e)
		}
		if fileArch != "" && arch != "" && fileArch != arch {
			return k, fmt.Errorf("%s is for %s but other files are for %s", f.Path, fileArch, arch)
		}
		arch = cmp.Or(arch, fileArch)
	}
	if e = c.checkComplete(k.Files, src.guestOS, release); e != nil {
		return k, e
	}
	if arch = cmp.Or(arch, model.AMD64); arch != model.AMD64 {
		if src.guestOS != model.FreeBSD {
			return k, fmt.Errorf("%s kernels must be FreeBSD", arch)
		}
		k.ArchName = arch
	}
	if k.ManifestSHA256, e = manifestHash(k.Files); e != nil {
		return k, e
	}
	k.Record, k.SourceKind, k.Source, k.ModuleDirs, k.Release, k.CreatedAt = model.NewRecord(), src.kind, canonical, mods, release, c.now()
	if src.guestOS != model.FreeBSD {
		k.GuestOSName = src.guestOS
	}
	return k, nil
}

func hashOpen(f *os.File) (string, error) {
	if _, e := f.Seek(0, io.SeekStart); e != nil {
		return "", e
	}
	h := sha256.New()
	if _, e := io.Copy(h, f); e != nil {
		return "", e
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
	for _, f := range files {
		p := filepath.ToSlash(f.Path)
		switch {
		case guestOS == model.FreeBSD && (path.Base(p) == "kernel" || strings.HasSuffix(p, ".ko")):
			name, crc, ok, e := debugLink(c.blob(f.SHA256))
			if e != nil || !ok {
				continue // not an ELF file, or stripped without a link
			}
			debug, found := byPath[path.Join(path.Dir(p), name)]
			if !found {
				return fmt.Errorf("%s names debug file %s, which is missing; is the build complete?", p, name)
			}
			got, e := crcFile(c.blob(debug.SHA256))
			if e != nil {
				return e
			}
			if got != crc {
				return fmt.Errorf("%s doesn't match %s; the build is in progress or failed", p, debug.Path)
			}
		case guestOS == model.Linux && p == linuxKernel && release != "":
			version, e := bzImageVersion(c.blob(f.SHA256))
			if e != nil || version == "" {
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
func debugLink(p string) (name string, crc uint32, ok bool, err error) {
	f, err := elf.Open(p)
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
		return "", 0, false, fmt.Errorf("bad .gnu_debuglink in %s", p)
	}
	at := (end + 4) &^ 3
	if at+4 > len(b) || strings.ContainsAny(string(b[:end]), "/\\") {
		return "", 0, false, fmt.Errorf("bad .gnu_debuglink in %s", p)
	}
	return string(b[:end]), f.ByteOrder.Uint32(b[at:]), true, nil
}

func crcFile(p string) (uint32, error) {
	f, e := os.Open(p)
	if e != nil {
		return 0, e
	}
	defer func() { _ = f.Close() }()
	h := crc32.NewIEEE()
	_, e = io.Copy(h, f)
	return h.Sum32(), e
}

// bzImageVersion reads the version string a Linux bzImage's setup header
// points to, or "" when the file isn't a bzImage.
func bzImageVersion(p string) (string, error) {
	f, e := os.Open(p)
	if e != nil {
		return "", e
	}
	defer func() { _ = f.Close() }()
	h := make([]byte, 0x210)
	if _, e = io.ReadFull(f, h); e != nil || string(h[0x202:0x206]) != "HdrS" {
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
	var k model.Kernel
	kind, e := kernelKind(r.Kind)
	if e != nil {
		return k, e
	}
	osName, e := guestOS(r.GuestOS)
	if e != nil {
		return k, e
	}
	if exists(c.kernelPath(r.Name)) {
		return k, fmt.Errorf("kernel %s already exists", r.Name)
	}
	if k, e = c.takeKernel(kernelSource{
		dir:        r.Source,
		kind:       kind,
		guestOS:    osName,
		moduleDirs: r.ModuleDirs,
	}, nil); e != nil {
		return k, e
	}
	k.Name = r.Name
	if e = store.Write(c.kernelPath(r.Name), k); e != nil {
		return k, e
	}
	return k, c.collectGarbage()
}

// namedKernel reads a named kernel.
func (c *Controller) namedKernel(name string) (model.Kernel, error) {
	var k model.Kernel
	if e := config.Name(name); e != nil {
		return k, e
	}
	if e := store.Read(c.kernelPath(name), &k); e != nil {
		if errors.Is(e, fs.ErrNotExist) {
			return k, fmt.Errorf("no kernel named %s", name)
		}
		return k, e
	}
	if k.Name != name {
		return k, fmt.Errorf("kernel record %s doesn't match its name", name)
	}
	return k, nil
}

// generation reads generation n of a VM.
func (c *Controller) generation(vm string, n uint32) (model.Kernel, error) {
	var k model.Kernel
	if e := store.Read(c.generationPath(vm, n), &k); e != nil {
		if errors.Is(e, fs.ErrNotExist) {
			return k, fmt.Errorf("VM %s has no generation %d", vm, n)
		}
		return k, e
	}
	if k.VM != vm || k.Generation != n || k.Name != generationName(vm, n) {
		return k, fmt.Errorf("generation record %d of %s doesn't match", n, vm)
	}
	return k, nil
}

// kernelFor is the kernel v boots next.
func (c *Controller) kernelFor(v model.VM) (model.Kernel, error) {
	if v.Build != nil {
		return c.generation(v.Name, v.Generation)
	}
	return c.namedKernel(v.Kernel)
}

// verifiedKernel returns a kernel's stored files after checking each against
// its recorded hash, so a tampered store can't reach a guest or analyzer.
func (c *Controller) verifiedKernel(k model.Kernel) ([]kernelFile, error) {
	out := []kernelFile{}
	for _, f := range k.Files {
		if !filepath.IsLocal(f.Path) || !hashRE.MatchString(f.SHA256) {
			return nil, fmt.Errorf("unsafe kernel file %s", f.Path)
		}
		abs := c.blob(f.SHA256)
		hash, e := hashFile(abs)
		if e != nil {
			return nil, fmt.Errorf("kernel %s: %s: %w", k.Name, f.Path, e)
		}
		if hash != f.SHA256 {
			return nil, fmt.Errorf("kernel %s: checksum mismatch for %s", k.Name, f.Path)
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
		kind, e := kernelKind(r.Kind)
		return "", &model.Build{
			Source:     r.Build,
			ModuleDirs: r.ModuleDirs,
			Kind:       kind,
		}, e
	}
	return "", nil, fmt.Errorf("a VM needs --kernel NAME or --build DIR")
}

// takeGeneration stores a new generation of v's build if the build changed,
// and makes the newest generation v's current one. It reports whether a
// generation was made.
func (c *Controller) takeGeneration(v *model.VM, guestOS string) (model.Kernel, bool, error) {
	var k model.Kernel
	if v.Build == nil {
		return k, false, fmt.Errorf("VM %s boots kernel %s and has no build", v.Name, v.Kernel)
	}
	if e := privateDir(c.generationDir(v.Name)); e != nil {
		return k, false, e
	}
	cachePath := filepath.Join(c.generationDir(v.Name), "cache.json")
	cache := statCache{}
	if b, e := os.ReadFile(cachePath); e == nil {
		_ = json.Unmarshal(b, &cache)
	}
	k, e := c.takeKernel(kernelSource{
		dir:        v.Build.Source,
		kind:       v.Build.Kind,
		guestOS:    guestOS,
		moduleDirs: v.Build.ModuleDirs,
	}, cache)
	if e != nil {
		return k, false, e
	}
	if b, e := json.Marshal(cache); e == nil {
		_ = os.WriteFile(cachePath, b, 0600)
	}
	gens, e := c.generations(v.Name)
	if e != nil {
		return k, false, e
	}
	if len(gens) > 0 {
		last := gens[len(gens)-1]
		if last.ManifestSHA256 == k.ManifestSHA256 {
			v.Generation = last.Generation
			return last, false, nil
		}
		before := map[string]string{}
		for _, f := range last.Files {
			before[f.Path] = f.SHA256
		}
		for _, f := range k.Files {
			if before[f.Path] != f.SHA256 {
				k.Changed = append(k.Changed, f.Path)
			}
			delete(before, f.Path)
		}
		for p := range before {
			k.Changed = append(k.Changed, p+" (removed)")
		}
		slices.Sort(k.Changed)
		k.Generation = last.Generation + 1
	} else {
		k.Generation = 1
	}
	k.VM, k.Name = v.Name, generationName(v.Name, k.Generation)
	if e = store.Write(c.generationPath(v.Name, k.Generation), k); e != nil {
		return k, false, e
	}
	v.Generation = k.Generation
	return k, true, nil
}

// generations lists a VM's generation records, oldest first.
func (c *Controller) generations(vm string) ([]model.Kernel, error) {
	entries, e := os.ReadDir(c.generationDir(vm))
	if errors.Is(e, fs.ErrNotExist) {
		return nil, nil
	}
	if e != nil {
		return nil, e
	}
	out := []model.Kernel{}
	for _, entry := range entries {
		n, e := strconv.ParseUint(strings.TrimSuffix(entry.Name(), ".json"), 10, 32)
		if e != nil || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		k, e := c.generation(vm, uint32(n))
		if e != nil {
			return nil, e
		}
		out = append(out, k)
	}
	slices.SortFunc(out, func(a, b model.Kernel) int { return cmp.Compare(a.Generation, b.Generation) })
	return out, nil
}

// pruneGenerations removes generations of v beyond generations_retain,
// keeping its current and last-booted ones. Collected runs keep their own
// copy of the kernel they used.
func (c *Controller) pruneGenerations(v model.VM) error {
	gens, e := c.generations(v.Name)
	if e != nil {
		return e
	}
	for i, k := range gens {
		keep := len(gens)-i <= c.Config.GenerationsRetain || k.Generation == v.Generation ||
			v.Booted != nil && v.Booted.Kernel == k.Name
		if !keep {
			if e = os.Remove(c.generationPath(v.Name, k.Generation)); e != nil {
				return e
			}
		}
	}
	return nil
}

// buildVM takes a generation of a VM's build, for vm build.
func (c *Controller) buildVM(name string) (model.Kernel, error) {
	v, e := c.status(name)
	if e != nil {
		return model.Kernel{}, e
	}
	k, made, e := c.takeGeneration(&v, v.GuestOS())
	if e != nil {
		return k, e
	}
	if !made {
		k.Changed = nil
	}
	if e = c.checkKernelFits(v, k); e != nil {
		return k, e
	}
	if e = c.save(v); e != nil {
		return k, e
	}
	return k, errors.Join(c.pruneGenerations(v), c.collectGarbage())
}

// checkKernelFits refuses a kernel for another guest OS or architecture.
func (c *Controller) checkKernelFits(v model.VM, k model.Kernel) error {
	switch {
	case k.GuestOS() != v.GuestOS():
		return fmt.Errorf("kernel %s is for %s but VM %s is a %s guest", k.Name, k.GuestOS(), v.Name, v.GuestOS())
	case k.Arch() != v.Arch():
		return fmt.Errorf("kernel %s is for %s but VM %s is %s", k.Name, k.Arch(), v.Name, v.Arch())
	}
	return c.checkKernelMountsRoot(v, k)
}

// checkKernelMountsRoot refuses a kernel without ZFS for a VM whose
// template has a ZFS root: the guest would install it and fail to mount
// root. It runs for vm set-kernel and every start, which covers new
// generations of a build.
func (c *Controller) checkKernelMountsRoot(v model.VM, k model.Kernel) error {
	if v.GuestOS() != model.FreeBSD || v.Provisioning() != model.ProvisionSeed {
		return nil
	}
	var t model.Template
	if e := store.Read(c.path("templates", v.Template), &t); e != nil || t.RootFS != model.RootZFS {
		// A template that can't be read tells nothing about the root.
		return nil
	}
	ok, e := c.kernelHasZFS(k)
	if e != nil {
		return e
	}
	if !ok {
		return fmt.Errorf("kernel %s has no ZFS (no zfs.ko and not built in), so VM %s couldn't mount its ZFS root", k.Name, v.Name)
	}
	return nil
}

// setKernel switches a stopped VM to another named kernel or build.
func (c *Controller) setKernel(r protocol.Request) (model.VM, error) {
	v, e := c.status(r.Name)
	if e != nil {
		return v, e
	}
	if v.Phase == model.Running {
		return v, fmt.Errorf("stop VM %s before changing its kernel", v.Name)
	}
	named, build, e := kernelChoice(r)
	if e != nil {
		return v, e
	}
	next := v
	next.Kernel, next.Build = named, build
	if build == nil {
		next.Generation = 0
		k, e := c.namedKernel(named)
		if e != nil {
			return v, e
		}
		if e = c.checkKernelFits(next, k); e != nil {
			return v, e
		}
	} else {
		k, _, e := c.takeGeneration(&next, v.GuestOS())
		if e != nil {
			return v, e
		}
		if e = c.checkKernelFits(next, k); e != nil {
			return v, e
		}
	}
	if e = c.save(next); e != nil {
		return v, e
	}
	return next, errors.Join(c.pruneGenerations(next), c.collectGarbage())
}

// selectGeneration makes generation n v's current one, for vm start.
func (c *Controller) selectGeneration(v *model.VM, n uint32) error {
	if v.Build == nil {
		return fmt.Errorf("VM %s boots kernel %s, which has no generations", v.Name, v.Kernel)
	}
	if _, e := c.generation(v.Name, n); e != nil {
		return e
	}
	v.Generation = n
	return nil
}

// pinGeneration makes a generation a named kernel sharing its files.
func (c *Controller) pinGeneration(r protocol.Request) (model.Kernel, error) {
	var k model.Kernel
	if r.Generation == nil {
		return k, fmt.Errorf("a generation number is required")
	}
	if e := config.Name(r.Kernel); e != nil {
		return k, e
	}
	if exists(c.kernelPath(r.Kernel)) {
		return k, fmt.Errorf("kernel %s already exists", r.Kernel)
	}
	k, e := c.generation(r.Name, *r.Generation)
	if e != nil {
		return k, e
	}
	k.Source = fmt.Sprintf("%s (%s)", k.Name, k.Source)
	k.Name, k.VM, k.Generation, k.Changed, k.NewBytes, k.CreatedAt = r.Kernel, "", 0, nil, 0, c.now()
	return k, store.Write(c.kernelPath(r.Kernel), k)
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
	var m manifests
	var e error
	if m.named, e = store.List[model.Kernel](c.stateDir("kernels")); e != nil {
		return m, e
	}
	vms, e := os.ReadDir(filepath.Join(c.Config.StateRoot, "generations"))
	if e != nil && !errors.Is(e, fs.ErrNotExist) {
		return m, e
	}
	for _, d := range vms {
		gens, e := c.generations(d.Name())
		if e != nil {
			return m, e
		}
		m.generations = append(m.generations, gens...)
	}
	runs, e := os.ReadDir(c.Config.ArtifactRoot)
	if e != nil && !errors.Is(e, fs.ErrNotExist) {
		return m, e
	}
	for _, d := range runs {
		if !d.IsDir() {
			continue
		}
		k, e := runKernel(filepath.Join(c.Config.ArtifactRoot, d.Name()))
		switch {
		case errors.Is(e, fs.ErrNotExist):
			// A collection that failed before recording its kernel refers
			// to no stored files.
		case e != nil:
			// A run that can't be read, corrupt or from a newer vmlab,
			// might still need its files: keep everything rather than
			// break its analysis.
			return m, fmt.Errorf("run %s: %w", d.Name(), e)
		default:
			m.runs = append(m.runs, k)
		}
	}
	return m, nil
}

// runKernel reads the kernel a collected run used. Runs collected before
// kernels replaced symbol sets have symbols.json, with the same fields.
func runKernel(dir string) (model.Kernel, error) {
	var k model.Kernel
	e := store.Read(filepath.Join(dir, "kernel.json"), &k)
	if errors.Is(e, fs.ErrNotExist) {
		e = store.Read(filepath.Join(dir, "symbols.json"), &k)
	}
	return k, e
}

// collectGarbage removes stored files no kernel lists.
func (c *Controller) collectGarbage() error {
	m, e := c.allManifests()
	if e != nil {
		return e
	}
	live := map[string]bool{}
	for _, list := range [][]model.Kernel{m.named, m.generations, m.runs} {
		for _, k := range list {
			for _, f := range k.Files {
				live[f.SHA256] = true
			}
		}
	}
	root := filepath.Join(c.storeDir(), "sha256")
	dirs, e := os.ReadDir(root)
	if errors.Is(e, fs.ErrNotExist) {
		return nil
	}
	if e != nil {
		return e
	}
	for _, d := range dirs {
		files, e := os.ReadDir(filepath.Join(root, d.Name()))
		if e != nil {
			return e
		}
		for _, f := range files {
			if !live[f.Name()] {
				if e = os.Remove(filepath.Join(root, d.Name(), f.Name())); e != nil {
					return e
				}
			}
		}
	}
	return nil
}

// storeBytes is the size of the content store.
func (c *Controller) storeBytes() (uint64, error) {
	var total uint64
	e := filepath.WalkDir(filepath.Join(c.storeDir(), "sha256"), func(_ string, d fs.DirEntry, e error) error {
		if e != nil {
			if errors.Is(e, fs.ErrNotExist) {
				return nil
			}
			return e
		}
		if d.Type().IsRegular() {
			info, e := d.Info()
			if e != nil {
				return e
			}
			total += uint64(info.Size())
		}
		return nil
	})
	return total, e
}

// kernelStoreCheck reports the content store's size for host doctor.
func (c *Controller) kernelStoreCheck() protocol.DoctorCheck {
	n, e := c.storeBytes()
	if e != nil {
		return protocol.DoctorCheck{
			Name:   "kernel-store",
			OK:     false,
			Detail: e.Error(),
		}
	}
	return protocol.DoctorCheck{
		Name:   "kernel-store",
		OK:     true,
		Detail: fmt.Sprintf("%.1f GiB in %s; generations_retain = %d", float64(n)/(1<<30), c.storeDir(), c.Config.GenerationsRetain),
	}
}

// usage reports each kernel's size, the bytes only it holds, and its users.
func (c *Controller) usage(kernels []model.Kernel, m manifests) ([]KernelUse, error) {
	refs := map[string]int{}
	for _, list := range [][]model.Kernel{m.named, m.generations, m.runs} {
		for _, k := range list {
			seen := map[string]bool{}
			for _, f := range k.Files {
				if !seen[f.SHA256] {
					refs[f.SHA256]++
					seen[f.SHA256] = true
				}
			}
		}
	}
	vms, e := store.List[model.VM](c.stateDir("vms"))
	if e != nil {
		return nil, e
	}
	out := []KernelUse{}
	for _, k := range kernels {
		u := KernelUse{Kernel: k, VMs: []string{}}
		seen := map[string]bool{}
		for _, f := range k.Files {
			u.Bytes += f.Bytes
			if !seen[f.SHA256] && refs[f.SHA256] == 1 {
				u.UniqueBytes += f.Bytes
			}
			seen[f.SHA256] = true
		}
		for _, v := range vms {
			if v.Build == nil && v.Kernel == k.Name || v.Build != nil && v.Name == k.VM && v.Generation == k.Generation {
				u.VMs = append(u.VMs, v.Name)
			}
			if v.Name == k.VM && v.Booted != nil && v.Booted.Kernel == k.Name {
				u.BootedNow = true
			}
			if v.Name == k.VM && v.Build != nil && v.Generation == k.Generation {
				u.Current = true
			}
		}
		for _, r := range m.runs {
			if r.ManifestSHA256 == k.ManifestSHA256 {
				u.Runs++
			}
		}
		for _, n := range m.named {
			if k.VM != "" && n.ManifestSHA256 == k.ManifestSHA256 {
				u.PinnedAs = append(u.PinnedAs, n.Name)
			}
		}
		out = append(out, u)
	}
	return out, nil
}

func (c *Controller) listKernels() ([]KernelUse, error) {
	m, e := c.allManifests()
	if e != nil {
		return nil, e
	}
	return c.usage(m.named, m)
}

func (c *Controller) listGenerations(name string) ([]KernelUse, error) {
	v, e := c.load(name)
	if e != nil {
		return nil, e
	}
	if v.Build == nil {
		return nil, fmt.Errorf("VM %s boots kernel %s and has no generations", name, v.Kernel)
	}
	m, e := c.allManifests()
	if e != nil {
		return nil, e
	}
	gens, e := c.generations(name)
	if e != nil {
		return nil, e
	}
	return c.usage(gens, m)
}

// removeKernel deletes a named kernel no VM uses. Collected runs keep their
// own copy of the kernel they used, so their files stay.
func (c *Controller) removeKernel(name string) error {
	if _, e := c.namedKernel(name); e != nil {
		return e
	}
	vms, e := store.List[model.VM](c.stateDir("vms"))
	if e != nil {
		return e
	}
	users, booted := []string{}, []string{}
	for _, v := range vms {
		switch {
		case v.Build == nil && v.Kernel == name:
			users = append(users, v.Name)
		// A VM that booted this kernel and hasn't been collected since may
		// hold a dump that needs it: collection records the kernel with the
		// run, which keeps its files.
		case v.Booted != nil && v.Booted.Kernel == name && v.Phase != model.Collected:
			booted = append(booted, v.Name)
		}
	}
	if len(users) > 0 {
		return fmt.Errorf("kernel %s is used by %s; destroy them or vm set-kernel them first", name, strings.Join(users, ", "))
	}
	if len(booted) > 0 {
		return fmt.Errorf("kernel %s was last booted by %s, whose crash dump would need it; run collect, start them on another kernel, or destroy them first", name, strings.Join(booted, ", "))
	}
	if e = os.Remove(c.kernelPath(name)); e != nil {
		return e
	}
	return c.collectGarbage()
}

// exportRun copies the files of a run's kernel into the run directory, at
// their paths under kernel/, so it can be analyzed without this host.
func (c *Controller) exportRun(name string) (string, error) {
	if _, e := c.load(name); e != nil {
		return "", e
	}
	dir, e := latestRun(c.Config.ArtifactRoot, name)
	if e != nil {
		return "", e
	}
	k, e := runKernel(dir)
	if e != nil {
		return "", e
	}
	files, e := c.verifiedKernel(k)
	if e != nil {
		return "", e
	}
	out := filepath.Join(dir, "kernel")
	for _, f := range files {
		dest := filepath.Join(out, filepath.FromSlash(f.rel))
		if !withinPath(out, dest) {
			return "", fmt.Errorf("unsafe kernel path %s", f.rel)
		}
		if e = os.MkdirAll(filepath.Dir(dest), 0750); e != nil {
			return "", e
		}
		if exists(dest) {
			continue
		}
		if e = copyFile(f.abs, dest); e != nil {
			return "", e
		}
	}
	return out, c.chmodTree(out, "a-w,g+rX,o-rwx")
}

// migrateSymbolSets moves symbol sets from releases before kernels into the
// content store as named kernels, and points VMs at them. Each step can be
// repeated, so an interrupted migration finishes at the next start.
func (c *Controller) migrateSymbolSets() error {
	oldDir := c.stateDir("symbols")
	sets, e := os.ReadDir(oldDir)
	if errors.Is(e, fs.ErrNotExist) {
		return nil
	}
	if e != nil {
		return e
	}
	if e = os.MkdirAll(c.stateDir("kernels"), 0750); e != nil {
		return e
	}
	for _, entry := range sets {
		name, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || config.Name(name) != nil {
			continue
		}
		if exists(c.kernelPath(name)) {
			continue
		}
		var k model.Kernel
		if e = store.Read(filepath.Join(oldDir, entry.Name()), &k); e != nil {
			return fmt.Errorf("symbol set %s: %w", name, e)
		}
		stored := filepath.Join(c.Config.StateRoot, "symbol-files", name)
		for _, f := range k.Files {
			if !filepath.IsLocal(f.Path) {
				return fmt.Errorf("symbol set %s: unsafe path %s", name, f.Path)
			}
			in, e := os.Open(filepath.Join(stored, f.Path))
			if e != nil {
				return fmt.Errorf("symbol set %s: %w", name, e)
			}
			_, e = c.putFile(in, f.SHA256)
			_ = in.Close()
			if e != nil {
				return fmt.Errorf("symbol set %s: %s: %w", name, f.Path, e)
			}
		}
		if hash, e := manifestHash(k.Files); e != nil || hash != k.ManifestSHA256 {
			return fmt.Errorf("symbol set %s: manifest hash doesn't match its files", name)
		}
		if k.SourceKind == "host-build" {
			k.SourceKind = model.KernelKindBuild
		}
		k.Name = name
		k.UpgradeRecord()
		if e = store.Write(c.kernelPath(name), k); e != nil {
			return e
		}
	}
	vms, e := os.ReadDir(c.stateDir("vms"))
	if e != nil {
		return e
	}
	for _, entry := range vms {
		p := filepath.Join(c.stateDir("vms"), entry.Name())
		if !strings.HasSuffix(p, ".json") {
			continue
		}
		b, e := os.ReadFile(p)
		if e != nil {
			return e
		}
		raw := map[string]json.RawMessage{}
		if e = json.Unmarshal(b, &raw); e != nil {
			return fmt.Errorf("%s: %w", p, e)
		}
		old, ok := raw["symbols"]
		if !ok {
			continue
		}
		var name string
		if e = json.Unmarshal(old, &name); e != nil {
			return fmt.Errorf("%s: %w", p, e)
		}
		var v model.VM
		if e = store.Read(p, &v); e != nil {
			return e
		}
		v.Kernel = name
		v.UpgradeRecord()
		if e = store.Write(p, v); e != nil {
			return e
		}
	}
	// Everything is in the store; the old layout can go.
	if e = os.RemoveAll(filepath.Join(c.Config.StateRoot, "symbol-files")); e != nil {
		return e
	}
	return os.RemoveAll(oldDir)
}
