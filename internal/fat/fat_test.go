package fat

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func testFiles(t *testing.T) []File {
	t.Helper()
	big := filepath.Join(t.TempDir(), "big.ko")
	if err := os.WriteFile(big, bytes.Repeat([]byte("module-bytes"), 100000), 0600); err != nil {
		t.Fatal(err)
	}
	return []File{
		{Path: "meta-data", Data: []byte("instance-id: case-1\n")},
		{Path: "user-data", Data: []byte("#cloud-config\n")},
		{Path: "network-config", Data: []byte("version: 2\n")},
		{Path: "README", Data: []byte("x")},
		{Path: "empty", Data: nil},
		{Path: "lib/modules/6.12.0-vmlab/kernel/drivers/misc/panic_open.ko", Source: big},
		{Path: "lib/modules/6.12.0-vmlab/modules.dep", Data: []byte("kernel/drivers/misc/panic_open.ko:\n")},
	}
}

func TestDeterministicAndValidated(t *testing.T) {
	dir := t.TempDir()
	firstPath, secondPath := filepath.Join(dir, "a.img"), filepath.Join(dir, "b.img")
	for _, p := range []string{firstPath, secondPath} {
		if err := Write(p, "CIDATA", testFiles(t)); err != nil {
			t.Fatal(err)
		}
	}
	first, _ := os.ReadFile(firstPath)
	second, _ := os.ReadFile(secondPath)
	if !bytes.Equal(first, second) {
		t.Fatal("images differ")
	}
	if first[510] != 0x55 || first[511] != 0xAA || string(first[82:90]) != "FAT32   " || string(first[71:82]) != "CIDATA     " {
		t.Fatal("bad boot sector")
	}
	if err := Write(firstPath, "CIDATA", nil); err == nil {
		t.Fatal("replaced an existing image")
	}
	for _, bad := range []File{{Path: "../escape", Data: []byte{}}, {Path: "/abs", Data: []byte{}}, {Path: "a/../b", Data: []byte{}}, {Path: "bad:name", Data: []byte{}}} {
		if err := Write(filepath.Join(dir, "bad.img"), "CIDATA", []File{bad}); err == nil {
			t.Fatal("accepted", bad.Path)
		}
	}
	if err := Write(filepath.Join(dir, "dup.img"), "CIDATA", []File{{Path: "x", Data: []byte{}}, {Path: "X", Data: []byte{}}}); err == nil {
		t.Fatal("accepted case-insensitive duplicate")
	}
	if err := Write(filepath.Join(dir, "label.img"), "cidata", nil); err == nil {
		t.Fatal("accepted lowercase label")
	}
}

// TestReadableByMtools checks the image with an independent FAT implementation.
func TestReadableByMtools(t *testing.T) {
	for _, tool := range []string{"mdir", "mtype", "minfo"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip("mtools not installed")
		}
	}
	img := filepath.Join(t.TempDir(), "seed.img")
	files := testFiles(t)
	if err := Write(img, "CIDATA", files); err != nil {
		t.Fatal(err)
	}
	env := append(os.Environ(), "MTOOLS_SKIP_CHECK=0", "MTOOLSRC=/dev/null")
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command(args[0], args[1:]...)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	info := run("minfo", "-i", img, "::")
	if !strings.Contains(info, "FAT32") && !strings.Contains(info, "fat bits=32") {
		t.Log(info)
	}
	listing := run("mdir", "-i", img, "-/", "-b", "::")
	for _, f := range files {
		if !strings.Contains(listing, "::/"+f.Path) {
			t.Fatalf("missing %s in\n%s", f.Path, listing)
		}
	}
	for _, f := range files {
		got := run("mtype", "-i", img, "::/"+f.Path)
		want := string(f.Data)
		if f.Source != "" {
			b, _ := os.ReadFile(f.Source)
			want = string(b)
		}
		if got != want {
			t.Fatalf("%s: got %d bytes, want %d", f.Path, len(got), len(want))
		}
	}
	if label := run("mlabel", "-i", img, "-s", "::"); !strings.Contains(label, "CIDATA") {
		t.Fatal(label)
	}
}
