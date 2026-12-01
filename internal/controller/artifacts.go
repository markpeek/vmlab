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
	var err error
	for attempt := 0; attempt < 1000000; attempt++ {
		if attempt > 0 {
			output = fmt.Sprintf("%s-%06d", base, attempt)
		}
		err = os.Mkdir(output, 0750)
		if !os.IsExist(err) {
			break
		}
	}
	if err != nil {
		return "", err
	}
	return output, syncDirectory(c.Config.ArtifactRoot)
}

func (c *Controller) collect(name string) (string, error) {
	vm, err := c.status(name)
	if err != nil {
		return "", err
	}
	method := vm.DumpMethodName()
	if method == model.DumpGuestMemory {
		if vm.Phase != model.Running {
			return "", fmt.Errorf("guest-memory dumps are taken from the running, panicked guest; VM %s has stopped", name)
		}
	} else if vm.Phase == model.Running {
		return "", fmt.Errorf("stop VM before collecting a dump")
	}
	stamp := c.now()
	output, err := c.artifactDir(name)
	if err != nil {
		return "", err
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
		extractErr = c.engineFor(vm).dumpMemory(vm, core)
		// The core is complete, or failed, before the guest is released.
		if _, err = c.stop(name, true); err != nil {
			return "", err
		}
		if vm, err = c.load(name); err != nil {
			return "", err
		}
		if extractErr == nil {
			verifyErr = verifyKdumpCore(core)
		}
	default:
		snapshot, backup, err := c.preserveDump(vm, output)
		if err != nil {
			return "", err
		}
		record.DumpSnapshot, record.DumpCopy = snapshot, backup
		if method == model.DumpKdump {
			extractErr = c.extractKdump(vm, output, backup)
			if extractErr == nil {
				verifyErr = verifyLinuxCore(output)
			}
		} else {
			extractErr = c.extractDump(vm, output, backup)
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
			if err = copyLog(src, filepath.Join(output, file)); err != nil {
				return "", err
			}
		}
	}
	// The TPM's log, not its state: the state holds the VM's keys.
	if vm.TPM != "" && exists(c.tpmLog(name)) {
		if err = copyLog(c.tpmLog(name), filepath.Join(output, "swtpm.log")); err != nil {
			return "", err
		}
	}
	kern, err := c.bootedKernel(vm)
	if err != nil {
		return "", err
	}
	if err = store.Write(filepath.Join(output, "vm.json"), vm); err != nil {
		return "", err
	}
	if err = store.Write(filepath.Join(output, "kernel.json"), kern); err != nil {
		return "", err
	}
	clearErr = fmt.Errorf("dump header retained because collection was not verified")
	if extractErr == nil && verifyErr == nil {
		clearErr = c.clearDump(vm, method)
	}
	record.SavecoreOK, record.Verified, record.ClearOK = extractErr == nil, verifyErr == nil, clearErr == nil
	if err = store.Write(filepath.Join(output, "collection.json"), record); err != nil {
		return "", err
	}
	if err = c.chmodTree(output, "g+rX,o-rwx"); err != nil {
		return "", err
	}
	// swtpm may write TPM data to its log, which is root-only on the host;
	// its copy stays root-only too, unlike the rest of the run.
	if p := filepath.Join(output, "swtpm.log"); exists(p) {
		if err = os.Chmod(p, 0600); err != nil {
			return "", err
		}
	}
	for _, err = range []error{extractErr, verifyErr, clearErr} {
		if err != nil {
			return "", err
		}
	}
	vm.Phase = model.Collected
	return output, c.save(vm)
}

// chmodTree applies a symbolic mode to a collected artifact tree.
func (c *Controller) chmodTree(dir, mode string) error {
	_, err := c.run("/bin/chmod", "-R", mode, dir)
	return err
}

// guestMemoryCore is the kdump-compressed core QEMU writes.
const guestMemoryCore = "vmcore.kdump"

// verifyKdumpCore checks the kdump-compressed signature QEMU writes.
func verifyKdumpCore(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	b := make([]byte, 8)
	if _, err = io.ReadFull(f, b); err != nil || (string(b) != "KDUMP   " && !strings.HasPrefix(string(b), "\x7fELF")) {
		return fmt.Errorf("%s is not a kdump or ELF core", path)
	}
	return nil
}

