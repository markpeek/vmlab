package controller

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"vmlab/internal/config"
	"vmlab/internal/model"
	"vmlab/internal/protocol"
	"vmlab/internal/store"
)

// run is a collected run directory under artifact_root.
type run struct {
	info protocol.Run
	// snapshot is the dump snapshot collection took, if any.
	snapshot string
	// kern is the run's kernel; ok is false when it has none or can't be
	// read.
	kern model.Kernel
	ok   bool
}

// scanRuns reads every run directory under artifact_root: a directory
// whose name is NAME-COLLECTEDAT[-NNNNNN] and that holds collection.json or
// vm.json. Anything else there, such as an administrator's archive, is
// not a run.
func (c *Controller) scanRuns() ([]run, error) {
	entries, err := os.ReadDir(c.Config.ArtifactRoot)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	records, err := os.ReadDir(c.stateDir("vms"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	// created is when each VM was made. A record that can't be read counts
	// as made at 0, so its runs stay current: one bad record must neither
	// fail run list nor let run remove --orphaned take a live VM's runs.
	created := map[string]uint64{}
	for _, record := range records {
		name, ok := strings.CutSuffix(record.Name(), ".json")
		if !ok {
			continue
		}
		var vm model.VM
		if store.Read(filepath.Join(c.stateDir("vms"), record.Name()), &vm) != nil {
			vm.CreatedAt = 0
		}
		created[name] = vm.CreatedAt
	}
	var runs []run
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		dir := filepath.Join(c.Config.ArtifactRoot, entry.Name())
		if !plainFile(filepath.Join(dir, "collection.json")) && !plainFile(filepath.Join(dir, "vm.json")) {
			continue
		}
		name, collected, ok := parseRunName(entry.Name())
		if !ok {
			continue
		}
		found := run{info: protocol.Run{
			Name:        entry.Name(),
			VM:          name,
			CollectedAt: collected,
		}}
		var vm model.VM
		if store.Read(filepath.Join(dir, "vm.json"), &vm) == nil {
			if vm.Owner != nil {
				found.info.Owner = vm.Owner.User
			}
			found.info.Kernel = kernelOf(vm)
		}
		var collection collectionRecord
		if store.Read(filepath.Join(dir, "collection.json"), &collection) == nil {
			found.info.Method = collection.Method
			found.info.Dump = collection.SavecoreOK && collection.Verified
			found.snapshot = collection.DumpSnapshot
		}
		var analysis struct {
			model.Record
			Conclusive bool `json:"conclusive"`
		}
		if store.Read(filepath.Join(dir, "analysis.json"), &analysis) == nil {
			found.info.Analysis = protocol.AnalysisInconclusive
			if analysis.Conclusive {
				found.info.Analysis = protocol.AnalysisConclusive
			}
		}
		found.kern, err = runKernel(dir)
		found.ok = err == nil
		found.info.Bytes = treeBytes(dir)
		switch since, exists := created[name]; {
		case !exists:
			found.info.State = protocol.RunOrphaned
		case collected < since:
			found.info.State = protocol.RunReplaced
		default:
			found.info.State = protocol.RunCurrent
		}
		runs = append(runs, found)
	}
	// Newest first.
	slices.SortFunc(runs, func(a, b run) int {
		if order := cmp.Compare(b.info.CollectedAt, a.info.CollectedAt); order != 0 {
			return order
		}
		return strings.Compare(b.info.Name, a.info.Name)
	})
	return runs, nil
}

// parseRunName splits a run directory name, NAME-COLLECTEDAT with an
// optional six-digit retry suffix, into the VM name and collection time.
func parseRunName(dir string) (string, uint64, bool) {
	rest := dir
	if i := strings.LastIndexByte(rest, '-'); i > 0 && len(rest)-i-1 == 6 {
		if retry, err := strconv.ParseUint(rest[i+1:], 10, 64); err == nil && retry > 0 {
			if j := strings.LastIndexByte(rest[:i], '-'); j > 0 {
				if _, err := strconv.ParseUint(rest[j+1:i], 10, 64); err == nil {
					rest = rest[:i]
				}
			}
		}
	}
	i := strings.LastIndexByte(rest, '-')
	if i <= 0 {
		return "", 0, false
	}
	stamp := rest[i+1:]
	collected, err := strconv.ParseUint(stamp, 10, 64)
	if err != nil || strconv.FormatUint(collected, 10) != stamp || config.Name(rest[:i]) != nil {
		return "", 0, false
	}
	return rest[:i], collected, true
}

// kernelOf names the kernel a VM record boots, as vm list shows it.
func kernelOf(vm model.VM) string {
	if vm.Build != nil {
		return fmt.Sprintf("%s#%d", vm.Name, vm.Generation)
	}
	return vm.Kernel
}

// plainFile reports a regular file that isn't reached through a symbolic
// link, so a link can't make a directory look like a run.
func plainFile(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular()
}

// treeBytes is the space the regular files under dir use on disk, not
// following symbolic links: allocated blocks, so a compressed or sparse
// vmcore counts what removing it frees, as du reports.
func treeBytes(dir string) uint64 {
	var total uint64
	_ = filepath.WalkDir(dir, func(_ string, entry fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if entry.Type().IsRegular() {
			if info, err := entry.Info(); err == nil {
				total += allocatedBytes(info)
			}
		}
		return nil
	})
	return total
}

// allocatedBytes is the disk space a file uses, from its 512-byte block
// count, or its length where the system doesn't report blocks.
func allocatedBytes(info fs.FileInfo) uint64 {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return uint64(st.Blocks) * 512
	}
	return uint64(info.Size())
}

