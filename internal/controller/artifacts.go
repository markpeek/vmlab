package controller

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"vmlab/internal/model"
	"vmlab/internal/store"
)

type collectionRecord struct {
	model.Record
	Method       string `json:"method,omitempty"`
	DumpSnapshot string `json:"dump_snapshot,omitempty"`
	DumpCopy     string `json:"dump_copy,omitempty"`
	// SavecoreOK reports that the core was extracted, by savecore or the
	// method's equivalent; the name is kept for existing records.
	SavecoreOK  bool   `json:"savecore_ok"`
	Verified    bool   `json:"verified"`
	ClearOK     bool   `json:"clear_ok"`
	CollectedAt uint64 `json:"collected_at"`
}

func (c *Controller) artifactDir(name string) (string, error) {
	stamp := c.now()
	base := filepath.Join(c.Config.ArtifactRoot, fmt.Sprintf("%s-%d", name, stamp))
	output := base
	var e error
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
	return output, syncDirectory(c.Config.ArtifactRoot)
}

func (c *Controller) collect(name string) (string, error) {
	v, e := c.status(name)
	if e != nil {
		return "", e
	}
	method := v.DumpMethodName()
	if method == model.DumpGuestMemory {
		if v.Phase != model.Running {
			return "", fmt.Errorf("guest-memory dumps are taken from the running, panicked guest; VM %s has stopped", name)
		}
	} else if v.Phase == model.Running {
		return "", fmt.Errorf("stop VM before collecting a dump")
	}
	stamp := c.now()
	output, e := c.artifactDir(name)
	if e != nil {
		return "", e
	}
	record := collectionRecord{
		Record:      model.NewRecord(),
		Method:      method,
		CollectedAt: stamp,
	}
	var extractErr, verifyErr, clearErr error
	switch method {
	case model.DumpGuestMemory:
		core := filepath.Join(output, guestMemoryCore)
		extractErr = c.engineFor(v).dumpMemory(v, core)
		// The core is complete, or failed, before the guest is released.
		if _, e = c.stop(name, true); e != nil {
			return "", e
		}
		if v, e = c.load(name); e != nil {
			return "", e
		}
		if extractErr == nil {
			verifyErr = verifyKdumpCore(core)
		}
	default:
		snapshot, backup, e := c.preserveDump(v, output)
		if e != nil {
			return "", e
		}
		record.DumpSnapshot, record.DumpCopy = snapshot, backup
		if method == model.DumpKdump {
			extractErr = c.extractKdump(v, output, backup)
			if extractErr == nil {
				verifyErr = verifyLinuxCore(output)
			}
		} else {
			extractErr = c.extractDump(v, output, backup)
			if extractErr == nil {
				verifyErr = verifyCore(output)
			}
		}
	}
	if extractErr != nil {
		verifyErr = fmt.Errorf("extraction failed before verification")
	}
	// Logs hold guest output, so only their ends are kept.
	for _, file := range []string{"serial.log.1", "serial.log", "hypervisor.log", "hypervisor-argv.json", "fsck.log"} {
		src := filepath.Join(c.runtime(name), file)
		if exists(src) {
			if e = copyLog(src, filepath.Join(output, file)); e != nil {
				return "", e
			}
		}
	}
	// The TPM's log, not its state: the state holds the VM's keys.
	if v.TPM != "" && exists(c.tpmLog(name)) {
		if e = copyLog(c.tpmLog(name), filepath.Join(output, "swtpm.log")); e != nil {
			return "", e
		}
	}
	kern, e := c.bootedKernel(v)
	if e != nil {
		return "", e
	}
	if e = store.Write(filepath.Join(output, "vm.json"), v); e != nil {
		return "", e
	}
	if e = store.Write(filepath.Join(output, "kernel.json"), kern); e != nil {
		return "", e
	}
	clearErr = fmt.Errorf("dump header retained because collection was not verified")
	if extractErr == nil && verifyErr == nil {
		clearErr = c.clearDump(v, method)
	}
	record.SavecoreOK, record.Verified, record.ClearOK = extractErr == nil, verifyErr == nil, clearErr == nil
	if e = store.Write(filepath.Join(output, "collection.json"), record); e != nil {
		return "", e
	}
	if e = c.chmodTree(output, "g+rX,o-rwx"); e != nil {
		return "", e
	}
	// swtpm may write TPM data to its log, which is root-only on the host;
	// its copy stays root-only too, unlike the rest of the run.
	if p := filepath.Join(output, "swtpm.log"); exists(p) {
		if e = os.Chmod(p, 0600); e != nil {
			return "", e
		}
	}
	for _, e = range []error{extractErr, verifyErr, clearErr} {
		if e != nil {
			return "", e
		}
	}
	v.Phase = model.Collected
	return output, c.save(v)
}

