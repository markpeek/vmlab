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
	if e := Reassemble(src, dest, 1<<30); e != nil {
		t.Fatal(e)
	}
	b, _ := os.ReadFile(dest)
	if string(b) != "KDUMP      data" {
		t.Fatalf("%q", b)
	}
	if e := os.WriteFile(src, flattened([][2]any{{int64(0), []byte("x")}}, false), 0600); e != nil {
		t.Fatal(e)
	}
	if e := Reassemble(src, filepath.Join(dir, "truncated"), 1<<30); e == nil {
		t.Fatal("accepted a truncated dump")
	}
	if _, e := os.Stat(filepath.Join(dir, "truncated")); !os.IsNotExist(e) {
		t.Fatal("left a partial output")
	}
}

// A record may not reach past the limit, however small it is, so scattered
// records can't claim a huge sparse output.
func TestReassembleLimit(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "flat")
	for name, records := range map[string][][2]any{
		"far":      {{int64(1) << 40, []byte("x")}},
		"straddle": {{int64(10), []byte("0123456789")}},
		"overflow": {{int64(9223372036854775807), []byte("x")}},
	} {
		if e := os.WriteFile(src, flattened(records, true), 0600); e != nil {
			t.Fatal(e)
		}
		dest := filepath.Join(dir, name)
		if e := Reassemble(src, dest, 16); e == nil {
			t.Error(name, "accepted a record past the limit")
		}
		if _, e := os.Stat(dest); !os.IsNotExist(e) {
			t.Error(name, "left a partial output")
		}
	}
	if e := os.WriteFile(src, flattened([][2]any{{int64(6), []byte("0123456789")}}, true), 0600); e != nil {
		t.Fatal(e)
	}
	if e := Reassemble(src, filepath.Join(dir, "fits"), 16); e != nil {
		t.Fatal(e)
	}
}
