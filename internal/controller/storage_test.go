package controller

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"vmlab/internal/config"
	"vmlab/internal/model"

	"vmlab/internal/protocol"
	"vmlab/internal/runner"
	"vmlab/internal/store"
)

func fileController(t *testing.T) (string, *runner.Real, *Controller) {
	t.Helper()
	dir, r, c := testController(t)
	c.Config.StorageBackend = config.StorageFile
	c.Config.DumpSize = "4K"
	seed(t, c, dir)
	return dir, r, c
}

func TestFileStorageLifecycle(t *testing.T) {
	_, r, c := fileController(t)
	vm := createTest(t, c, "file-one", true, true)
	second := createTest(t, c, "file-two", false, true)
	if vm.StorageBackend != config.StorageFile || vm.Dataset != "" || vm.DumpDataset != "" {
		t.Fatal(vm)
	}
	if err := c.checkFile(vm.Disk); err != nil {
		t.Fatal(err)
	}
	if err := c.checkFile(vm.DumpDevice); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(vm.DumpDevice); err != nil || info.Size() != 4096 {
		t.Fatal(info, err)
	}
	if !slices.Contains(bhyveArgs(c, vm), "2,virtio-blk,"+vm.Disk) || !slices.Contains(bhyveArgs(c, vm), "3,virtio-blk,"+vm.DumpDevice) {
		t.Fatal(bhyveArgs(c, vm))
	}
	writeTest(t, vm.Disk, "changed disk")
	original, err := os.ReadFile(c.filePath("templates", "base.raw"))
	if err != nil {
		t.Fatal(err)
	}
	other, err := os.ReadFile(second.Disk)
	if err != nil || !bytes.Equal(original, other) || !bytes.HasPrefix(original, []byte("disk")) {
		t.Fatal("template/VM isolation failed", err)
	}
	if _, err = c.start(vm.Name); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(c.runtime(vm.Name)); err != nil || info.Mode().Perm() != 0750 {
		t.Fatal("runtime is writable by the lab group", err)
	}
	if _, err = c.stop(vm.Name, false); err != nil {
		t.Fatal(err)
	}
	if _, err = c.start(vm.Name); err != nil {
		t.Fatal(err)
	}
	if _, err = c.stop(vm.Name, false); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(vm.Disk); err != nil || string(got) != "changed disk" {
		t.Fatal("disk lost across restart", err)
	}
	if err = c.destroy(vm.Name, false); err != nil {
		t.Fatal(err)
	}
	if exists(filepath.Dir(vm.Disk)) || exists(c.share(vm.Name)) || !exists(second.Disk) {
		t.Fatal("destroy removed wrong resources")
	}
	if err = c.removeTemplate(protocol.Request{Name: "base", Confirm: true}); err != nil {
		t.Fatal(err)
	}
	if !exists(second.Disk) {
		t.Fatal("template removal deleted VM copy")
	}
	for _, cmd := range r.Records() {
		if cmd.Program == zfs {
			t.Fatal("file backend invoked ZFS", cmd)
		}
	}
}

