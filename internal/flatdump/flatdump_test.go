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
	header := make([]byte, headerSize)
	copy(header, signature)
	binary.BigEndian.PutUint64(header[16:], 1)
	binary.BigEndian.PutUint64(header[24:], 1)
	b.Write(header)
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
	if err := os.WriteFile(src, flattened([][2]any{{int64(8), []byte("   data")}, {int64(0), []byte("KDUMP   ")}}, true), 0600); err != nil {
		t.Fatal(err)
	}
	if ok, err := Is(src); !ok || err != nil {
		t.Fatal(ok, err)
	}
	dest := filepath.Join(dir, "out")
	if err := Reassemble(src, dest, 1<<30); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(dest)
	if string(b) != "KDUMP      data" {
		t.Fatalf("%q", b)
	}
	if err := os.WriteFile(src, flattened([][2]any{{int64(0), []byte("x")}}, false), 0600); err != nil {
		t.Fatal(err)
	}
	if err := Reassemble(src, filepath.Join(dir, "truncated"), 1<<30); err == nil {
		t.Fatal("accepted a truncated dump")
	}
	if _, err := os.Stat(filepath.Join(dir, "truncated")); !os.IsNotExist(err) {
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
		if err := os.WriteFile(src, flattened(records, true), 0600); err != nil {
			t.Fatal(err)
		}
		dest := filepath.Join(dir, name)
		if err := Reassemble(src, dest, 16); err == nil {
			t.Error(name, "accepted a record past the limit")
		}
		if _, err := os.Stat(dest); !os.IsNotExist(err) {
			t.Error(name, "left a partial output")
		}
	}
	if err := os.WriteFile(src, flattened([][2]any{{int64(6), []byte("0123456789")}}, true), 0600); err != nil {
		t.Fatal(err)
	}
	if err := Reassemble(src, filepath.Join(dir, "fits"), 16); err != nil {
		t.Fatal(err)
	}
}