// verifyLinuxCore requires a kdump or ELF vmcore copied from the guest.
func verifyLinuxCore(dir string) error {
	core, err := linuxCore(dir)
	if err != nil {
		return err
	}
	s, err := os.Lstat(core)
	if err != nil || !s.Mode().IsRegular() || s.Size() == 0 {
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
	entries, err := os.ReadDir(filepath.Join(dir, "kdump"))
	if err != nil {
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
func replaceFile(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".report-*.tmp")
	if err != nil {
		return err
	}
	defer func() { _ = f.Close(); _ = os.Remove(f.Name()) }()
	if err = f.Chmod(0640); err != nil {
		return err
	}
	if _, err = f.Write(data); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
func firstMatching(dir, prefix string) (string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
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
		p, err := firstMatching(dir, prefix)
		if err != nil {
			return err
		}
		s, err := os.Lstat(p)
		if err != nil || !s.Mode().IsRegular() || s.Size() == 0 {
			return fmt.Errorf("%s is missing, empty, or not regular", p)
		}
	}
	return nil
}

// latestRun is the newest run directory of the VM name, collected at or
// after since, the VM's creation. Runs are named by VM and collection time,
// so a destroyed VM's runs keep its name; since keeps a new VM of that name
// from analyzing them.
func latestRun(root, name string, since uint64) (string, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return "", err
	}
	// Exact VM names and canonical numbers keep other VMs' artifacts out.
	// Order optional fixed-width retry suffixes within the same timestamp.
	latest, earlier := "", false
	var foundStamp, foundAttempt uint64
	for _, item := range entries {
		suffix, ok := strings.CutPrefix(item.Name(), name+"-")
		if !ok || !item.IsDir() {
			continue
		}
		stamp, retry, hasRetry := strings.Cut(suffix, "-")
		collected, err := strconv.ParseUint(stamp, 10, 64)
		if err != nil || strconv.FormatUint(collected, 10) != stamp {
			continue
		}
		var attempt uint64
		if hasRetry {
			attempt, err = strconv.ParseUint(retry, 10, 64)
			if err != nil || attempt == 0 || fmt.Sprintf("%06d", attempt) != retry || len(retry) != 6 {
				continue
			}
		}
		if collected < since {
			earlier = true
			continue
		}
		if latest == "" || collected > foundStamp || (collected == foundStamp && attempt > foundAttempt) {
			latest, foundStamp, foundAttempt = item.Name(), collected, attempt
		}
	}
	if latest == "" && earlier {
		return "", fmt.Errorf("no collected run for VM %s since it was created; the earlier runs under its name are from a VM it replaced", name)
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
	var module model.AnalysisModule
	debug := requireDebug
	if !requireDebug {
		if s, err := os.Lstat(path + ".debug"); err == nil || !os.IsNotExist(err) {
			debug = true
			if err == nil && !s.Mode().IsRegular() {
				return module, fmt.Errorf("analysis module must be regular: %s.debug", path)
			}
		}
	}
	paths := []string{path}
	if debug {
		paths = append(paths, path+".debug")
	}
	// Reject symlinked modules, including the debug sibling, before resolving imports.
	for _, p := range paths {
		s, err := os.Lstat(p)
		if err != nil {
			return module, err
		}
		if !s.Mode().IsRegular() {
			return module, fmt.Errorf("analysis module must be regular: %s", p)
		}
	}
	root, rel, source, err := c.openImport(path)
	if err != nil {
		return module, err
	}
	defer func() { _ = root.Close() }()
	if filepath.Ext(source) != ".ko" || !artifactName.MatchString(filepath.Base(source)) {
		return module, fmt.Errorf("unsafe analysis module name")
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
		f, err := openRegular(root, name)
		if err != nil {
			return module, err
		}
		files = append(files, f)
		h := sha256.New()
		if _, err = io.Copy(h, f); err != nil {
			return module, err
		}
		if _, err = f.Seek(0, io.SeekStart); err != nil {
			return module, err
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
	module = model.AnalysisModule{
		Source:       source,
		Module:       filepath.Join(dest, filepath.Base(source)),
		ModuleSHA256: mh,
	}
	targets := []string{module.Module}
	if debug {
		module.DebugSource, module.Debug, module.DebugSHA256 = source+".debug", filepath.Join(dest, filepath.Base(source)+".debug"), dh
		targets = append(targets, module.Debug)
	}
	for i, to := range targets {
		got, _, err := copyFrom(files[i], to)
		if err != nil {
			return module, err
		}
		if got != hashes[i] {
			return module, fmt.Errorf("analysis module changed during snapshot")
		}
	}
	return module, nil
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
	for _, file := range files {
		name := path.Base(file.rel)
		if file.role != model.RoleExtra || explicit[name] || !artifactName.MatchString(name) {
			continue
		}
		dbg, hasDebug := debug[name]
		if !linux && !hasDebug {
			continue
		}
		dest := filepath.Join(dir, "modules", "extra")
		if err := os.MkdirAll(dest, 0750); err != nil {
			return nil, err
		}
		m := model.AnalysisModule{
			Source:       file.rel,
			Module:       filepath.Join(dest, name),
			ModuleSHA256: path.Base(file.abs),
		}
		if err := copyFile(file.abs, m.Module); err != nil && !os.IsExist(err) {
			return nil, err
		}
		if hasDebug {
			m.DebugSource, m.Debug, m.DebugSHA256 = dbg.rel, m.Module+".debug", path.Base(dbg.abs)
			if err := copyFile(dbg.abs, m.Debug); err != nil && !os.IsExist(err) {
				return nil, err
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
	if err := os.RemoveAll(base); err != nil {
		return "", err
	}
	prefix := "lib/modules/" + release + "/"
	tree := filepath.Join(base, "lib", "modules", release)
	found := false
	for _, file := range files {
		rel, ok := strings.CutPrefix(file.rel, prefix)
		if !ok {
			continue
		}
		dest := filepath.Join(tree, filepath.FromSlash(rel))
		if !withinPath(tree, dest) {
			return "", fmt.Errorf("unsafe module path %s", file.rel)
		}
		if err := os.MkdirAll(filepath.Dir(dest), 0700); err != nil {
			return "", err
		}
		if err := os.Symlink(file.abs, dest); err != nil {
			return "", err
		}
		found = true
	}
	if !found {
		return "", nil
	}
	return tree, nil
}

// bootedKernel is the kernel vm last started with, which a dump came from.
func (c *Controller) bootedKernel(vm model.VM) (model.Kernel, error) {
	if vm.Booted == nil {
		return c.kernelFor(vm)
	}
	var kern model.Kernel
	var err error
	if owner, n, ok := strings.Cut(vm.Booted.Kernel, "#"); ok {
		g, parseErr := strconv.ParseUint(n, 10, 32)
		if parseErr != nil || owner != vm.Name {
			return kern, fmt.Errorf("invalid boot record %q", vm.Booted.Kernel)
		}
		kern, err = c.generation(vm.Name, uint32(g))
	} else {
		kern, err = c.namedKernel(vm.Booted.Kernel)
	}
	if err != nil {
		return kern, fmt.Errorf("the kernel VM %s booted, %s: %w", vm.Name, vm.Booted.Kernel, err)
	}
	if kern.ManifestSHA256 != vm.Booted.Manifest {
		return kern, fmt.Errorf("kernel %s has changed since VM %s booted it", kern.Name, vm.Name)
	}
	return kern, nil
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
	script := "set scroll off\nsys\nbt\n"
	if moduleTree != "" {
		if unsafeScriptPath(moduleTree) {
			return "", fmt.Errorf("unsafe crash module path")
		}
		script += "mod -S " + moduleTree + "\n"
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
		script += "mod -s " + name + " " + p + "\n"
	}
	return script + "bt\nlog\nps\nbt -a\nexit\n", nil
}

func (c *Controller) analyze(name string, paths []string) (string, error) {
	vm, err := c.load(name)
	if err != nil {
		return "", err
	}
	dir, err := latestRun(c.Config.ArtifactRoot, name, vm.CreatedAt)
	if err != nil {
		return "", err
	}
	var collection collectionRecord
	if err = store.Read(filepath.Join(dir, "collection.json"), &collection); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", fmt.Errorf("the latest run of %s has not been collected; run collect first", name)
		}
		return "", err
	}
	if !collection.Verified || !collection.ClearOK || !collection.SavecoreOK {
		return "", fmt.Errorf("collection was not completed")
	}
	kern, err := runKernel(dir)
	if err != nil {
		return "", err
	}
	files, err := c.verifiedKernel(kern)
	if err != nil {
		return "", err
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
		core, err = linuxCore(dir)
	} else {
		core, err = firstMatching(dir, "vmcore.")
	}
	if err != nil {
		return "", err
	}
	modules := []model.AnalysisModule{}
	explicit := map[string]bool{}
	for _, p := range paths {
		m, err := c.snapshotModule(dir, p, !linux)
		if err != nil {
			return "", err
		}
		modules = append(modules, m)
		explicit[filepath.Base(p)] = true
	}
	extras, err := c.extraModules(dir, files, explicit, linux)
	if err != nil {
		return "", err
	}
	modules = append(modules, extras...)
	var commands string
	var args []string
	if linux {
		tree := ""
		if kern.Release != "" && len(paths) == 0 {
			if tree, err = c.moduleTree(name, kern.Release, files); err != nil {
				return "", err
			}
			defer func() { _ = os.RemoveAll(filepath.Join(c.runtime(name), "analysis")) }()
		}
		commands, err = crashCommands(modules, tree)
		args = []string{"-s", kernel, core}
	} else {
		commands, err = kgdbCommands(modules)
		args = []string{"-q", kernel, core}
	}
	if err != nil {
		return "", err
	}
	out, err := c.Runner.Run(c.ctx, analyzer, args, []byte(commands))
	if err != nil {
		return "", err
	}
	text := append(out.Stdout, out.Stderr...)
	reportPath := filepath.Join(dir, report)
	if err = replaceFile(reportPath, text); err != nil {
		return "", err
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
	}{model.NewRecord(), vm.Name, kern.GuestOS(), filepath.Base(analyzer), kernel, core, reportPath, conclusive, modules, c.now()}
	if err = store.Write(filepath.Join(dir, "analysis.json"), record); err != nil {
		return "", err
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