func TestFileStorageRollbackAndConfinement(t *testing.T) {
	t.Run("metadata rollback", func(t *testing.T) {
		_, _, c := fileController(t)
		if err := os.Mkdir(c.path("vms", "broken"), 0700); err != nil {
			t.Fatal(err)
		}
		if _, err := c.create(protocol.Request{
			Name:     "broken",
			Template: "base",
			Kernel:   "debug",
			Share9P:  true,
		}); err == nil {
			t.Fatal("expected state publication failure")
		}
		if exists(c.filePath("vms", "broken")) || exists(c.share("broken")) {
			t.Fatal("failed create leaked storage")
		}
	})
	t.Run("template metadata rollback", func(t *testing.T) {
		dir, _, c := fileController(t)
		if err := os.Mkdir(c.path("templates", "broken"), 0700); err != nil {
			t.Fatal(err)
		}
		// A preexisting metadata entry is refused before any image is copied.
		if _, err := c.importTemplate(protocol.Request{Name: "broken", Source: filepath.Join(dir, "base.raw")}); err == nil {
			t.Fatal("accepted existing state")
		}
		if exists(c.filePath("templates", "broken.raw")) {
			t.Fatal("failed import leaked storage")
		}
	})
	t.Run("symlinks and hard links", func(t *testing.T) {
		dir, _, c := fileController(t)
		vm := createTest(t, c, "case", false, true)
		outside := filepath.Join(dir, "outside.raw")
		writeTest(t, outside, "outside")
		if err := os.Remove(vm.Disk); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, vm.Disk); err != nil {
			t.Fatal(err)
		}
		if err := c.checkFile(vm.Disk); err == nil {
			t.Fatal("accepted image symlink")
		}
		if err := c.destroy(vm.Name, false); err == nil {
			t.Fatal("destroy followed image symlink")
		}
		if err := os.Remove(vm.Disk); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(outside, vm.Disk); err != nil {
			t.Fatal(err)
		}
		if err := c.checkFile(vm.Disk); err == nil {
			t.Fatal("accepted hard-linked image")
		}
		if got, err := os.ReadFile(outside); err != nil || string(got) != "outside" {
			t.Fatal("outside file changed", err)
		}
		linkedRoot := filepath.Join(dir, "linked")
		if err := os.Symlink(c.Config.StorageRoot, linkedRoot); err != nil {
			t.Fatal(err)
		}
		c.Config.StorageRoot = linkedRoot
		if err := c.initFileStorage(); err == nil {
			t.Fatal("accepted storage root symlink")
		}
	})
	t.Run("tampered state and backend switch", func(t *testing.T) {
		_, _, c := fileController(t)
		vm := createTest(t, c, "case", false, true)
		vm.Disk = "/etc/rc.conf"
		if err := c.save(vm); err != nil {
			t.Fatal(err)
		}
		if _, err := c.load(vm.Name); err == nil {
			t.Fatal("accepted outside image")
		}
		vm.Disk = filepath.Join(c.filePath("vms", vm.Name), "disk.raw")
		vm.StorageBackend = ""
		if err := c.save(vm); err != nil {
			t.Fatal(err)
		}
		if _, err := c.load(vm.Name); err == nil {
			t.Fatal("reinterpreted legacy ZFS record as file storage")
		}
	})
}

func TestAllocateImage(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "source")
	dest := filepath.Join(dir, "disk.raw")
	writeTest(t, source, "image")
	if err := allocateTestImage(source, dest, 4096); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(dest)
	if err != nil || len(got) != 4096 || string(got[:5]) != "image" || !bytes.Equal(got[5:], make([]byte, 4091)) {
		t.Fatal("copy or zero padding failed", err)
	}
	if err := allocateTestImage(source, dest, 4096); err == nil {
		t.Fatal("overwrote existing disk")
	}
	for _, tc := range []struct {
		name, source string
		size         int64
	}{{"small", source, 2}, {"directory", dir, 4096}, {"missing", filepath.Join(dir, "absent"), 4096}, {"space", source, math.MaxInt64}} {
		path := filepath.Join(dir, tc.name)
		if err := allocateTestImage(tc.source, path, tc.size); err == nil {
			t.Fatal("accepted", tc.name)
		}
		if exists(path) {
			t.Fatal("published failed image", tc.name)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".image-") {
			t.Fatal("temporary image leaked")
		}
	}
	for _, s := range []string{"0", "18446744073709551615T", "9223372036854775808", "invalid"} {
		if _, err := storageBytes(s); err == nil {
			t.Fatal("accepted size", s)
		}
	}
	if n, err := storageBytes("2G"); err != nil || n != 2<<30 {
		t.Fatal(n, err)
	}
}

