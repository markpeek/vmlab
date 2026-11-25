package controller

import (
	"cmp"
	"crypto/sha256"
	"debug/elf"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"

	"vmlab/internal/config"
	"vmlab/internal/model"
	"vmlab/internal/protocol"
	"vmlab/internal/store"
)

// openImport finds the allowed import root containing path and opens it.
// Callers open the import through the returned root by its relative name, so
// a symlink swapped into the path after this check cannot escape the root.
func (c *Controller) openImport(path string) (root *os.Root, rel, canonical string, err error) {
	canonical, e := filepath.EvalSymlinks(path)
	if e != nil {
		return nil, "", "", e
	}
	canonical, e = filepath.Abs(canonical)
	if e != nil {
		return nil, "", "", e
	}
	for _, allowed := range c.Config.AllowedImportRoots {
		r, e := filepath.EvalSymlinks(allowed)
		if e != nil || !withinPath(r, canonical) {
			continue
		}
		if rel, e = filepath.Rel(r, canonical); e != nil {
			return nil, "", "", e
		}
		root, e = os.OpenRoot(r)
		return root, rel, canonical, e
	}
	return nil, "", "", fmt.Errorf("import %s outside allowed_import_roots", canonical)
}
func guestOS(s string) (string, error) {
	switch s {
	case "", model.FreeBSD:
		return model.FreeBSD, nil
	case model.Linux:
		return model.Linux, nil
	}
	return "", fmt.Errorf("guest OS must be freebsd or linux")
}
func (c *Controller) importTemplate(r protocol.Request) (t model.Template, err error) {
	if exists(c.path("templates", r.Name)) {
		return t, fmt.Errorf("template already exists")
	}
	osName, e := guestOS(r.GuestOS)
	if e != nil {
		return t, e
	}
	switch {
	case osName == model.Linux && r.RootDevice == "":
		return t, fmt.Errorf("a Linux template needs --root-device, the root= argument for the guest's root file system")
	case osName != model.Linux && r.RootDevice != "":
		return t, fmt.Errorf("a root device applies only to Linux templates")
	case r.RootDevice != "" && !rootDeviceRE.MatchString(r.RootDevice):
		return t, fmt.Errorf("invalid root device %q", r.RootDevice)
	}
	arch := r.Arch
	if arch == "" {
		arch = model.AMD64
	}
	switch {
	case !slices.Contains(model.Arches, arch):
		return t, fmt.Errorf("unsupported architecture %q; use one of %s", arch, strings.Join(model.Arches, ", "))
	case arch != model.AMD64 && osName != model.FreeBSD:
		return t, fmt.Errorf("%s templates must be FreeBSD", arch)
	}
	root, rel, source, e := c.openImport(r.Source)
	if e != nil {
		return t, e
	}
	defer func() { _ = root.Close() }()
	in, e := root.Open(rel)
	if e != nil {
		return t, e
	}
	defer func() { _ = in.Close() }()
	info, e := in.Stat()
	if e != nil {
		return t, e
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return t, fmt.Errorf("template source must be a nonempty regular file")
	}
	size := fmt.Sprint(((uint64(info.Size()) + 1048575) / 1048576) * 1048576)
	if r.Size != nil {
		size = *r.Size
	}
	if e = config.Size(size); e != nil {
		return t, e
	}
	t, e = c.importDisk(r.Name, source, size, in)
	if e != nil {
		return t, e
	}
	defer func() {
		if err != nil {
			_ = c.removeTemplateDisk(t)
		}
	}()
	t.Bytes = uint64(info.Size())
	if osName != model.FreeBSD {
		t.GuestOSName = osName
	}
	if arch != model.AMD64 {
		t.ArchName = arch
	}
	t.RootDevice = r.RootDevice
	if t.TPM, e = tpmType(r.TPM, ""); e != nil {
		return t, e
	}
	return t, store.Write(c.path("templates", r.Name), t)
}
func (c *Controller) removeTemplate(r protocol.Request) error {
	if !r.Confirm {
		return fmt.Errorf("template removal requires --confirm")
	}
	var t model.Template
	if e := store.Read(c.path("templates", r.Name), &t); e != nil {
		return e
	}
	if e := c.validateTemplate(t, r.Name); e != nil {
		return e
	}
	if e := c.removeTemplateDisk(t); e != nil {
		return e
	}
	return os.Remove(c.path("templates", r.Name))
}
func symbolName(name string) bool {
	return name == "kernel" || name == "kernel.debug" || strings.HasSuffix(name, ".ko") || strings.HasSuffix(name, ".ko.debug")
}
func collectSymbols(fsys fs.FS) ([]string, error) {
	out := []string{}
	e := fs.WalkDir(fsys, ".", func(path string, d fs.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if d.Type()&os.ModeSymlink != 0 {
			target, e := fs.Stat(fsys, path)
			if e == nil && target.IsDir() {
				return nil
			}
			if symbolName(d.Name()) {
				return fmt.Errorf("symbol file is a symlink: %s", path)
			}
			return nil
		}
		if !d.IsDir() && symbolName(d.Name()) {
			info, e := d.Info()
			if e != nil {
				return e
			}
			if !info.Mode().IsRegular() {
				return fmt.Errorf("symbol is not regular")
			}
			out = append(out, filepath.FromSlash(path))
		}
		return nil
	})
	slices.Sort(out)
	return out, e
}

