// Package daemon serves one versioned request per local connection.
package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"bhyve-automation-go/internal/config"
	"bhyve-automation-go/internal/controller"
	"bhyve-automation-go/internal/protocol"
	"bhyve-automation-go/internal/runner"
)

func PrepareSocket(path string) error {
	if !filepath.IsAbs(path) {
		return fmt.Errorf("socket path must be absolute")
	}
	info, e := os.Lstat(path)
	if os.IsNotExist(e) {
		return nil
	}
	if e != nil {
		return e
	}
	if info.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("refusing to replace non-socket %s", path)
	}
	c, e := net.DialTimeout("unix", path, time.Second)
	if e == nil {
		_ = c.Close()
		return fmt.Errorf("another process is listening on %s", path)
	}
	// Only a refused connection proves this is a stale socket.
	if !errors.Is(e, os.ErrNotExist) && !isRefused(e) {
		return e
	}
	return os.Remove(path)
}
func Run(ctx context.Context, cfg config.Config) error {
	if !cfg.DryRun && os.Geteuid() != 0 {
		return fmt.Errorf("daemon must run as root unless dry_run is enabled")
	}
	cfg.Normalize()
	if e := cfg.Validate(); e != nil {
		return e
	}
	group, e := user.LookupGroup(cfg.SocketGroup)
	if e != nil {
		return e
	}
	gid, e := strconv.Atoi(group.Gid)
	if e != nil {
		return e
	}
	for _, p := range []string{cfg.StateRoot, cfg.ArtifactRoot, cfg.RuntimeRoot()} {
		if e = os.MkdirAll(p, 0750); e != nil {
			return e
		}
		if e = os.Chown(p, -1, gid); e != nil {
			return e
		}
		// The group may read and traverse, never create or rename entries.
		if e = os.Chmod(p, os.ModeSetgid|0750); e != nil {
			return e
		}
	}
	// Guests own the contents of their 9P shares.
	for _, p := range []string{cfg.StateRoot, cfg.ArtifactRoot, cfg.RuntimeRoot()} {
		if e = tightenTree(p, filepath.Join(cfg.StateRoot, "shares")); e != nil {
			return e
		}
	}
	if e = PrepareSocket(cfg.SocketPath); e != nil {
		return e
	}
	c, e := controller.New(cfg, &runner.Real{DryRun: cfg.DryRun})
	if e != nil {
		return e
	}
	listener, e := net.ListenUnix("unix", &net.UnixAddr{Name: cfg.SocketPath, Net: "unix"})
	if e != nil {
		return e
	}
	defer func() { _ = listener.Close() }()
	if e = os.Chown(cfg.SocketPath, -1, gid); e != nil {
		return e
	}
	if e = os.Chmod(cfg.SocketPath, 0660); e != nil {
		return e
	}
	var wg sync.WaitGroup
	defer wg.Wait()
	go func() { <-ctx.Done(); _ = listener.Close() }()
	for {
		conn, e := listener.AcceptUnix()
		if e != nil {
			if ctx.Err() != nil {
				return nil
			}
			return e
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { _ = conn.Close() }()
			if e := Serve(ctx, conn, c); e != nil {
				_, _ = fmt.Fprintln(os.Stderr, "bhyve-labd:", e)
			}
		}()
	}
}

type Handler interface {
	Handle(context.Context, protocol.Request) protocol.Response
}

func Serve(ctx context.Context, conn net.Conn, h Handler) error {
	if e := conn.SetDeadline(time.Now().Add(30 * time.Second)); e != nil {
		return e
	}
	// LimitedReader bounds allocation even when a peer never sends a newline.
	reader := bufio.NewReader(io.LimitReader(conn, protocol.MaxRequest+1))
	line, e := reader.ReadBytes('\n')
	if e != nil {
		return fmt.Errorf("request must end with newline: %w", e)
	}
	if len(line) > protocol.MaxRequest {
		return fmt.Errorf("request exceeds 1 MiB")
	}
	r, e := protocol.Decode(line)
	var response protocol.Response
	if e != nil {
		response = protocol.Failure(fmt.Errorf("invalid request: %w", e))
	} else {
		response = h.Handle(ctx, r)
	}
	if e = conn.SetWriteDeadline(time.Now().Add(30 * time.Second)); e != nil {
		return e
	}
	return json.NewEncoder(conn).Encode(response)
}