// chmodTree applies a symbolic mode to a collected artifact tree.
func (c *Controller) chmodTree(dir, mode string) error {
	_, e := c.run("/bin/chmod", "-R", mode, dir)
	return e
}

// guestMemoryCore is the kdump-compressed core QEMU writes.
const guestMemoryCore = "vmcore.kdump"

// verifyKdumpCore checks the kdump-compressed signature QEMU writes.
func verifyKdumpCore(path string) error {
	f, e := os.Open(path)
	if e != nil {
		return e
	}
	defer func() { _ = f.Close() }()
	b := make([]byte, 8)
	if _, e = io.ReadFull(f, b); e != nil || (string(b) != "KDUMP   " && !strings.HasPrefix(string(b), "\x7fELF")) {
		return fmt.Errorf("%s is not a kdump or ELF core", path)
	}
	return nil
}

// verifyLinuxCore requires a kdump or ELF vmcore copied from the guest.
func verifyLinuxCore(dir string) error {
	core, e := linuxCore(dir)
	if e != nil {
		return e
	}
	s, e := os.Lstat(core)
	if e != nil || !s.Mode().IsRegular() || s.Size() == 0 {
		return fmt.Errorf("%s is missing, empty, or not regular", core)
	}
	return verifyKdumpCore(core)
}

