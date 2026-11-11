// Package supervisor forwards signals and durably records a bhyve child exit.
package supervisor

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"

	"bhyve-automation-go/internal/model"
	"bhyve-automation-go/internal/store"
)

func Run(status string, command []string) (int, error) {
	if len(command) == 0 || command[0] != "/usr/sbin/bhyve" {
		return 125, fmt.Errorf("supervisor only executes /usr/sbin/bhyve")
	}
	signals := make(chan os.Signal, 8)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	defer signal.Stop(signals)
	return runChild(context.Background(), status, command, signals)
}
func runChild(ctx context.Context, status string, command []string, signals <-chan os.Signal) (int, error) {
	cmd := exec.CommandContext(ctx, command[0], command[1:]...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if e := cmd.Start(); e != nil {
		return 125, e
	}
	done := make(chan struct{})
	forwarded := make(chan struct{})
	go func() {
		defer close(forwarded)
		for {
			select {
			case <-done:
				return
			case s, ok := <-signals:
				if !ok {
					return
				}
				_ = cmd.Process.Signal(s)
			}
		}
	}()
	e := cmd.Wait()
	close(done)
	<-forwarded
	if e != nil {
		if _, ok := e.(*exec.ExitError); !ok {
			return 125, e
		}
	}
	record := model.ExitRecord{Record: model.NewRecord(), StoppedAt: uint64(time.Now().Unix())}
	code := cmd.ProcessState.ExitCode()
	if code >= 0 {
		n := int32(code)
		record.ExitStatus = &n
	} else if w, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok {
		n := int32(w.Signal())
		record.Signal = &n
		code = 128 + int(n)
	}
	if e = store.Write(status, record); e != nil {
		return 125, e
	}
	return code, nil
}
