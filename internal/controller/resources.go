package controller

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"bhyve-automation-go/internal/config"
	"bhyve-automation-go/internal/model"
	"bhyve-automation-go/internal/protocol"
	"bhyve-automation-go/internal/store"
)

func (c *Controller) allowedImport(path string) (string, error) {
	canonical, e := filepath.EvalSymlinks(path)
	if e != nil {
		return "", e
	}
	canonical, e = filepath.Abs(canonical)
	if e != nil {
		return "", e
	}
	for _, root := range c.Config.AllowedImportRoots {
		r, e := filepath.EvalSymlinks(root)
		if e == nil && withinPath(r, canonical) {
			return canonical, nil
		}
	}
	return "", fmt.Errorf("import %s outside allowed_import_roots", canonical)
}
func (c *Controller) importTemplate(r protocol.Request) (t model.Template, err error) {
	if exists(c.path("templates", r.Name)) {
		return t, fmt.Errorf("template already exists")
	}
	source, e := c.allowedImport(r.Source)
	if e != nil {
		return t, e
	}
	info, e := os.Stat(source)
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
	ds := c.Config.TemplateDataset(r.Name)
	if e = c.datasetChild(ds); e != nil {
		return t, e
	}
	if _, e = c.run(zfs, "create", "-p", "-V", size, ds); e != nil {
		return t, e
	}
	defer func() {
		if err != nil {
			_, _ = c.run(zfs, "destroy", "-r", ds)
		}
	}()
	if _, e = c.run("/bin/dd", "if="+source, "of=/dev/zvol/"+ds, "bs=1m"); e != nil {
		return t, e
	}
	if _, e = c.run(zfs, "snapshot", ds+"@ready"); e != nil {
		return t, e
	}
	t = model.Template{Record: model.NewRecord(), Name: r.Name, Dataset: ds, Snapshot: ds + "@ready", Source: source, Bytes: uint64(info.Size()), CreatedAt: c.now()}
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
	if t.Dataset != c.Config.TemplateDataset(r.Name) {
		return fmt.Errorf("invalid template dataset")
	}
	if e := c.datasetChild(t.Dataset); e != nil {
		return e
	}
	if _, e := c.run(zfs, "destroy", "-r", t.Dataset); e != nil {
		return e
	}
	return os.Remove(c.path("templates", r.Name))
}
func symbolName(name string) bool {
	return name == "kernel" || name == "kernel.debug" || strings.HasSuffix(name, ".ko") || strings.HasSuffix(name, ".ko.debug")
}
func collectSymbols(root string) ([]string, error) {
	out := []string{}
	e := filepath.WalkDir(root, func(path string, d fs.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if d.Type()&os.ModeSymlink != 0 {
			target, e := os.Stat(path)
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
			rel, e := filepath.Rel(root, path)
			if e != nil {
				return e
			}
			out = append(out, rel)
		}
		return nil
	})
	slices.Sort(out)
	return out, e
}
func (c *Controller) registerSymbols(r protocol.Request) (s model.SymbolSet, err error) {
	if r.Kind != "host-build" && r.Kind != "bundle" {
		return s, fmt.Errorf("symbol kind must be host-build or bundle")
	}
	if exists(c.path("symbols", r.Name)) {
		return s, fmt.Errorf("symbol set already exists")
	}
	source, e := c.allowedImport(r.Source)
	if e != nil {
		return s, e
	}
	info, e := os.Stat(source)
	if e != nil {
		return s, e
	}
	if !info.IsDir() {
		return s, fmt.Errorf("symbol source must be a directory")
	}
	candidates, e := collectSymbols(source)
	if e != nil {
		return s, e
	}
	kernel, debug := false, false
	for _, p := range candidates {
		kernel = kernel || filepath.Base(p) == "kernel"
		debug = debug || filepath.Base(p) == "kernel.debug"
	}
	if !kernel || !debug {
		return s, fmt.Errorf("symbol source must contain kernel and kernel.debug")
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
	files := []model.SymbolFile{}
	for _, p := range candidates {
		to := filepath.Join(dest, p)
		if e = copyFile(filepath.Join(source, p), to); e != nil {
			return s, e
		}
		hash, e := hashFile(to)
		if e != nil {
			return s, e
		}
		info, e := os.Stat(to)
		if e != nil {
			return s, e
		}
		files = append(files, model.SymbolFile{Path: p, SHA256: hash, Bytes: uint64(info.Size())})
	}
	b, e := json.Marshal(files)
	if e != nil {
		return s, e
	}
	hash := sha256.Sum256(b)
	s = model.SymbolSet{Record: model.NewRecord(), Name: r.Name, SourceKind: r.Kind, Source: source, StoredAt: dest, Files: files, ManifestSHA256: hex.EncodeToString(hash[:]), CreatedAt: c.now()}
	return s, store.Write(c.path("symbols", r.Name), s)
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
	info, e := in.Stat()
	if e != nil {
		return e
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("not a regular file: %s", from)
	}
	if e = os.MkdirAll(filepath.Dir(to), 0750); e != nil {
		return e
	}
	out, e := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|syscall.O_NOFOLLOW, 0640)
	if e != nil {
		return e
	}
	_, copyErr := io.Copy(out, in)
	return joinClose(copyErr, out.Close())
}
func joinClose(e, closeErr error) error {
	if e != nil {
		return e
	}
	return closeErr
}