// symbolCopy is a file to store in a symbol set, from its path in the source
// tree to its path in the stored set.
type symbolCopy struct{ from, to string }

// linuxSymbols selects a Linux kernel's files. A bundle holds vmlinux,
// bzImage (or vmlinuz), and optionally System.map, config, an initrd and
// lib/modules/RELEASE. A host build is a kernel build tree after
// "make modules_install INSTALL_MOD_PATH=$PWD"; modules are optional.
func linuxSymbols(fsys fs.FS, kind string) ([]symbolCopy, string, error) {
	pick := func(names ...string) string {
		for _, n := range names {
			if info, e := fs.Stat(fsys, n); e == nil && info.Mode().IsRegular() {
				return n
			}
		}
		return ""
	}
	kernel, release := "", ""
	if kind == "host-build" {
		kernel = pick("arch/x86/boot/bzImage")
		if b, e := fs.ReadFile(fsys, "include/config/kernel.release"); e == nil {
			release = strings.TrimSpace(string(b))
		}
	} else {
		kernel = pick("bzImage", "vmlinuz")
		if b, e := fs.ReadFile(fsys, "release"); e == nil {
			release = strings.TrimSpace(string(b))
		}
	}
	if kernel == "" || pick("vmlinux") == "" {
		return nil, "", fmt.Errorf("a Linux symbol source must contain vmlinux and a bzImage kernel")
	}
	out := []symbolCopy{{kernel, linuxKernel}, {"vmlinux", linuxDebug}}
	for from, to := range map[string]string{pick("System.map"): "System.map", pick("config", ".config"): "config", pick("initrd", "initrd.img", "initramfs.img"): linuxInitrd} {
		if from != "" {
			out = append(out, symbolCopy{from, to})
		}
	}
	entries, e := fs.ReadDir(fsys, "lib/modules")
	if e == nil {
		dirs := []string{}
		for _, d := range entries {
			if d.IsDir() {
				dirs = append(dirs, d.Name())
			}
		}
		if len(dirs) > 1 {
			return nil, "", fmt.Errorf("lib/modules must contain one kernel release, found %s", strings.Join(dirs, ", "))
		}
		if len(dirs) == 1 {
			if release != "" && release != dirs[0] {
				return nil, "", fmt.Errorf("modules are for %s but the kernel release is %s", dirs[0], release)
			}
			release = dirs[0]
			root := "lib/modules/" + release
			// Symlinks such as build and source point back into the tree.
			e = fs.WalkDir(fsys, root, func(p string, d fs.DirEntry, e error) error {
				if e != nil {
					return e
				}
				if d.Type().IsRegular() {
					out = append(out, symbolCopy{p, p})
				}
				return nil
			})
			if e != nil {
				return nil, "", e
			}
		}
	}
	if release != "" && !releaseRE.MatchString(release) {
		return nil, "", fmt.Errorf("invalid kernel release %q", release)
	}
	slices.SortFunc(out, func(a, b symbolCopy) int { return strings.Compare(a.to, b.to) })
	return out, release, nil
}

var releaseRE = regexp.MustCompile(`^[A-Za-z0-9._+-]{1,64}$`)

