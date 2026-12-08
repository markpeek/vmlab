package controller

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"vmlab/internal/model"
	"vmlab/internal/protocol"
	"vmlab/internal/store"
)

// gptImage builds a disk image whose primary GPT, for the given sector
// size, lists partitions of the given types.
func gptImage(sector int, types ...[]byte) []byte {
	img := make([]byte, 64*sector)
	header := img[sector:]
	copy(header, "EFI PART")
	binary.LittleEndian.PutUint64(header[72:], 2)
	binary.LittleEndian.PutUint32(header[80:], 128)
	binary.LittleEndian.PutUint32(header[84:], 128)
	for i, t := range types {
		copy(img[2*sector+i*128:], t)
	}
	return img
}

var efiType = gptType(0xc12a7328, 0xf81f, 0x11d2, [8]byte{0xba, 0x4b, 0x00, 0xa0, 0xc9, 0x3e, 0xc9, 0x3b})

func TestImageRootFS(t *testing.T) {
	for _, tc := range []struct {
		name string
		img  []byte
		want string
	}{
		{"ufs", gptImage(512, efiType, freebsdUFSType), model.RootUFS},
		{"zfs", gptImage(512, efiType, freebsdZFSType), model.RootZFS},
		{"zfs 4k sectors", gptImage(4096, efiType, freebsdZFSType), model.RootZFS},
		{"ufs beside zfs", gptImage(512, freebsdZFSType, freebsdUFSType), model.RootUFS},
		{"neither", gptImage(512, efiType), ""},
		{"no GPT", make([]byte, 64*512), ""},
		{"too small", []byte("EFI PART"), ""},
	} {
		got, err := imageRootFS(bytes.NewReader(tc.img), int64(len(tc.img)))
		if err != nil || got != tc.want {
			t.Errorf("%s: %q, %v; want %q", tc.name, got, err, tc.want)
		}
	}
	// A header claiming more entries, or a table past the end, is ignored.
	for _, corrupt := range []func([]byte){
		func(b []byte) { binary.LittleEndian.PutUint32(b[512+80:], maxGPTEntries+1) },
		func(b []byte) { binary.LittleEndian.PutUint64(b[512+72:], 1<<40) },
		func(b []byte) { binary.LittleEndian.PutUint32(b[512+84:], 100) },
	} {
		img := gptImage(512, freebsdZFSType)
		corrupt(img)
		if got, err := imageRootFS(bytes.NewReader(img), int64(len(img))); err != nil || got != "" {
			t.Errorf("corrupt header: %q, %v", got, err)
		}
	}
}

func FuzzImageRootFS(f *testing.F) {
	f.Add(gptImage(512, freebsdZFSType))
	f.Add(gptImage(4096, freebsdUFSType))
	f.Fuzz(func(t *testing.T, b []byte) {
		got, err := imageRootFS(bytes.NewReader(b), int64(len(b)))
		if err != nil || !slices.Contains([]string{"", model.RootUFS, model.RootZFS}, got) {
			t.Fatal(got, err)
		}
	})
}