// parseAge reads an --older-than duration: Go's, such as 12h, or whole days
// such as 30d.
func parseAge(s string) (time.Duration, error) {
	if days, ok := strings.CutSuffix(s, "d"); ok {
		n, err := strconv.ParseUint(days, 10, 16)
		if err != nil || n == 0 {
			return 0, fmt.Errorf("invalid age %q: use days such as 30d, or hours such as 12h", s)
		}
		return time.Duration(n) * 24 * time.Hour, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("invalid age %q: use days such as 30d, or hours such as 12h", s)
	}
	return d, nil
}

// selectRuns picks the runs a request names, or those its filters match;
// with neither, every run when all is allowed.
func (c *Controller) selectRuns(r protocol.Request, everyByDefault bool) (selected, others []run, err error) {
	filtered := r.Name != "" || r.Orphaned || r.OlderThan != ""
	switch {
	case len(r.Runs) > 0 && (filtered || r.All):
		return nil, nil, fmt.Errorf("name runs or give filters, not both")
	case r.All && filtered:
		return nil, nil, fmt.Errorf("--all can't be combined with filters")
	case len(r.Runs) == 0 && !filtered && !r.All && !everyByDefault:
		return nil, nil, fmt.Errorf("name the runs to remove, or select them with --vm, --orphaned, --older-than or --all")
	}
	if r.Name != "" {
		if err = config.Name(r.Name); err != nil {
			return nil, nil, err
		}
	}
	var cutoff uint64
	if r.OlderThan != "" {
		age, err := parseAge(r.OlderThan)
		if err != nil {
			return nil, nil, err
		}
		cutoff = uint64(max(0, c.Clock.Now().Add(-age).Unix()))
	}
	runs, err := c.scanRuns()
	if err != nil {
		return nil, nil, err
	}
	named := map[string]bool{}
	for _, name := range r.Runs {
		if !slices.ContainsFunc(runs, func(found run) bool { return found.info.Name == name }) {
			return nil, nil, fmt.Errorf("no run named %s; run list shows them", name)
		}
		named[name] = true
	}
	for _, found := range runs {
		match := named[found.info.Name]
		if len(r.Runs) == 0 {
			match = (r.Name == "" || found.info.VM == r.Name) &&
				(!r.Orphaned || found.info.State != protocol.RunCurrent) &&
				(r.OlderThan == "" || found.info.CollectedAt < cutoff)
		}
		if match {
			selected = append(selected, found)
		} else {
			others = append(others, found)
		}
	}
	return selected, others, nil
}

