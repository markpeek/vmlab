package controller

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"bhyve-automation-go/internal/config"
	"bhyve-automation-go/internal/model"
	"bhyve-automation-go/internal/store"
)

type collectionRecord struct {
	model.Record
	DumpSnapshot string `json:"dump_snapshot,omitempty"`
	DumpCopy     string `json:"dump_copy,omitempty"`
	SavecoreOK   bool   `json:"savecore_ok"`
	Verified     bool   `json:"verified"`
	ClearOK      bool   `json:"clear_ok"`
	CollectedAt  uint64 `json:"collected_at"`
}

func (c *Controller) collect(name string) (string, error) {
	v, e := c.status(name)
	if e != nil {
		return "", e
	}
	if v.Phase == model.Running {
		return "", fmt.Errorf("stop VM before collecting a dump")
	}
	stamp := c.now()
	base := filepath.Join(c.Config.ArtifactRoot, fmt.Sprintf("%s-%d", name, stamp))
	output := base
	for attempt := 0; attempt < 1000000; attempt++ {
		if attempt > 0 {
			output = fmt.Sprintf("%s-%06d", base, attempt)
		}
		e = os.Mkdir(output, 0750)
		if !os.IsExist(e) {
			break
		}
	}
	if e != nil {
		return "", e
	}
	if e = syncDirectory(c.Config.ArtifactRoot); e != nil {
		return "", e
	}
	snapshot, backup, e := c.preserveDump(v, output)
	if e != nil {
		return "", e
	}
	extractErr := c.extractDump(v, output, backup)
	for _, file := range []string{"serial.log", "bhyve.log", "bhyve-argv.json"} {
		src := filepath.Join(c.runtime(name), file)
		if exists(src) {
			if e = copyFile(src, filepath.Join(output, file)); e != nil {
				return "", e
			}
		}
	}
	var symbols model.SymbolSet
	if e = store.Read(c.path("symbols", v.Symbols), &symbols); e != nil {
		return "", e
	}
	if e = store.Write(filepath.Join(output, "vm.json"), v); e != nil {
		return "", e
	}
	if e = store.Write(filepath.Join(output, "symbols.json"), symbols); e != nil {
		return "", e
	}
	verifyErr := fmt.Errorf("savecore failed before verification")
	if extractErr == nil {
		verifyErr = verifyCore(output)
	}
	clearErr := fmt.Errorf("dump header retained because collection was not verified")
	if extractErr == nil && verifyErr == nil {
		clearErr = c.clearDump(v)
	}
	record := collectionRecord{Record: model.NewRecord(), DumpSnapshot: snapshot, DumpCopy: backup, SavecoreOK: extractErr == nil, Verified: verifyErr == nil, ClearOK: clearErr == nil, CollectedAt: stamp}
	if e = store.Write(filepath.Join(output, "collection.json"), record); e != nil {
		return "", e
	}
	if _, e = c.run("/bin/chmod", "-R", "g+rX,o-rwx", output); e != nil {
		return "", e
	}
	for _, e = range []error{extractErr, verifyErr, clearErr} {
		if e != nil {
			return "", e
		}
	}
	v.Phase = model.Collected
	return output, c.save(v)
}

// replaceFile writes a new file and renames it into place, replacing rather
// than following anything already at path.
func replaceFile(path string, b []byte) error {
	f, e := os.CreateTemp(filepath.Dir(path), ".report-*.tmp")
	if e != nil {
		return e
	}
	defer func() { _ = f.Close(); _ = os.Remove(f.Name()) }()
	if e = f.Chmod(0640); e != nil {
		return e
	}
	if _, e = f.Write(b); e != nil {
		return e
	}
	if e = f.Close(); e != nil {
		return e
	}
	return os.Rename(f.Name(), path)
}
func firstMatching(dir, prefix string) (string, error) {
	entries, e := os.ReadDir(dir)
	if e != nil {
		return "", e
	}
	for _, item := range entries {
		if strings.HasPrefix(item.Name(), prefix) {
			return filepath.Join(dir, item.Name()), nil
		}
	}
	return "", fmt.Errorf("missing %s* in %s", prefix, dir)
}
func verifyCore(dir string) error {
	for _, prefix := range []string{"vmcore.", "info."} {
		p, e := firstMatching(dir, prefix)
		if e != nil {
			return e
		}
		s, e := os.Lstat(p)
		if e != nil || !s.Mode().IsRegular() || s.Size() == 0 {
			return fmt.Errorf("%s is missing, empty, or not regular", p)
		}
	}
	return nil
}
func latestRun(root, name string) (string, error) {
	entries, e := os.ReadDir(root)
	if e != nil {
		return "", e
	}
	// Exact VM names and canonical numbers keep other VMs' artifacts out.
	// Order optional fixed-width retry suffixes within the same timestamp.
	latest := ""
	var foundStamp, foundAttempt uint64
	for _, item := range entries {
		suffix, ok := strings.CutPrefix(item.Name(), name+"-")
		if !ok || !item.IsDir() {
			continue
		}
		stamp, retry, hasRetry := strings.Cut(suffix, "-")
		n, e := strconv.ParseUint(stamp, 10, 64)
		if e != nil || strconv.FormatUint(n, 10) != stamp {
			continue
		}
		var attempt uint64
		if hasRetry {
			attempt, e = strconv.ParseUint(retry, 10, 64)
			if e != nil || attempt == 0 || fmt.Sprintf("%06d", attempt) != retry || len(retry) != 6 {
				continue
			}
		}
		if latest == "" || n > foundStamp || (n == foundStamp && attempt > foundAttempt) {
			latest, foundStamp, foundAttempt = item.Name(), n, attempt
		}
	}
	if latest == "" {
		return "", fmt.Errorf("no collected run for %s", name)
	}
	return filepath.Join(root, latest), nil
}