// Model md state so tests cover discovery by backing path, unit reuse, mount
// recovery, and savecore ordering without requiring privileged kernel changes.
type imageRunner struct {
	records  []runner.Command
	images   map[string]string
	mounts   map[string]string
	fail     string
	extract  bool
	cleared  bool
	original string
}

func (r *imageRunner) Run(_ context.Context, program string, args []string, _ []byte) (runner.Output, error) {
	r.records = append(r.records, runner.Command{Program: program, Args: append([]string{}, args...)})
	if r.fail != "" && strings.Contains(program+" "+strings.Join(args, " "), r.fail) {
		return runner.Output{}, fmt.Errorf("injected %s failure", r.fail)
	}
	text := ""
	switch program {
	case "/sbin/mount":
		if slices.Equal(args, []string{"-p"}) {
			for device, path := range r.mounts {
				text += device + " " + path + " ufs rw 0 0\n"
			}
		}
	case "/sbin/umount":
		for device, path := range r.mounts {
			if path == args[0] {
				delete(r.mounts, device)
			}
		}
	case mdconfig:
		switch args[0] {
		case "-a":
			if r.images == nil {
				r.images = map[string]string{}
			}
			r.images["md7"] = args[len(args)-1]
			text = "md7\n"
		case "-d":
			if len(r.mounts) > 0 {
				return runner.Output{}, fmt.Errorf("device still mounted")
			}
			delete(r.images, args[2])
		case "-l":
			for unit, path := range r.images {
				text += fmt.Sprintf("%s\tvnode\t4.0K\t%s\t-\n", unit, path)
			}
		}
	case savecore:
		path := r.images[strings.TrimPrefix(args[len(args)-1], "/dev/")]
		if args[0] == "-k" && r.extract {
			saved, err := os.ReadFile(path)
			if err != nil {
				return runner.Output{}, err
			}
			current, err := os.ReadFile(r.original)
			if err != nil {
				return runner.Output{}, err
			}
			if !bytes.Equal(saved, current) || r.cleared {
				return runner.Output{}, fmt.Errorf("backup missing or dump cleared before extraction")
			}
			for name, body := range map[string]string{"vmcore.0": "core", "info.0": "info"} {
				if err := os.WriteFile(filepath.Join(args[1], name), []byte(body), 0600); err != nil {
					return runner.Output{}, err
				}
			}
		}
		if args[0] == "-c" {
			r.cleared = true
			if err := os.WriteFile(path, []byte("cleared"), 0600); err != nil {
				return runner.Output{}, err
			}
		}
	}
	return runner.Output{Stdout: []byte(text)}, nil
}

func TestImageRecovery(t *testing.T) {
	for _, scenario := range []struct {
		name, fail, mount string
		success           bool
	}{{"leftover", "", "owned", true}, {"foreign mount", "", "foreign", false}, {"unmount failure", "umount", "owned", false}, {"detach failure", "-d", "", false}, {"discovery failure", "-l", "", false}} {
		t.Run(scenario.name, func(t *testing.T) {
			_, _, c := fileController(t)
			vm := createTest(t, c, "case", false, true)
			c.Config.DryRun = false
			mountpoint := filepath.Join(c.runtime(vm.Name), "mount")
			r := &imageRunner{
				images: map[string]string{"md7": vm.Disk, "md8": "/some/other/image"},
				mounts: map[string]string{},
				fail:   scenario.fail,
			}
			if scenario.mount == "owned" {
				r.mounts["/dev/md7p2"] = mountpoint
			}
			if scenario.mount == "foreign" {
				r.mounts["/dev/md7p2"] = "/somewhere/else"
			}
			c.Runner = r
			err := c.releaseImage(vm.Disk, mountpoint)
			if (err == nil) != scenario.success {
				t.Fatal(err)
			}
			if r.images["md8"] == "" {
				t.Fatal("detached unrelated device")
			}
			if scenario.success && r.images["md7"] != "" {
				t.Fatal("did not detach owned device")
			}
			if scenario.mount == "foreign" || scenario.fail == "umount" {
				for _, cmd := range r.records {
					if cmd.Program == mdconfig && cmd.Args[0] == "-d" {
						t.Fatal("detached mounted image")
					}
				}
			}
		})
	}
	t.Run("callback cleanup", func(t *testing.T) {
		_, _, c := fileController(t)
		vm := createTest(t, c, "case", false, true)
		c.Config.DryRun = false
		r := &imageRunner{}
		c.Runner = r
		failure := errors.New("preparation failed")
		if err := c.withImage(vm.Disk, "", func(device string) error {
			if device != "/dev/md7" {
				t.Fatal(device)
			}
			return failure
		}); !errors.Is(err, failure) {
			t.Fatal(err)
		}
		if len(r.images) != 0 {
			t.Fatal("callback failure leaked attachment")
		}
	})
}

