package runner

import (
	"context"
	"strings"
	"testing"
	"time"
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

func TestLimitsKillRunawayCommands(t *testing.T) {
	limits := Limits{Timeout: 200 * time.Millisecond, MaxOutput: 1 << 10}
	r := &Real{Limits: func(string) Limits { return limits }}
	start := time.Now()
	if _, e := r.Run(context.Background(), "/bin/sleep", []string{"30"}, nil); e == nil || !strings.Contains(e.Error(), "ran longer than 200ms") {
		t.Fatal(e)
	}
	if time.Since(start) > 10*time.Second {
		t.Fatal("the timeout didn't kill the command")
	}
	// A command that prints without end is killed at the output limit,
	// on either stream, instead of filling the daemon's memory.
	for _, script := range []string{"yes", "yes >&2"} {
		o, e := r.Run(context.Background(), "/bin/sh", []string{"-c", script}, nil)
		if e == nil || !strings.Contains(e.Error(), "printed more than 1024 bytes") || len(o.Stdout) > 1<<10 || len(o.Stderr) > 1<<10 {
			t.Fatal(script, len(o.Stdout), len(o.Stderr), e)
		}
	}
	// Within its limits a command runs as before.
	if o, e := r.Run(context.Background(), "/bin/cat", nil, []byte("hello")); e != nil || string(o.Stdout) != "hello" {
		t.Fatalf("%q %v", o.Stdout, e)
	}
}

func TestOnlyDryRunsRecord(t *testing.T) {
	r := &Real{}
	for range 3 {
		if _, e := r.Run(context.Background(), "/bin/cat", nil, nil); e != nil {
			t.Fatal(e)
		}
	}
	if n := len(r.Records()); n != 0 {
		t.Fatal(n, "commands kept outside a dry run")
	}
}