// linuxCore finds the vmcore in a collection: QEMU's guest-memory core, a
// kdump-tools dump.STAMP, or a Fedora kexec-tools vmcore.
func linuxCore(dir string) (string, error) {
	if p := filepath.Join(dir, guestMemoryCore); exists(p) {
		return p, nil
	}
	entries, e := os.ReadDir(filepath.Join(dir, "kdump"))
	if e != nil {
		return "", fmt.Errorf("no Linux vmcore in %s", dir)
	}
	// Prefer a core reassembled from makedumpfile's flattened format.
	for _, reassembled := range []bool{true, false} {
		for _, item := range entries {
			n := item.Name()
			if strings.HasSuffix(n, ".kdump") != reassembled {
				continue
			}
			if base := strings.TrimSuffix(n, ".kdump"); base == "vmcore" || strings.HasPrefix(base, "dump.") {
				return filepath.Join(dir, "kdump", n), nil
			}
		}
	}
	return "", fmt.Errorf("no Linux vmcore in %s", dir)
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

// snapshotModule copies an analysis module, and its sibling .ko.debug, into
// the run. FreeBSD modules require the debug sibling; a Linux module carries
// its own debug information, so its sibling is optional.
func (c *Controller) snapshotModule(dir, path string, requireDebug bool) (model.AnalysisModule, error) {
	var m model.AnalysisModule
	debug := requireDebug
	if !requireDebug {
		if s, e := os.Lstat(path + ".debug"); e == nil || !os.IsNotExist(e) {
			debug = true
			if e == nil && !s.Mode().IsRegular() {
				return m, fmt.Errorf("analysis module must be regular: %s.debug", path)
			}
		}
	}
	paths := []string{path}
	if debug {
		paths = append(paths, path+".debug")
	}
	// Reject symlinked modules, including the debug sibling, before resolving imports.
	for _, p := range paths {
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
	names := []string{rel}
	if debug {
		names = append(names, rel+".debug")
	}
	hashes := []string{}
	for _, name := range names {
		f, e := openRegular(root, name)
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
	mh, dh := hashes[0], ""
	id := mh[:16]
	if debug {
		dh = hashes[1]
		id += "-" + dh[:16]
	}
	dest := filepath.Join(dir, "modules", id)
	m = model.AnalysisModule{
		Source:       source,
		Module:       filepath.Join(dest, filepath.Base(source)),
		ModuleSHA256: mh,
	}
	targets := []string{m.Module}
	if debug {
		m.DebugSource, m.Debug, m.DebugSHA256 = source+".debug", filepath.Join(dest, filepath.Base(source)+".debug"), dh
		targets = append(targets, m.Debug)
	}
	for i, to := range targets {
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

// extraModules copies the run kernel's out-of-tree modules into the run, for
// the analyzer to load. FreeBSD modules need their debug file; a Linux module
// carries its own. A module given with --module is loaded from there instead.
func (c *Controller) extraModules(dir string, files []kernelFile, explicit map[string]bool, linux bool) ([]model.AnalysisModule, error) {
	debug := map[string]kernelFile{}
	for _, f := range files {
		if f.role == model.RoleExtraDebug {
			debug[strings.TrimSuffix(path.Base(f.rel), ".debug")] = f
		}
	}
	out := []model.AnalysisModule{}
	for _, f := range files {
		name := path.Base(f.rel)
		if f.role != model.RoleExtra || explicit[name] || !artifactName.MatchString(name) {
			continue
		}
		d, hasDebug := debug[name]
		if !linux && !hasDebug {
			continue
		}
		dest := filepath.Join(dir, "modules", "extra")
		if e := os.MkdirAll(dest, 0750); e != nil {
			return nil, e
		}
		m := model.AnalysisModule{
			Source:       f.rel,
			Module:       filepath.Join(dest, name),
			ModuleSHA256: path.Base(f.abs),
		}
		if e := copyFile(f.abs, m.Module); e != nil && !os.IsExist(e) {
			return nil, e
		}
		if hasDebug {
			m.DebugSource, m.Debug, m.DebugSHA256 = d.rel, m.Module+".debug", path.Base(d.abs)
			if e := copyFile(d.abs, m.Debug); e != nil && !os.IsExist(e) {
				return nil, e
			}
		}
		out = append(out, m)
	}
	return out, nil
}

// moduleTree links a Linux kernel's module tree, which the store keeps by
// hash, under its real names for crash.
func (c *Controller) moduleTree(vm, release string, files []kernelFile) (string, error) {
	base := filepath.Join(c.runtime(vm), "analysis")
	if e := os.RemoveAll(base); e != nil {
		return "", e
	}
	prefix := "lib/modules/" + release + "/"
	tree := filepath.Join(base, "lib", "modules", release)
	found := false
	for _, f := range files {
		rel, ok := strings.CutPrefix(f.rel, prefix)
		if !ok {
			continue
		}
		dest := filepath.Join(tree, filepath.FromSlash(rel))
		if !withinPath(tree, dest) {
			return "", fmt.Errorf("unsafe module path %s", f.rel)
		}
		if e := os.MkdirAll(filepath.Dir(dest), 0700); e != nil {
			return "", e
		}
		if e := os.Symlink(f.abs, dest); e != nil {
			return "", e
		}
		found = true
	}
	if !found {
		return "", nil
	}
	return tree, nil
}

// bootedKernel is the kernel v last started with, which a dump came from.
func (c *Controller) bootedKernel(v model.VM) (model.Kernel, error) {
	if v.Booted == nil {
		return c.kernelFor(v)
	}
	var k model.Kernel
	var e error
	if vm, n, ok := strings.Cut(v.Booted.Kernel, "#"); ok {
		g, err := strconv.ParseUint(n, 10, 32)
		if err != nil || vm != v.Name {
			return k, fmt.Errorf("invalid boot record %q", v.Booted.Kernel)
		}
		k, e = c.generation(v.Name, uint32(g))
	} else {
		k, e = c.namedKernel(v.Booted.Kernel)
	}
	if e != nil {
		return k, fmt.Errorf("the kernel VM %s booted, %s: %w", v.Name, v.Booted.Kernel, e)
	}
	if k.ManifestSHA256 != v.Booted.Manifest {
		return k, fmt.Errorf("kernel %s has changed since VM %s booted it", k.Name, v.Name)
	}
	return k, nil
}

func unsafeScriptPath(p string) bool {
	return strings.ContainsAny(p, "\"'\\;|<>$`") || strings.IndexFunc(p, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0
}

func kgdbCommands(modules []model.AnalysisModule) (string, error) {
	s := "set pagination off\n"
	for _, m := range modules {
		if unsafeScriptPath(m.Module) {
			return "", fmt.Errorf("unsafe kgdb module path")
		}
		s += "add-kld " + m.Module + "\n"
	}
	return s + "printf \"\\n=== panic ===\\n\"\np panicstr\ninfo threads\nthread apply all bt full\nquit\n", nil
}

// crashCommands is the batch script for crash(8). Modules from the kernel
// are loaded with mod -S; explicit analysis modules replace them.
func crashCommands(modules []model.AnalysisModule, moduleTree string) (string, error) {
	s := "set scroll off\nsys\nbt\n"
	if moduleTree != "" {
		if unsafeScriptPath(moduleTree) {
			return "", fmt.Errorf("unsafe crash module path")
		}
		s += "mod -S " + moduleTree + "\n"
	}
	for _, m := range modules {
		p := m.Module
		if m.Debug != "" {
			p = m.Debug
		}
		if unsafeScriptPath(p) {
			return "", fmt.Errorf("unsafe crash module path")
		}
		name := strings.ReplaceAll(strings.TrimSuffix(filepath.Base(m.Module), ".ko"), "-", "_")
		s += "mod -s " + name + " " + p + "\n"
	}
	return s + "bt\nlog\nps\nbt -a\nexit\n", nil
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
		if errors.Is(e, fs.ErrNotExist) {
			return "", fmt.Errorf("the latest run of %s has not been collected; run collect first", name)
		}
		return "", e
	}
	if !collection.Verified || !collection.ClearOK || !collection.SavecoreOK {
		return "", fmt.Errorf("collection was not completed")
	}
	kern, e := runKernel(dir)
	if e != nil {
		return "", e
	}
	files, e := c.verifiedKernel(kern)
	if e != nil {
		return "", e
	}
	linux := kern.GuestOS() == model.Linux
	debugName, analyzer, report := "kernel.debug", c.Config.KGDB, "kgdb.txt"
	if linux {
		debugName, analyzer, report = linuxDebug, c.Config.Crash, "crash.txt"
	}
	kernel := ""
	for _, f := range files {
		if filepath.Base(f.rel) == debugName && f.role == "" {
			kernel = f.abs
			break
		}
	}
	if kernel == "" {
		return "", fmt.Errorf("kernel %s has no %s", kern.Name, debugName)
	}
	if !c.Config.DryRun && !regularFile(analyzer) {
		return "", fmt.Errorf("%s is not installed on this host; the collected run in %s is ready for offline analysis with %s", analyzer, dir, debugName)
	}
	var core string
	if linux {
		core, e = linuxCore(dir)
	} else {
		core, e = firstMatching(dir, "vmcore.")
	}
	if e != nil {
		return "", e
	}
	modules := []model.AnalysisModule{}
	explicit := map[string]bool{}
	for _, p := range paths {
		m, e := c.snapshotModule(dir, p, !linux)
		if e != nil {
			return "", e
		}
		modules = append(modules, m)
		explicit[filepath.Base(p)] = true
	}
	extras, e := c.extraModules(dir, files, explicit, linux)
	if e != nil {
		return "", e
	}
	modules = append(modules, extras...)
	var commands string
	var args []string
	if linux {
		tree := ""
		if kern.Release != "" && len(paths) == 0 {
			if tree, e = c.moduleTree(name, kern.Release, files); e != nil {
				return "", e
			}
			defer func() { _ = os.RemoveAll(filepath.Join(c.runtime(name), "analysis")) }()
		}
		commands, e = crashCommands(modules, tree)
		args = []string{"-s", kernel, core}
	} else {
		commands, e = kgdbCommands(modules)
		args = []string{"-q", kernel, core}
	}
	if e != nil {
		return "", e
	}
	out, e := c.Runner.Run(c.ctx, analyzer, args, []byte(commands))
	if e != nil {
		return "", e
	}
	text := append(out.Stdout, out.Stderr...)
	reportPath := filepath.Join(dir, report)
	if e = replaceFile(reportPath, text); e != nil {
		return "", e
	}
	conclusive := conclusiveReport(linux, string(text))
	record := struct {
		model.Record
		VM         string                 `json:"vm"`
		GuestOS    string                 `json:"guest_os"`
		Analyzer   string                 `json:"analyzer"`
		Kernel     string                 `json:"kernel"`
		Core       string                 `json:"core"`
		Report     string                 `json:"report"`
		Conclusive bool                   `json:"conclusive"`
		Modules    []model.AnalysisModule `json:"modules"`
		AnalyzedAt uint64                 `json:"analyzed_at"`
	}{model.NewRecord(), v.Name, kern.GuestOS(), filepath.Base(analyzer), kernel, core, reportPath, conclusive, modules, c.now()}
	if e = store.Write(filepath.Join(dir, "analysis.json"), record); e != nil {
		return "", e
	}
	return reportPath, c.chmodTree(dir, "a-w,g+rX,o-rwx")
}

// conclusiveReport reports whether an analyzer found the panic: kgdb must
// print a panicstr, and crash its PANIC line.
func conclusiveReport(linux bool, text string) bool {
	if linux {
		return strings.Contains(text, "PANIC:")
	}
	_, after, ok := strings.Cut(text, "=== panic ===")
	return ok && strings.Contains(after, "$1 = ") && !strings.Contains(after, "$1 = 0x0")
}
