package runner

import (
	"context"
	"testing"
)

func TestDryRunAndInput(t *testing.T) {
	r := &Real{DryRun: true}
	args := []string{"$(should-not-execute)"}
	if _, e := r.Run(context.Background(), "/nonexistent", args, nil); e != nil {
		t.Fatal(e)
	}
	args[0] = "changed"
	if r.Records()[0].Args[0] != "$(should-not-execute)" {
		t.Fatal("record aliased input")
	}
	r.DryRun = false
	o, e := r.Run(context.Background(), "/bin/cat", nil, []byte("hello"))
	if e != nil || string(o.Stdout) != "hello" {
		t.Fatalf("%q %v", o.Stdout, e)
	}
	if _, e = r.Run(context.Background(), "/bin/sh", []string{"-c", "echo failed >&2; exit 7"}, nil); e == nil {
		t.Fatal("lost command failure")
	}
}