func TestFileCollectionPreservesEvidence(t *testing.T) {
	for _, scenario := range []struct {
		name, fail       string
		extract, success bool
	}{{"extract", "-k", true, false}, {"verify", "", false, false}, {"clear", "-c", true, false}, {"detach", "-d", true, false}, {"complete", "", true, true}} {
		t.Run(scenario.name, func(t *testing.T) {
			_, _, c := fileController(t)
			vm := createTest(t, c, "case", false, true)
			writeTest(t, vm.DumpDevice, "original crash dump")
			c.Config.DryRun = false
			c.Clock = fakeClock{}
			r := &imageRunner{
				fail:     scenario.fail,
				extract:  scenario.extract,
				original: vm.DumpDevice,
			}
			c.Runner = r
			out, err := c.collect(vm.Name)
			if (err == nil) != scenario.success {
				t.Fatal(out, err)
			}
			output := filepath.Join(c.Config.ArtifactRoot, "case-12345")
			var record collectionRecord
			if err = store.Read(filepath.Join(output, "collection.json"), &record); err != nil {
				t.Fatal(err)
			}
			saved, err := os.ReadFile(record.DumpCopy)
			if err != nil || string(saved) != "original crash dump" {
				t.Fatal("raw evidence changed or lost", err)
			}
			if r.cleared != scenario.success {
				t.Fatal("cleared unverified dump", r.cleared)
			}
			if !scenario.success {
				got, err := os.ReadFile(vm.DumpDevice)
				if err != nil || string(got) != "original crash dump" {
					t.Fatal("original evidence changed", err)
				}
			}
			for _, cmd := range r.records {
				if cmd.Program == zfs {
					t.Fatal("file collection invoked ZFS")
				}
			}
			if scenario.success {
				if len(r.images) != 0 {
					t.Fatal("collection leaked devices")
				}
				if err = c.destroy(vm.Name, false); err != nil {
					t.Fatal(err)
				}
				if !exists(record.DumpCopy) {
					t.Fatal("destroy deleted collected evidence")
				}
			}
		})
	}
}

func TestFileDoctorDoesNotRequireZFS(t *testing.T) {
	_, r, c := fileController(t)
	if err := c.checkFileStorage(); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, check := range c.doctor() {
		if check.Name == "file-storage" {
			found = check.OK
		}
		if check.Name == "zfs-root" || check.Name == "binary:"+zfs {
			t.Fatal("file doctor requires ZFS")
		}
	}
	if !found {
		t.Fatal("file storage check missing or failed")
	}
	for _, cmd := range r.Records() {
		if cmd.Program == zfs {
			t.Fatal("file doctor invoked ZFS")
		}
	}
}

