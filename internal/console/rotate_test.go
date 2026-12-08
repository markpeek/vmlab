package console

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRotatingLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "serial.log")
	if err := os.WriteFile(path, []byte("before\n"), 0640); err != nil {
		t.Fatal(err)
	}
	l, err := openRotatingLog(path, 16)
	if err != nil {
		t.Fatal(err)
	}
	read := func(p string) string {
		t.Helper()
		b, err := os.ReadFile(p)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return string(b)
	}
	// An existing log counts toward the limit.
	for _, w := range []string{"0123456", "abcdefgh", "ABCDEFGH", strings.Repeat("x", 20) + "end"} {
		if n, err := l.Write([]byte(w)); err != nil || n != len(w) {
			t.Fatal(n, err)
		}
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	// "before\n0123456" filled the first file, "abcdefghABCDEFGH" the
	// second, and the oversized write kept only its last 16 bytes.
	if got, old := read(path), read(path+".1"); got != "xxxxxxxxxxxxxend" || old != "abcdefghABCDEFGH" {
		t.Fatalf("%q %q", got, old)
	}
}