// seedZFS adds a ZFS-root template "zbase" and a kernel "zdebug" whose
// files include zfs.ko.
func seedZFS(t *testing.T, c *Controller, dir string) {
	t.Helper()
	seed(t, c, dir)
	if err := os.WriteFile(filepath.Join(dir, "zfs.raw"), gptImage(512, efiType, freebsdZFSType), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := c.importTemplate(protocol.Request{Name: "zbase", Source: filepath.Join(dir, "zfs.raw")}); err != nil {
		t.Fatal(err)
	}
	writeTest(t, filepath.Join(dir, "zsymbols/kernel"), "kernel")
	writeTest(t, filepath.Join(dir, "zsymbols/kernel.debug"), "debug")
	writeTest(t, filepath.Join(dir, "zsymbols/zfs.ko"), "zfs")
	// A build tree's module keeps its build path.
	if ok, err := c.kernelHasZFS(model.Kernel{
		Name:  "build",
		Files: []model.KernelFile{{Path: "modules/usr/src/sys/modules/zfs/zfs.ko"}},
	}); !ok || err != nil {
		t.Fatal("zfs.ko under its build path not found:", err)
	}
	if _, err := c.registerKernel(protocol.Request{
		Name:   "zdebug",
		Source: filepath.Join(dir, "zsymbols"),
		Kind:   model.KernelKindBundle,
	}); err != nil {
		t.Fatal(err)
	}
}

func TestZFSRootTemplatesUseSeed(t *testing.T) {
	dir, r, c := testController(t)
	seedZFS(t, c, dir)
	var zbase model.Template
	if err := readTemplate(c, "zbase", &zbase); err != nil || zbase.RootFS != model.RootZFS {
		t.Fatal(zbase.RootFS, err)
	}
	if !strings.Contains(commandLines(r.Records()), "zfs create -V 1048576 -o volmode=dev tank/vmlab/templates/zbase\n") {
		t.Fatal("ZFS-root template volume is tasted by the host:\n", commandLines(r.Records()))
	}
	create := func(name, template, kernel, provisioning string) (model.VM, protocol.Response) {
		req := request(protocol.VMCreate, name)
		req.Template, req.Kernel, req.Disposable, req.Provisioning = template, kernel, true, provisioning
		response := c.Handle(context.Background(), req)
		var vm model.VM
		if response.OK {
			vm, _ = c.load(name)
		}
		return vm, response
	}
	for _, bad := range []struct{ template, kernel, provisioning, want string }{
		{"zbase", "zdebug", model.ProvisionMount, "has a ZFS root, which the host can't mount"},
		// The test kernel isn't ELF; TestBuiltInZFSIsFound reads real ones.
		{"zbase", "debug", "", "kernel debug: reading its symbols"},
		{"base", "debug", "copy", "provisioning must be mount or seed"},
	} {
		if _, got := create("bad", bad.template, bad.kernel, bad.provisioning); got.OK || !strings.Contains(got.Message, bad.want) {
			t.Errorf("%+v: %q", bad, got.Message)
		}
	}
	vm, got := create("zfs-1", "zbase", "zdebug", "")
	if !got.OK || vm.Provisioning() != model.ProvisionSeed {
		t.Fatal(vm.Provisioning(), got.Message)
	}
	if !strings.Contains(commandLines(r.Records()), "zfs clone -o volmode=dev tank/vmlab/templates/zbase@ready tank/vmlab/vms/zfs-1/disk\n") {
		t.Fatal("seed VM's disk is tasted by the host")
	}
	// Switching to a kernel without ZFS is refused too (the test kernel
	// isn't ELF, so its symbols can't be read).
	switched := request(protocol.VMSetKernel, "zfs-1")
	switched.Kernel = "debug"
	if got := c.Handle(context.Background(), switched); got.OK || !strings.Contains(got.Message, "kernel debug") {
		t.Fatalf("set-kernel: %v %q", got.OK, got.Message)
	}
	// A UFS template can choose seed; mount stays the default there.
	if vm, got = create("ufs-seed", "base", "debug", model.ProvisionSeed); !got.OK || vm.Provisioning() != model.ProvisionSeed {
		t.Fatal(vm.Provisioning(), got.Message)
	}
	if vm, got = create("ufs-mount", "base", "debug", ""); !got.OK || vm.Provisioning() != model.ProvisionMount {
		t.Fatal(vm.Provisioning(), got.Message)
	}
	if strings.Contains(commandLines(r.Records()), "volmode=dev tank/vmlab/templates/base@ready tank/vmlab/vms/ufs-mount/disk") {
		t.Fatal("a mount VM's disk must stay visible to GEOM")
	}
}

// TestBuiltInZFSIsFound reads a real FreeBSD module's symbols: zfs.ko has
// the zfs module's metadata symbol, as a kernel built with options ZFS does.
func TestBuiltInZFSIsFound(t *testing.T) {
	_, _, c := testController(t)
	for path, want := range map[string]bool{"/boot/kernel/zfs.ko": true, "/boot/kernel/if_bridge.ko": false} {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Skip("needs FreeBSD's ", path)
		}
		sum := c.storeTestBlob(t, b)
		ok, err := c.kernelHasZFS(model.Kernel{
			Name:  "k",
			Files: []model.KernelFile{{Path: "kernel", SHA256: sum}},
		})
		if err != nil || ok != want {
			t.Errorf("%s: %v, %v; want %v", path, ok, err, want)
		}
	}
}

func readTemplate(c *Controller, name string, tmpl *model.Template) error {
	return store.Read(c.path("templates", name), tmpl)
}

// storeTestBlob puts b in the kernel store and returns its hash.
func (c *Controller) storeTestBlob(t *testing.T, b []byte) string {
	t.Helper()
	sum := fmt.Sprintf("%x", sha256.Sum256(b))
	writeTest(t, c.blob(sum), string(b))
	return sum
}