func TestFilePreparationUsesMDPartitionAndDetaches(t *testing.T) {
	_, _, c := fileController(t)
	vm := createTest(t, c, "prepared", false, true)
	c.Config.DryRun = false
	mountpoint := filepath.Join(c.runtime(vm.Name), "mount")
	if err := makeGuestRoot(mountpoint); err != nil {
		t.Fatal(err)
	}
	r := &imageRunner{mounts: map[string]string{}}
	c.Runner = functionRunner(func(ctx context.Context, p string, args []string, input []byte) (runner.Output, error) {
		if p == "/sbin/gpart" {
			if !slices.Equal(args, []string{"show", "-p", "/dev/md7"}) {
				t.Fatal(args)
			}
			return runner.Output{Stdout: []byte("40 100 md7p2 freebsd-ufs\n")}, nil
		}
		if p == "/sbin/mount" && len(args) > 1 && args[0] == "-t" {
			if !slices.Equal(args, []string{"-t", "ufs", "-o", "nosuid,noexec", "/dev/md7p2", mountpoint}) {
				t.Fatal(args)
			}
			r.mounts["/dev/md7p2"] = mountpoint
		}
		return r.Run(ctx, p, args, input)
	})
	if _, err := c.prepareGuest(vm, false); err != nil {
		t.Fatal(err)
	}
	if len(r.images) != 0 || len(r.mounts) != 0 {
		t.Fatal("preparation leaked mount or attachment")
	}
	got, err := os.ReadFile(filepath.Join(mountpoint, "etc/rc.conf"))
	if err != nil || !bytes.Contains(got, []byte("dumpdev=\"/dev/vtbd1\"")) {
		t.Fatal("guest configuration not injected", err)
	}
	got, err = os.ReadFile(filepath.Join(mountpoint, "boot/kernel/kernel"))
	if err != nil || string(got) != "kernel" {
		t.Fatal("guest kernel not installed", err)
	}
}

func TestFileFailedCollectionCanRetryImmediately(t *testing.T) {
	_, _, c := fileController(t)
	vm := createTest(t, c, "retry", false, true)
	writeTest(t, vm.DumpDevice, "crash evidence")
	c.Config.DryRun = false
	c.Clock = fakeClock{}
	r := &imageRunner{extract: false, original: vm.DumpDevice}
	c.Runner = r
	for range 3 {
		if _, err := c.collect(vm.Name); err == nil {
			t.Fatal("accepted missing core")
		}
	}
	r.extract = true
	out, err := c.collect(vm.Name)
	if err != nil {
		t.Fatal(err)
	}
	latest, err := latestRun(c.Config.ArtifactRoot, vm.Name, 0)
	if err != nil || latest != out {
		t.Fatal("analysis would select wrong retry", latest, out, err)
	}
	if out != filepath.Join(c.Config.ArtifactRoot, "retry-12345-000003") {
		t.Fatal("retry did not preserve ordered evidence", out)
	}
	saved, err := os.ReadFile(filepath.Join(c.Config.ArtifactRoot, "retry-12345/raw/dump.raw"))
	if err != nil || string(saved) != "crash evidence" {
		t.Fatal("prior evidence changed", err)
	}
}

func TestLegacyZFSRecordsRemainUsable(t *testing.T) {
	dir, _, c := testController(t)
	seed(t, c, dir)
	var template model.Template
	if err := store.Read(c.path("templates", "base"), &template); err != nil {
		t.Fatal(err)
	}
	template.StorageBackend = ""
	if err := store.Write(c.path("templates", "base"), template); err != nil {
		t.Fatal(err)
	}
	vm := createTest(t, c, "legacy", false, true)
	vm.StorageBackend = ""
	if err := c.save(vm); err != nil {
		t.Fatal(err)
	}
	if _, err := c.load(vm.Name); err != nil {
		t.Fatal(err)
	}
	c.Config.StorageBackend = config.StorageFile
	if _, err := c.load(vm.Name); err == nil {
		t.Fatal("legacy resource changed backend")
	}
}

