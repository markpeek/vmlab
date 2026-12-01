package controller

import (
	"crypto/sha256"
	"debug/elf"
	"encoding/binary"
	"encoding/hex"
	"errors"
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
	canonical, err = filepath.EvalSymlinks(path)
	if err != nil {
		return nil, "", "", err
	}
	canonical, err = filepath.Abs(canonical)
	if err != nil {
		return nil, "", "", err
	}
	for _, allowed := range c.Config.AllowedImportRoots {
		r, err := filepath.EvalSymlinks(allowed)
		if err != nil || !withinPath(r, canonical) {
			continue
		}
		if rel, err = filepath.Rel(r, canonical); err != nil {
			return nil, "", "", err
		}
		root, err = os.OpenRoot(r)
		return root, rel, canonical, err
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
func (c *Controller) importTemplate(r protocol.Request) (tmpl model.Template, err error) {
	if exists(c.path("templates", r.Name)) {
		return tmpl, fmt.Errorf("template already exists")
	}
	osName, err := guestOS(r.GuestOS)
	if err != nil {
		return tmpl, err
	}
	switch {
	case osName == model.Linux && r.RootDevice == "":
		return tmpl, fmt.Errorf("a Linux template needs --root-device, the root= argument for the guest's root file system")
	case osName != model.Linux && r.RootDevice != "":
		return tmpl, fmt.Errorf("a root device applies only to Linux templates")
	case r.RootDevice != "" && !rootDeviceRE.MatchString(r.RootDevice):
		return tmpl, fmt.Errorf("invalid root device %q", r.RootDevice)
	}
	arch := r.Arch
	if arch == "" {
		arch = model.AMD64
	}
	switch {
	case !slices.Contains(model.Arches, arch):
		return tmpl, fmt.Errorf("unsupported architecture %q; use one of %s", arch, strings.Join(model.Arches, ", "))
	case arch != model.AMD64 && osName != model.FreeBSD:
		return tmpl, fmt.Errorf("%s templates must be FreeBSD", arch)
	}
	root, rel, source, err := c.openImport(r.Source)
	if err != nil {
		return tmpl, err
	}
	defer func() { _ = root.Close() }()
	in, err := root.Open(rel)
	if err != nil {
		return tmpl, err
	}
	defer func() { _ = in.Close() }()
	info, err := in.Stat()
	if err != nil {
		return tmpl, err
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return tmpl, fmt.Errorf("template source must be a nonempty regular file")
	}
	size := fmt.Sprint(((uint64(info.Size()) + 1048575) / 1048576) * 1048576)
	if r.Size != nil {
		size = *r.Size
	}
	if err = config.Size(size); err != nil {
		return tmpl, err
	}
	rootFS := ""
	if osName == model.FreeBSD {
		if rootFS, err = imageRootFS(in, info.Size()); err != nil {
			return tmpl, err
		}
	}
	// The host never mounts a ZFS root, so its volume needn't be tasted.
	tmpl, err = c.importDisk(r.Name, source, size, in, rootFS == model.RootZFS)
	if err != nil {
		return tmpl, err
	}
	defer func() {
		if err != nil {
			_ = c.removeTemplateDisk(tmpl)
		}
	}()
	tmpl.Bytes = uint64(info.Size())
	if osName != model.FreeBSD {
		tmpl.GuestOSName = osName
	}
	if arch != model.AMD64 {
		tmpl.ArchName = arch
	}
	tmpl.RootFS = rootFS
	tmpl.RootDevice = r.RootDevice
	if tmpl.TPM, err = tpmType(r.TPM, ""); err != nil {
		return tmpl, err
	}
	return tmpl, store.Write(c.path("templates", r.Name), tmpl)
}
func (c *Controller) removeTemplate(r protocol.Request) error {
	var tmpl model.Template
	if err := store.Read(c.path("templates", r.Name), &tmpl); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("no template named %s", r.Name)
		}
		return err
	}
	if err := c.validateTemplate(tmpl, r.Name); err != nil {
		return err
	}
	// Asked only about a template that exists.
	if !r.Confirm {
		return needsConfirm("template removal requires --confirm")
	}
	if err := c.removeTemplateDisk(tmpl); err != nil {
		return err
	}
	return os.Remove(c.path("templates", r.Name))
}

// kernelFileName reports the files of a FreeBSD kernel tree a kernel keeps.
func kernelFileName(name string) bool {
	return name == "kernel" || name == "kernel.debug" || strings.HasSuffix(name, ".ko") || strings.HasSuffix(name, ".ko.debug")
}
func collectKernelFiles(fsys fs.FS) ([]string, error) {
	out := []string{}
	err := fs.WalkDir(fsys, ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Type()&os.ModeSymlink != 0 {
			target, err := fs.Stat(fsys, path)
			if err == nil && target.IsDir() {
				return nil
			}
			if kernelFileName(entry.Name()) {
				return fmt.Errorf("kernel file is a symlink: %s", path)
			}
			return nil
		}
		if !entry.IsDir() && kernelFileName(entry.Name()) {
			info, err := entry.Info()
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() {
				return fmt.Errorf("kernel file is not regular: %s", path)
			}
			out = append(out, filepath.FromSlash(path))
		}
		return nil
	})
	slices.Sort(out)
	return out, err
}