// summarize totals the selected runs, and the kernel-store bytes no kernel,
// generation or other run shares with them.
func (c *Controller) summarize(selected, others []run) (protocol.Runs, error) {
	out := protocol.Runs{Runs: []protocol.Run{}}
	for _, found := range selected {
		out.Runs = append(out.Runs, found.info)
		out.Bytes += found.info.Bytes
	}
	all, err := c.allManifests()
	if err != nil {
		// A run that can't be read keeps every stored file; nothing
		// would be freed until it is removed.
		return out, nil
	}
	live := map[string]bool{}
	for _, list := range [][]model.Kernel{all.named, all.generations} {
		for _, kern := range list {
			for _, file := range kern.Files {
				live[file.SHA256] = true
			}
		}
	}
	for _, found := range others {
		for _, file := range found.kern.Files {
			live[file.SHA256] = true
		}
	}
	counted := map[string]bool{}
	for _, found := range selected {
		for _, file := range found.kern.Files {
			if !live[file.SHA256] && !counted[file.SHA256] {
				counted[file.SHA256] = true
				out.StoreBytes += file.Bytes
			}
		}
	}
	return out, nil
}

// listRuns reports the runs a request selects; with no selection, all.
func (c *Controller) listRuns(r protocol.Request) (protocol.Runs, error) {
	selected, others, err := c.selectRuns(r, true)
	if err != nil {
		return protocol.Runs{}, err
	}
	return c.summarize(selected, others)
}

// removeRuns deletes the selected run directories, with their dump
// snapshots, and then the kernel-store files nothing else lists.
func (c *Controller) removeRuns(r protocol.Request) (protocol.Runs, error) {
	selected, others, err := c.selectRuns(r, false)
	if err != nil {
		return protocol.Runs{}, err
	}
	if !r.Confirm {
		return protocol.Runs{}, needsConfirm("run removal requires --confirm")
	}
	out, err := c.summarize(selected, others)
	if err != nil {
		return out, err
	}
	root, err := os.OpenRoot(c.Config.ArtifactRoot)
	if err != nil {
		return out, err
	}
	defer func() { _ = root.Close() }()
	for i, found := range selected {
		if err = c.removeDumpSnapshot(found); err == nil {
			err = root.RemoveAll(found.info.Name)
		}
		if err != nil {
			out.Runs, out.StoreBytes = out.Runs[:i], 0
			return out, fmt.Errorf("removing run %s: %w", found.info.Name, err)
		}
	}
	if err = syncDirectory(c.Config.ArtifactRoot); err != nil {
		return out, err
	}
	return out, c.collectGarbage()
}

// removeDumpSnapshot destroys the dump snapshot a run's collection took,
// while its VM's dataset still has it. Only a snapshot of that VM's dump
// volume, named as collection names them, is destroyed.
func (c *Controller) removeDumpSnapshot(found run) error {
	if found.snapshot == "" || c.Config.StorageBackend == config.StorageFile {
		return nil
	}
	dump := c.Config.VMDataset(found.info.VM) + "/dump"
	tail, ok := strings.CutPrefix(found.snapshot, dump+"@collect-")
	if !ok || tail == "" || strings.ContainsAny(tail, "/@ ") {
		return fmt.Errorf("unexpected dump snapshot %q", found.snapshot)
	}
	if _, err := c.run(zfs, "list", "-H", "-o", "name", "-t", "snapshot", found.snapshot); err != nil {
		// Gone with its VM, or never taken.
		return nil
	}
	_, err := c.run(zfs, "destroy", found.snapshot)
	return err
}

// artifactsCheck reports the collected runs and their size for doctor.
func (c *Controller) artifactsCheck() protocol.DoctorCheck {
	runs, err := c.scanRuns()
	if err != nil {
		return protocol.DoctorCheck{
			Name:   "artifacts",
			OK:     false,
			Detail: err.Error(),
		}
	}
	var total uint64
	leftover := 0
	for _, found := range runs {
		total += found.info.Bytes
		if found.info.State != protocol.RunCurrent {
			leftover++
		}
	}
	return protocol.DoctorCheck{
		Name:   "artifacts",
		OK:     true,
		Detail: fmt.Sprintf("%d runs, %.1f GiB in %s; %d of destroyed or replaced VMs (run list --orphaned)", len(runs), float64(total)/(1<<30), c.Config.ArtifactRoot, leftover),
	}
}
