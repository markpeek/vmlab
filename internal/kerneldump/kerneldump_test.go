package kerneldump

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func header(t testing.TB, length, extent uint64, block uint32) []byte {
	t.Helper()
	b := make([]byte, HeaderSize)
	copy(b, MagicDump)
	copy(b[offArch:], "amd64")
	be := binary.BigEndian
	be.PutUint32(b[offVersion:], Version)
	be.PutUint32(b[offArchVer:], 2)
	be.PutUint64(b[offLength:], length)
	be.PutUint64(b[offExtent:], extent)
	be.PutUint64(b[offTime:], 1700000000)
	be.PutUint32(b[offBlockSize:], block)
	copy(b[offHostname:], "case")
	copy(b[offVersionStr:], "FreeBSD 15.0-CURRENT\n")
	copy(b[offPanic:], "page fault while in kernel mode")
	be.PutUint32(b[offParity:], Parity(b))
	return b
}

// device builds a dump disk: free space, leader, data, unused, trailer.
func device(t testing.TB, size int64, data []byte, block uint32) string {
	t.Helper()
	img := make([]byte, size)
	h := header(t, uint64(len(data)), uint64(len(data)), block)
	trailer := size - int64(block)
	start := trailer - int64(len(data)) - int64(block)
	copy(img[start:], h)
	copy(img[start+int64(block):], data)
	copy(img[trailer:], h)
	p := filepath.Join(t.TempDir(), "dump.raw")
	if err := os.WriteFile(p, img, 0600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestExtractVerifyAndClear(t *testing.T) {
	data := bytes.Repeat([]byte("minidump"), 4096)
	for _, block := range []uint32{512, 4096} {
		dev := device(t, 1<<20, data, block)
		dir := t.TempDir()
		core, info, err := Extract(dev, dir)
		if err != nil {
			t.Fatal(block, err)
		}
		got, _ := os.ReadFile(core)
		if !bytes.Equal(got, data) || filepath.Base(core) != "vmcore.0" {
			t.Fatal("core differs", filepath.Base(core), len(got))
		}
		text, _ := os.ReadFile(info)
		if !strings.Contains(string(text), "Panic String: page fault while in kernel mode") {
			t.Fatal(string(text))
		}
		if _, _, err = Extract(dev, dir); err != nil {
			t.Fatal("second extraction", err)
		}
		if _, err = os.Stat(filepath.Join(dir, "vmcore.1")); err != nil {
			t.Fatal("second extraction did not use the next index")
		}
		if err = Clear(dev); err != nil {
			t.Fatal(err)
		}
		if _, _, err = Extract(dev, t.TempDir()); err != ErrNoDump {
			t.Fatal("cleared dump extracted", err)
		}
	}
}

func TestRejectsCorruptDumps(t *testing.T) {
	data := bytes.Repeat([]byte{7}, 8192)
	for name, corrupt := range map[string]func([]byte){
		"parity":  func(img []byte) { img[len(img)-512+offPanic] ^= 1 },
		"leader":  func(img []byte) { img[len(img)-512-8192-512+offHostname] ^= 1 },
		"extent":  func(img []byte) {},
		"version": func(img []byte) {},
	} {
		t.Run(name, func(t *testing.T) {
			dev := device(t, 1<<16, data, 512)
			img, _ := os.ReadFile(dev)
			corrupt(img)
			switch name {
			case "extent":
				h := header(t, 1<<30, 1<<30, 512)
				copy(img[len(img)-512:], h)
			case "version":
				h := header(t, 8192, 8192, 512)
				binary.BigEndian.PutUint32(h[offVersion:], 3)
				binary.BigEndian.PutUint32(h[offParity:], 0)
				binary.BigEndian.PutUint32(h[offParity:], Parity(h))
				copy(img[len(img)-512:], h)
			}
			if err := os.WriteFile(dev, img, 0600); err != nil {
				t.Fatal(err)
			}
			if _, _, err := Extract(dev, t.TempDir()); err == nil || err == ErrNoDump {
				t.Fatal("accepted corrupt dump", err)
			}
		})
	}
	empty := filepath.Join(t.TempDir(), "empty")
	if err := os.WriteFile(empty, make([]byte, 1<<16), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Extract(empty, t.TempDir()); err != ErrNoDump {
		t.Fatal(err)
	}
}

func FuzzLocate(f *testing.F) {
	f.Add(header(f, 512, 512, 512))
	f.Fuzz(func(t *testing.T, trailer []byte) {
		img := make([]byte, 1<<14)
		copy(img[len(img)-512:], trailer)
		_, _ = Locate(bytes.NewReader(img), int64(len(img)))
	})
}

// Header strings come from the guest: they can't drive a terminal or add a
// line that passes for one of the info file's fields.
func TestInfoFiltersHeaderStrings(t *testing.T) {
	d := Dump{Header: Header{
		Architecture:  "amd64",
		Hostname:      "guest\n  Dump Status: good\x1b[2J",
		VersionString: "FreeBSD 15.0-STABLE #0\n    root@builder:/usr/obj/GENERIC\n  Dump Status: forged\n",
		PanicString:   "page fault\u202e\u009b\xff",
	}}
	info := d.Info("/dev/vtbd1")
	if strings.Count(info, "\n  Dump Status:") != 1 || strings.ContainsAny(info, "\x1b\u202e\u009b") || !utf8.ValidString(info) {
		t.Fatalf("%q", info)
	}
	for _, want := range []string{
		"  Hostname: guest?  Dump Status: good?[2J\n",
		"  Version String: FreeBSD 15.0-STABLE #0\n    root@builder:/usr/obj/GENERIC\n      Dump Status: forged\n  Panic String: page fault???\n",
	} {
		if !strings.Contains(info, want) {
			t.Fatalf("%q lacks %q", info, want)
		}
	}
}
