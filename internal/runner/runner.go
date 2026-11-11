// Package runner executes fixed host programs without a shell.
package runner

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"sync"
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
	DryRun  bool
	mu      sync.Mutex
	records []Command
}

func (r *Real) Records() []Command {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Command, len(r.records))
	for i, v := range r.records {
		out[i] = Command{v.Program, append([]string{}, v.Args...)}
	}
	return out
}
func (r *Real) Run(ctx context.Context, p string, args []string, input []byte) (Output, error) {
	r.mu.Lock()
	r.records = append(r.records, Command{p, append([]string{}, args...)})
	r.mu.Unlock()
	if r.DryRun {
		return Output{}, nil
	}
	cmd := exec.CommandContext(ctx, p, args...)
	cmd.Stdin = bytes.NewReader(input)
	var out, errout bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errout
	e := cmd.Run()
	o := Output{out.Bytes(), errout.Bytes()}
	if e != nil {
		return o, fmt.Errorf("%s: %w: %s", p, e, errout.String())
	}
	return o, nil
}
