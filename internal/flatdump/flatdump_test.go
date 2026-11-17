package flatdump

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

func flattened(records [][2]any, end bool) []byte {
	var b bytes.Buffer
	h := make([]byte, headerSize)
	copy(h, signature)
	binary.BigEndian.PutUint64(h[16:], 1)
	binary.BigEndian.PutUint64(h[24:], 1)
	b.Write(h)
	for _, r := range records {
		data := r[1].([]byte)
		_ = binary.Write(&b, binary.BigEndian, r[0].(int64))
		_ = binary.Write(&b, binary.BigEndian, int64(len(data)))
		b.Write(data)
	}
	if end {
		_ = binary.Write(&b, binary.BigEndian, int64(-1))
		_ = binary.Write(&b, binary.BigEndian, int64(-1))
	}
	return b.Bytes()
}

func TestReassemble(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "flat")
	// Records may arrive out of order, as makedumpfile writes them.
	if e := os.WriteFile(src, flattened([][2]any{{int64(8), []byte("   data")}, {int64(0), []byte("KDUMP   ")}}, true), 0600); e != nil {
		t.Fatal(e)
	}
	if ok, e := Is(src); !ok || e != nil {
		t.Fatal(ok, e)
	}
	dest := filepath.Join(dir, "out")
	if e := Reassemble(src, dest); e != nil {
		t.Fatal(e)
	}
	b, _ := os.ReadFile(dest)
	if string(b) != "KDUMP      data" {
		t.Fatalf("%q", b)
	}
	if e := os.WriteFile(src, flattened([][2]any{{int64(0), []byte("x")}}, false), 0600); e != nil {
		t.Fatal(e)
	}
	if e := Reassemble(src, filepath.Join(dir, "truncated")); e == nil {
		t.Fatal("accepted a truncated dump")
	}
	if _, e := os.Stat(filepath.Join(dir, "truncated")); !os.IsNotExist(e) {
		t.Fatal("left a partial output")
	}
}