var artifactName = regexp.MustCompile(`^[A-Za-z0-9._-]{1,255}$`)

func (c *Controller) snapshotModule(dir, path string) (model.AnalysisModule, error) {
	var m model.AnalysisModule
	// Reject symlinked modules, including the debug sibling, before resolving imports.
	for _, p := range []string{path, path + ".debug"} {
		s, e := os.Lstat(p)
		if e != nil {
			return m, e
		}
		if !s.Mode().IsRegular() {
			return m, fmt.Errorf("analysis module must be regular: %s", p)
		}
	}
	root, rel, source, e := c.openImport(path)
	if e != nil {
		return m, e
	}
	defer func() { _ = root.Close() }()
	if filepath.Ext(source) != ".ko" || !artifactName.MatchString(filepath.Base(source)) {
		return m, fmt.Errorf("unsafe analysis module name")
	}
	// Hash and copy through one handle per file, so the copy is of the bytes
	// that were hashed even if the import path is swapped meanwhile.
	files := []*os.File{}
	defer func() {
		for _, f := range files {
			_ = f.Close()
		}
	}()
	hashes := []string{}
	for _, name := range []string{rel, rel + ".debug"} {
		f, e := root.Open(name)
		if e != nil {
			return m, e
		}
		files = append(files, f)
		h := sha256.New()
		if _, e = io.Copy(h, f); e != nil {
			return m, e
		}
		if _, e = f.Seek(0, io.SeekStart); e != nil {
			return m, e
		}
		hashes = append(hashes, hex.EncodeToString(h.Sum(nil)))
	}
	mh, dh := hashes[0], hashes[1]
	dest := filepath.Join(dir, "modules", mh[:16]+"-"+dh[:16])
	m = model.AnalysisModule{Source: source, DebugSource: source + ".debug", Module: filepath.Join(dest, filepath.Base(source)), Debug: filepath.Join(dest, filepath.Base(source)+".debug"), ModuleSHA256: mh, DebugSHA256: dh}
	for i, to := range []string{m.Module, m.Debug} {
		got, _, e := copyFrom(files[i], to)
		if e != nil {
			return m, e
		}
		if got != hashes[i] {
			return m, fmt.Errorf("analysis module changed during snapshot")
		}
	}
	return m, nil
}
func kgdbCommands(modules []model.AnalysisModule) (string, error) {
	s := "set pagination off\n"
	for _, m := range modules {
		if strings.ContainsAny(m.Module, "\"'\\;") || strings.IndexFunc(m.Module, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
			return "", fmt.Errorf("unsafe kgdb module path")
		}
		s += "add-kld " + m.Module + "\n"
	}
	return s + "printf \"\\n=== panic ===\\n\"\np panicstr\ninfo threads\nthread apply all bt full\nquit\n", nil
}
func (c *Controller) analyze(name string, paths []string) (string, error) {
	v, e := c.load(name)
	if e != nil {
		return "", e
	}
	dir, e := latestRun(c.Config.ArtifactRoot, name)
	if e != nil {
		return "", e
	}
	var collection collectionRecord
	if e = store.Read(filepath.Join(dir, "collection.json"), &collection); e != nil {
		return "", e
	}
	if !collection.Verified || !collection.ClearOK || !collection.SavecoreOK {
		return "", fmt.Errorf("collection was not completed")
	}
	var symbols model.SymbolSet
	if e = store.Read(filepath.Join(dir, "symbols.json"), &symbols); e != nil {
		return "", e
	}

	if e = config.Name(symbols.Name); e != nil {
		return "", e
	}
	if symbols.StoredAt != filepath.Join(c.Config.StateRoot, "symbol-files", symbols.Name) {
		return "", fmt.Errorf("invalid recorded symbol storage")
	}
	kernel := ""
	for _, f := range symbols.Files {
		if !filepath.IsLocal(f.Path) {
			return "", fmt.Errorf("unsafe symbol path")
		}
		if filepath.Base(f.Path) == "kernel.debug" {
			kernel = filepath.Join(symbols.StoredAt, f.Path)
			hash, e := hashFile(kernel)
			if e != nil {
				return "", e
			}
			if hash != f.SHA256 {
				return "", fmt.Errorf("kernel checksum mismatch")
			}
			break
		}
	}
	if kernel == "" {
		return "", fmt.Errorf("symbol manifest has no kernel.debug")
	}
	core, e := firstMatching(dir, "vmcore.")
	if e != nil {
		return "", e
	}
	modules := []model.AnalysisModule{}
	for _, p := range paths {
		m, e := c.snapshotModule(dir, p)
		if e != nil {
			return "", e
		}
		modules = append(modules, m)
	}
	commands, e := kgdbCommands(modules)
	if e != nil {
		return "", e
	}
	out, e := c.Runner.Run(c.ctx, kgdb, []string{"-q", kernel, core}, []byte(commands))
	if e != nil {
		return "", e
	}
	report := filepath.Join(dir, "kgdb.txt")
	if e = replaceFile(report, append(out.Stdout, out.Stderr...)); e != nil {
		return "", e
	}
	record := struct {
		model.Record
		VM         string                 `json:"vm"`
		Kernel     string                 `json:"kernel"`
		Core       string                 `json:"core"`
		Report     string                 `json:"report"`
		Modules    []model.AnalysisModule `json:"modules"`
		AnalyzedAt uint64                 `json:"analyzed_at"`
	}{model.NewRecord(), v.Name, kernel, core, report, modules, c.now()}
	if e = store.Write(filepath.Join(dir, "analysis.json"), record); e != nil {
		return "", e
	}
	_, e = c.run("/bin/chmod", "-R", "a-w,g+rX,o-rwx", dir)
	return report, e
}