// kernelCopy is a file to store in a kernel, from its path in the source tree
// to its path in the kernel.
type kernelCopy struct{ from, to string }

// linuxKernelFiles selects a Linux kernel's files. A bundle holds vmlinux,
// bzImage (or vmlinuz), and optionally System.map, config, an initrd and
// lib/modules/RELEASE. A host build is a kernel build tree after
// "make modules_install INSTALL_MOD_PATH=$PWD"; modules are optional.
func linuxKernelFiles(fsys fs.FS, kind string) ([]kernelCopy, string, error) {
	pick := func(names ...string) string {
		for _, n := range names {
			if info, err := fs.Stat(fsys, n); err == nil && info.Mode().IsRegular() {
				return n
			}
		}
		return ""
	}
	kernel, release := "", ""
	if kind == model.KernelKindBuild {
		kernel = pick("arch/x86/boot/bzImage")
		if b, err := fs.ReadFile(fsys, "include/config/kernel.release"); err == nil {
			release = strings.TrimSpace(string(b))
		}
	} else {
		kernel = pick("bzImage", "vmlinuz")
		if b, err := fs.ReadFile(fsys, "release"); err == nil {
			release = strings.TrimSpace(string(b))
		}
	}
	if kernel == "" || pick("vmlinux") == "" {
		return nil, "", fmt.Errorf("a Linux kernel source must contain vmlinux and a bzImage kernel")
	}
	out := []kernelCopy{{kernel, linuxKernel}, {"vmlinux", linuxDebug}}
	for from, to := range map[string]string{pick("System.map"): "System.map", pick("config", ".config"): "config", pick("initrd", "initrd.img", "initramfs.img"): linuxInitrd} {
		if from != "" {
			out = append(out, kernelCopy{from, to})
		}
	}
	entries, err := fs.ReadDir(fsys, "lib/modules")
	if err == nil {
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
			err = fs.WalkDir(fsys, root, func(p string, d fs.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if d.Type().IsRegular() {
					out = append(out, kernelCopy{p, p})
				}
				return nil
			})
			if err != nil {
				return nil, "", err
			}
		}
	}
	if release != "" && !releaseRE.MatchString(release) {
		return nil, "", fmt.Errorf("invalid kernel release %q", release)
	}
	slices.SortFunc(out, func(a, b kernelCopy) int { return strings.Compare(a.to, b.to) })
	return out, release, nil
}

var releaseRE = regexp.MustCompile(`^[A-Za-z0-9._+-]{1,64}$`)

// elfArch is the architecture of an ELF file, or "" for another kind of file.
func elfArch(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	// e_ident and e_machine; every supported architecture is little-endian.
	b := make([]byte, 20)
	if _, err = io.ReadFull(f, b); err != nil || string(b[:4]) != "\x7fELF" {
		return "", nil
	}
	switch machine := elf.Machine(binary.LittleEndian.Uint16(b[18:])); machine {
	case elf.EM_386:
		return model.I386, nil
	case elf.EM_AARCH64:
		return model.ARM64, nil
	case elf.EM_X86_64:
		return model.AMD64, nil
	default:
		return "", fmt.Errorf("unsupported architecture %s", machine)
	}
}

func hashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err = io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// copyFile refuses a final symlink on either side so a planted link cannot
// redirect a root-owned copy.
func copyFile(from, to string) error {
	in, err := os.OpenFile(from, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	_, _, err = copyFrom(in, to)
	return err
}

// copyFrom copies an open regular file and returns the SHA-256 and size of
// exactly the bytes written.
func copyFrom(in *os.File, to string) (string, uint64, error) {
	info, err := in.Stat()
	if err != nil {
		return "", 0, err
	}
	if !info.Mode().IsRegular() {
		return "", 0, fmt.Errorf("not a regular file: %s", in.Name())
	}
	if err = os.MkdirAll(filepath.Dir(to), 0750); err != nil {
		return "", 0, err
	}
	out, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|syscall.O_NOFOLLOW, 0640)
	if err != nil {
		return "", 0, err
	}
	h := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(out, h), in)
	if err = joinClose(copyErr, out.Close()); err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), uint64(n), nil
}

// writeVolume writes an image to an existing zvol in 1 MiB blocks, as
// dd bs=1m did, from a file the caller has already opened and checked.
func writeVolume(device string, in io.Reader) error {
	out, err := os.OpenFile(device, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	// Hide ReaderFrom/WriterTo so copy_file_range is never tried on a device.
	_, copyErr := io.CopyBuffer(struct{ io.Writer }{out}, struct{ io.Reader }{in}, make([]byte, 1<<20))
	if copyErr == nil {
		copyErr = out.Sync()
	}
	return joinClose(copyErr, out.Close())
}
func joinClose(err, closeErr error) error {
	if err != nil {
		return err
	}
	return closeErr
}
