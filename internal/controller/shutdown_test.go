package controller

import (
	"context"
	"strings"
	"sync"
	"testing"

	"vmlab/internal/protocol"
	"vmlab/internal/runner"
)

// Stopping the daemon mid-request must not kill its host commands, nor the
// cleanup after a failure: here vm create's disk clone fails after the
// daemon was told to stop, and the rollback still runs with a live context.
func TestShutdownDoesNotCancelARunningRequest(t *testing.T) {
	dir, r, c := testController(t)
	seed(t, c, dir)
	ctx, stop := context.WithCancel(context.Background())
	var mu sync.Mutex
	var cancelled []string
	c.Runner = functionRunner(func(cmdCtx context.Context, p string, args []string, in []byte) (runner.Output, error) {
		line := p + " " + strings.Join(args, " ")
		if strings.Contains(line, "clone") {
			stop()
			if cmdCtx.Err() != nil {
				mu.Lock()
				cancelled = append(cancelled, line)
				mu.Unlock()
			}
			return runner.Output{}, context.Canceled
		}
		if cmdCtx.Err() != nil {
			mu.Lock()
			cancelled = append(cancelled, line)
			mu.Unlock()
		}
		return r.Run(cmdCtx, p, args, in)
	})
	response := c.Handle(ctx, protocol.Request{Version: protocol.Version, Operation: "vm_create", Name: "busy", Template: "base", Kernel: "debug", NoSSHKey: true})
	if response.OK {
		t.Fatal("the failing clone succeeded")
	}
	destroyed := false
	for _, rec := range r.Records() {
		destroyed = destroyed || rec.Program == zfs && len(rec.Args) > 0 && rec.Args[0] == "destroy"
	}
	if len(cancelled) != 0 || !destroyed {
		t.Fatal("commands ran cancelled:", cancelled, "rollback ran:", destroyed)
	}
	// A request that gets the lock after the daemon began stopping is refused.
	if response := c.Handle(ctx, protocol.Request{Version: protocol.Version, Operation: "vm_list"}); response.OK || !strings.Contains(response.Message, "stopping") {
		t.Fatal(response)
	}
}