// Test wrapper for fixtures; production opens imports once through os.Root.
func allocateTestImage(source, dest string, size int64) error {
	var in *os.File
	if source != "" {
		var err error
		in, err = os.Open(source)
		if err != nil {
			return err
		}
		defer func() { _ = in.Close() }()
	}
	return allocateImage(in, dest, size)
}

func TestFileImportCopiesOpenedImageAfterPathReplacement(t *testing.T) {
	dir, _, c := fileController(t)
	path := filepath.Join(dir, "staged.raw")
	writeTest(t, path, "approved image")
	root, rel, source, err := c.openImport(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	in, err := root.Open(rel)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close() }()
	outside := filepath.Join(t.TempDir(), "outside.raw")
	writeTest(t, outside, "outside secret")
	if err = os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(outside, path); err != nil {
		t.Fatal(err)
	}
	template, err := c.importDisk("pinned", source, "4096", in, false)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(template.Disk)
	if err != nil || !bytes.HasPrefix(got, []byte("approved image")) || bytes.Contains(got, []byte("outside secret")) {
		t.Fatal("source path was reopened", err)
	}
}

func TestFileStorageKeepsUnregisteredImages(t *testing.T) {
	for _, kind := range []string{"vm", "template"} {
		t.Run(kind, func(t *testing.T) {
			dir, _, c := fileController(t)
			path := c.filePath("templates", "orphan.raw")
			if kind == "vm" {
				path = filepath.Join(c.filePath("vms", "orphan"), "disk.raw")
			}
			writeTest(t, path, "preexisting data")
			var err error
			if kind == "vm" {
				_, err = c.create(protocol.Request{
					Name:     "orphan",
					Template: "base",
					Kernel:   "debug",
				})
			} else {
				_, err = c.importTemplate(protocol.Request{Name: "orphan", Source: filepath.Join(dir, "base.raw")})
			}
			if err == nil {
				t.Fatal("reused leftover storage")
			}
			got, err := os.ReadFile(path)
			if err != nil || string(got) != "preexisting data" {
				t.Fatal("leftover storage changed", err)
			}
		})
	}
}

func TestLatestRunValidatesAndOrdersRetrySuffixes(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"vm-9-999999", "vm-10", "vm-10-000001", "vm-10-000002", "vm-extra-9999", "vm-999-000000", "vm-999-1", "vm-999-000001-x", "vm-999-1000000", "vm-0999-000001"} {
		if err := os.Mkdir(filepath.Join(root, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "vm-9999-000001")); err != nil {
		t.Fatal(err)
	}
	got, err := latestRun(root, "vm", 0)
	if err != nil || filepath.Base(got) != "vm-10-000002" {
		t.Fatal(got, err)
	}
}

func TestFileGuestRejectsSymlinkMountAndCleansAttachment(t *testing.T) {
	_, _, c := fileController(t)
	vm := createTest(t, c, "mount-link", false, true)
	outside := t.TempDir()
	mountpoint := filepath.Join(c.runtime(vm.Name), "mount")
	if err := os.MkdirAll(filepath.Dir(mountpoint), 0750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, mountpoint); err != nil {
		t.Fatal(err)
	}
	c.Config.DryRun = false
	r := &imageRunner{}
	c.Runner = functionRunner(func(ctx context.Context, p string, args []string, input []byte) (runner.Output, error) {
		if p == "/sbin/gpart" {
			return runner.Output{Stdout: []byte("40 100 md7p2 freebsd-ufs\n")}, nil
		}
		return r.Run(ctx, p, args, input)
	})
	if _, err := c.prepareGuest(vm, false); err == nil {
		t.Fatal("mounted through symlink")
	}
	if len(r.images) != 0 {
		t.Fatal("rejected preparation leaked an md device")
	}
	for _, cmd := range r.records {
		if cmd.Program == "/sbin/mount" && len(cmd.Args) > 1 && cmd.Args[0] == "-t" {
			t.Fatal("mounted before validating mountpoint")
		}
	}
}
