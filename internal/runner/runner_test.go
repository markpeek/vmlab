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
	if _, err := r.Run(context.Background(), "/nonexistent", args, nil); err != nil {
		t.Fatal(err)
	}
	args[0] = "changed"
	if r.Records()[0].Args[0] != "$(should-not-execute)" {
		t.Fatal("record aliased input")
	}
	r.DryRun = false
	o, err := r.Run(context.Background(), "/bin/cat", nil, []byte("hello"))
	if err != nil || string(o.Stdout) != "hello" {
		t.Fatalf("%q %v", o.Stdout, err)
	}
	if _, err = r.Run(context.Background(), "/bin/sh", []string{"-c", "echo failed >&2; exit 7"}, nil); err == nil {
		t.Fatal("lost command failure")
	}
}

func TestLimitsKillRunawayCommands(t *testing.T) {
	limits := Limits{Timeout: 200 * time.Millisecond, MaxOutput: 1 << 10}
	r := &Real{Limits: func(string) Limits { return limits }}
	start := time.Now()
	if _, err := r.Run(context.Background(), "/bin/sleep", []string{"30"}, nil); err == nil || !strings.Contains(err.Error(), "ran longer than 200ms") {
		t.Fatal(err)
	}
	if time.Since(start) > 10*time.Second {
		t.Fatal("the timeout didn't kill the command")
	}
	// A command that prints without end is killed at the output limit,
	// on either stream, instead of filling the daemon's memory.
	for _, script := range []string{"yes", "yes >&2"} {
		o, err := r.Run(context.Background(), "/bin/sh", []string{"-c", script}, nil)
		if err == nil || !strings.Contains(err.Error(), "printed more than 1024 bytes") || len(o.Stdout) > 1<<10 || len(o.Stderr) > 1<<10 {
			t.Fatal(script, len(o.Stdout), len(o.Stderr), err)
		}
	}
	// Within its limits a command runs as before.
	if o, err := r.Run(context.Background(), "/bin/cat", nil, []byte("hello")); err != nil || string(o.Stdout) != "hello" {
		t.Fatalf("%q %v", o.Stdout, err)
	}
}

func TestOnlyDryRunsRecord(t *testing.T) {
	r := &Real{}
	for range 3 {
		if _, err := r.Run(context.Background(), "/bin/cat", nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(r.Records()); n != 0 {
		t.Fatal(n, "commands kept outside a dry run")
	}
}