func (c *Controller) registerSymbols(r protocol.Request) (s model.SymbolSet, err error) {
	if r.Kind != "host-build" && r.Kind != "bundle" {
		return s, fmt.Errorf("symbol kind must be host-build or bundle")
	}
	osName, e := guestOS(r.GuestOS)
	if e != nil {
		return s, e
	}
	if exists(c.path("symbols", r.Name)) {
		return s, fmt.Errorf("symbol set already exists")
	}
	root, rel, source, e := c.openImport(r.Source)
	if e != nil {
		return s, e
	}
	defer func() { _ = root.Close() }()
	info, e := root.Stat(rel)
	if e != nil {
		return s, e
	}
	if !info.IsDir() {
		return s, fmt.Errorf("symbol source must be a directory")
	}
	tree, e := root.OpenRoot(rel)
	if e != nil {
		return s, e
	}
	defer func() { _ = tree.Close() }()
	copies, release := []symbolCopy{}, ""
	if osName == model.Linux {
		if copies, release, e = linuxSymbols(tree.FS(), r.Kind); e != nil {
			return s, e
		}
	} else {
		candidates, e := collectSymbols(tree.FS())
		if e != nil {
			return s, e
		}
		kernel, debug := false, false
		for _, p := range candidates {
			kernel = kernel || filepath.Base(p) == "kernel"
			debug = debug || filepath.Base(p) == "kernel.debug"
			copies = append(copies, symbolCopy{p, p})
		}
		if !kernel || !debug {
			return s, fmt.Errorf("symbol source must contain kernel and kernel.debug")
		}
	}
	dest := filepath.Join(c.Config.StateRoot, "symbol-files", r.Name)
	if exists(dest) {
		return s, fmt.Errorf("symbol storage already exists")
	}
	if e = os.MkdirAll(dest, 0750); e != nil {
		return s, e
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(dest)
		}
	}()
	files, arch := []model.SymbolFile{}, ""
	for _, p := range copies {
		// The tree is opened through os.Root; From never leaves it.
		hash, n, e := copyFromRoot(tree, filepath.FromSlash(p.from), filepath.Join(dest, filepath.FromSlash(p.to)))
		if e != nil {
			return s, e
		}
		fileArch, e := elfArch(filepath.Join(dest, filepath.FromSlash(p.to)))
		if e != nil {
			return s, fmt.Errorf("%s: %w", p.from, e)
		}
		if fileArch != "" && arch != "" && fileArch != arch {
			return s, fmt.Errorf("%s is for %s but other files are for %s", p.from, fileArch, arch)
		}
		arch = cmp.Or(arch, fileArch)
		files = append(files, model.SymbolFile{Path: filepath.FromSlash(p.to), SHA256: hash, Bytes: n})
	}
	b, e := json.Marshal(files)
	if e != nil {
		return s, e
	}
	hash := sha256.Sum256(b)
	s = model.SymbolSet{Record: model.NewRecord(), Name: r.Name, SourceKind: r.Kind, Source: source, StoredAt: dest, Files: files, ManifestSHA256: hex.EncodeToString(hash[:]), CreatedAt: c.now(), Release: release}
	if osName != model.FreeBSD {
		s.GuestOSName = osName
	}
	if arch = cmp.Or(arch, model.AMD64); arch != model.AMD64 {
		if osName != model.FreeBSD {
			return s, fmt.Errorf("%s symbol sets must be FreeBSD", arch)
		}
		s.ArchName = arch
	}
	return s, store.Write(c.path("symbols", r.Name), s)
}

// elfArch is the architecture of an ELF file, or "" for another kind of file.
func elfArch(path string) (string, error) {
	f, e := os.Open(path)
	if e != nil {
		return "", e
	}
	defer func() { _ = f.Close() }()
	// e_ident and e_machine; every supported architecture is little-endian.
	b := make([]byte, 20)
	if _, e = io.ReadFull(f, b); e != nil || string(b[:4]) != "\x7fELF" {
		return "", nil
	}
	switch machine := elf.Machine(binary.LittleEndian.Uint16(b[18:])); machine {
	case elf.EM_X86_64:
		return model.AMD64, nil
	case elf.EM_AARCH64:
		return model.ARM64, nil
	default:
		return "", fmt.Errorf("unsupported architecture %s", machine)
	}
}

func hashFile(path string) (string, error) {
	f, e := os.Open(path)
	if e != nil {
		return "", e
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, e = io.Copy(h, f); e != nil {
		return "", e
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// copyFile refuses a final symlink on either side so a planted link cannot
// redirect a root-owned copy.
func copyFile(from, to string) error {
	in, e := os.OpenFile(from, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if e != nil {
		return e
	}
	defer func() { _ = in.Close() }()
	_, _, e = copyFrom(in, to)
	return e
}
func copyFromRoot(root *os.Root, name, to string) (string, uint64, error) {
	in, e := root.Open(name)
	if e != nil {
		return "", 0, e
	}
	defer func() { _ = in.Close() }()
	return copyFrom(in, to)
}

// copyFrom copies an open regular file and returns the SHA-256 and size of
// exactly the bytes written.
func copyFrom(in *os.File, to string) (string, uint64, error) {
	info, e := in.Stat()
	if e != nil {
		return "", 0, e
	}
	if !info.Mode().IsRegular() {
		return "", 0, fmt.Errorf("not a regular file: %s", in.Name())
	}
	if e = os.MkdirAll(filepath.Dir(to), 0750); e != nil {
		return "", 0, e
	}
	out, e := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|syscall.O_NOFOLLOW, 0640)
	if e != nil {
		return "", 0, e
	}
	h := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(out, h), in)
	if e = joinClose(copyErr, out.Close()); e != nil {
		return "", 0, e
	}
	return hex.EncodeToString(h.Sum(nil)), uint64(n), nil
}

// writeVolume writes an image to an existing zvol in 1 MiB blocks, as
// dd bs=1m did, from a file the caller has already opened and checked.
func writeVolume(device string, in io.Reader) error {
	out, e := os.OpenFile(device, os.O_WRONLY, 0)
	if e != nil {
		return e
	}
	// Hide ReaderFrom/WriterTo so copy_file_range is never tried on a device.
	_, copyErr := io.CopyBuffer(struct{ io.Writer }{out}, struct{ io.Reader }{in}, make([]byte, 1<<20))
	if copyErr == nil {
		copyErr = out.Sync()
	}
	return joinClose(copyErr, out.Close())
}
func joinClose(e, closeErr error) error {
	if e != nil {
		return e
	}
	return closeErr
}
