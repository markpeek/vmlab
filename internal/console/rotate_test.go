package console

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRotatingLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "serial.log")
	if e := os.WriteFile(path, []byte("before\n"), 0640); e != nil {
		t.Fatal(e)
	}
	l, e := openRotatingLog(path, 16)
	if e != nil {
		t.Fatal(e)
	}
	read := func(p string) string {
		t.Helper()
		b, e := os.ReadFile(p)
		if e != nil && !os.IsNotExist(e) {
			t.Fatal(e)
		}
		return string(b)
	}
	// An existing log counts toward the limit.
	for _, w := range []string{"0123456", "abcdefgh", "ABCDEFGH", strings.Repeat("x", 20) + "end"} {
		if n, e := l.Write([]byte(w)); e != nil || n != len(w) {
			t.Fatal(n, e)
		}
	}
	if e := l.Close(); e != nil {
		t.Fatal(e)
	}
	// "before\n0123456" filled the first file, "abcdefghABCDEFGH" the
	// second, and the oversized write kept only its last 16 bytes.
	if got, old := read(path), read(path+".1"); got != "xxxxxxxxxxxxxend" || old != "abcdefghABCDEFGH" {
		t.Fatalf("%q %q", got, old)
	}
}
