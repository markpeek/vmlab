// Package runner executes fixed host programs without a shell.
package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"sync"
	"time"
)

type Output struct{ Stdout, Stderr []byte }
type Command struct {
	Program string   `json:"program"`
	Args    []string `json:"args"`
}
type Runner interface {
	Run(context.Context, string, []string, []byte) (Output, error)
}
type Real struct {
	DryRun bool
	// Limits bounds each command by its program. Without it, commands run
	// unbounded.
	Limits  func(program string) Limits
	mu      sync.Mutex
	records []Command
}

// Limits bound one command. Many host tools parse guest-controlled data as
// root, and the controller runs one request at a time, so a tool that hangs
// or prints without end would stall every lab user.
type Limits struct {
	// Timeout kills the command after this long; zero means no timeout.
	Timeout time.Duration
	// MaxOutput kills the command once its stdout or stderr passes this many
	// bytes; zero means no limit.
	MaxOutput int
}

// waitDelay bounds the wait for a killed command's output pipes, which a
// child it started could otherwise hold open.
const waitDelay = 10 * time.Second

// capped buffers output up to max bytes and calls over once when more
// arrives, so the command can be killed instead of filling memory. The
// buffer is a named field, not embedded: an embedded bytes.Buffer would
// give capped a ReadFrom, which io.Copy in os/exec prefers over Write,
// bypassing the limit.
type capped struct {
	buf  bytes.Buffer
	max  int
	over func()
	hit  bool
}

func (b *capped) Write(p []byte) (int, error) {
	if b.max > 0 && b.buf.Len()+len(p) > b.max {
		if !b.hit {
			b.hit = true
			b.over()
		}
		return 0, errOutput
	}
	return b.buf.Write(p)
}

func (b *capped) Bytes() []byte { return b.buf.Bytes() }

var errOutput = errors.New("output limit reached")

// Records returns the commands a dry run would have run.
func (r *Real) Records() []Command {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Command, len(r.records))
	for i, v := range r.records {
		out[i] = Command{v.Program, append([]string{}, v.Args...)}
	}
	return out
}
func (r *Real) Run(ctx context.Context, program string, args []string, input []byte) (Output, error) {
	// Only a dry run records commands, for tests to inspect: a daemon would
	// otherwise keep every command it ever ran.
	if r.DryRun {
		r.mu.Lock()
		r.records = append(r.records, Command{program, append([]string{}, args...)})
		r.mu.Unlock()
		return Output{}, nil
	}
	var limits Limits
	if r.Limits != nil {
		limits = r.Limits(program)
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	if limits.Timeout > 0 {
		var stop context.CancelFunc
		ctx, stop = context.WithTimeoutCause(ctx, limits.Timeout, fmt.Errorf("%s ran longer than %s", program, limits.Timeout))
		defer stop()
	}
	cmd := exec.CommandContext(ctx, program, args...)
	cmd.WaitDelay = waitDelay
	cmd.Stdin = bytes.NewReader(input)
	overflow := func() { cancel(fmt.Errorf("%s printed more than %d bytes", program, limits.MaxOutput)) }
	out := &capped{max: limits.MaxOutput, over: overflow}
	errout := &capped{max: limits.MaxOutput, over: overflow}
	cmd.Stdout, cmd.Stderr = out, errout
	err := cmd.Run()
	o := Output{out.Bytes(), errout.Bytes()}
	if err != nil {
		// Report why the command was killed, not just the signal.
		if cause := context.Cause(ctx); cause != nil && ctx.Err() != nil {
			return o, fmt.Errorf("%s: killed: %w", program, cause)
		}
		return o, fmt.Errorf("%s: %w: %s", program, err, o.Stderr)
	}
	return o, nil
}
